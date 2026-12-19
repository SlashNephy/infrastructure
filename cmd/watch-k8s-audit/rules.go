package main

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// EventList は kube-apiserver の audit webhook が送る audit.k8s.io/v1 EventList のうち、判定に使う部分。
// k8s.io/apiserver は依存が大きいので、必要なフィールドだけを定義する。
type EventList struct {
	// 1 件の形が想定と違っても他のイベントを捨てないよう、1 件ずつ decode する
	Items []json.RawMessage `json:"items"`
}

type Event struct {
	AuditID          string          `json:"auditID"`
	Stage            string          `json:"stage"`
	RequestURI       string          `json:"requestURI"`
	Verb             string          `json:"verb"`
	User             UserInfo        `json:"user"`
	ImpersonatedUser *UserInfo       `json:"impersonatedUser,omitempty"`
	SourceIPs        []string        `json:"sourceIPs"`
	UserAgent        string          `json:"userAgent"`
	ObjectRef        *ObjectRef      `json:"objectRef,omitempty"`
	ResponseStatus   *ResponseStatus `json:"responseStatus,omitempty"`
	// RequestObject は Pod の作成を判定するときだけ decode する。Pod 以外の本文で decode に失敗しないようにする
	RequestObject            json.RawMessage `json:"requestObject,omitempty"`
	RequestReceivedTimestamp time.Time       `json:"requestReceivedTimestamp"`
}

type UserInfo struct {
	Username string   `json:"username"`
	Groups   []string `json:"groups"`
}

type ObjectRef struct {
	Resource    string `json:"resource"`
	Namespace   string `json:"namespace"`
	Name        string `json:"name"`
	APIGroup    string `json:"apiGroup"`
	Subresource string `json:"subresource"`
}

type ResponseStatus struct {
	Code int `json:"code"`
}

// PodObject は Pod の作成リクエストの本文のうち、ホストへのアクセスを判定する部分。
// Pod 以外のリクエストでは、該当するフィールドが無いので空になる。
type PodObject struct {
	Kind     string  `json:"kind"`
	Metadata PodMeta `json:"metadata"`
	Spec     PodSpec `json:"spec"`
}

type PodMeta struct {
	Name         string `json:"name"`
	GenerateName string `json:"generateName"`
}

type PodSpec struct {
	HostNetwork    bool        `json:"hostNetwork"`
	HostPID        bool        `json:"hostPID"`
	HostIPC        bool        `json:"hostIPC"`
	Containers     []Container `json:"containers"`
	InitContainers []Container `json:"initContainers"`
	Volumes        []Volume    `json:"volumes"`
}

type Container struct {
	Name            string           `json:"name"`
	SecurityContext *SecurityContext `json:"securityContext,omitempty"`
}

type SecurityContext struct {
	Privileged *bool `json:"privileged,omitempty"`
}

type Volume struct {
	Name     string    `json:"name"`
	HostPath *struct{} `json:"hostPath,omitempty"`
}

// Rule は通知する理由。判定は上から順に行い、最初に当たったものを使う。
type Rule string

const (
	RuleAnonymous     Rule = "匿名のアクセス"
	RuleImpersonation Rule = "人によるなりすまし"
	RuleExec          Rule = "Pod への exec / attach / port-forward"
	RuleRBAC          Rule = "RBAC の変更"
	RuleHostPod       Rule = "ホストにアクセスできる Pod の直接作成"
	RuleSecretRead    Rule = "人による Secret の読み取り"
	RuleHumanWrite    Rule = "人による変更"
)

var writeVerbs = []string{"create", "update", "patch", "delete", "deletecollection"}

// workloadControllers は Deployment などから Pod を作る組み込みのコントローラ。
// これらが作る Pod は元のワークロードの定義に従うので、Pod の直接作成としては扱わない。
var workloadControllers = []string{
	"system:serviceaccount:kube-system:replicaset-controller",
	"system:serviceaccount:kube-system:daemonset-controller",
	"system:serviceaccount:kube-system:statefulset-controller",
	"system:serviceaccount:kube-system:job-controller",
	"system:kube-controller-manager",
}

// Classify は監査イベントが通知の対象かを判定する。
func Classify(event *Event) (Rule, bool) {
	// 完了したリクエストだけを見る。exec は ResponseStarted でも届くが、ResponseComplete と重複する
	if event.Stage != "ResponseComplete" {
		return "", false
	}

	// 除外の判定には、なりすます前の本当のユーザーを使う。なりすまし先を除外の対象 (コントローラなど) に
	// 合わせるだけで通知を逃れられないようにする
	realUser := event.User.Username
	impersonated := event.ImpersonatedUser != nil && event.ImpersonatedUser.Username != ""
	human := isHuman(realUser) || impersonated && isHuman(event.ImpersonatedUser.Username)
	isWrite := slices.Contains(writeVerbs, event.Verb)

	switch {
	case (realUser == "system:anonymous" || impersonated && event.ImpersonatedUser.Username == "system:anonymous") && succeeded(event):
		return RuleAnonymous, true
	case event.ObjectRef == nil:
		return "", false
	case isExecLike(event.ObjectRef) && succeeded(event):
		return RuleExec, true
	case event.ObjectRef.APIGroup == "rbac.authorization.k8s.io" && isWrite && succeeded(event) && (realUser != "system:apiserver" || impersonated):
		return RuleRBAC, true
	case isHostPodCreation(event) && succeeded(event) && (!slices.Contains(workloadControllers, realUser) || impersonated):
		return RuleHostPod, true
	case event.ObjectRef.Resource == "secrets" && event.ObjectRef.APIGroup == "" && slices.Contains([]string{"get", "list", "watch"}, event.Verb) && human && succeeded(event):
		return RuleSecretRead, true
	// 人による変更は、拒否されたものも試みとして通知する
	case isWrite && human:
		return RuleHumanWrite, true
	// 人がなりすまして読み取ったものは、成功したときだけ通知する
	case impersonated && isHuman(realUser) && succeeded(event):
		return RuleImpersonation, true
	default:
		return "", false
	}
}

// effectiveUsername は、なりすまし (impersonation) があればなりすました先のユーザー名を返す。
func effectiveUsername(event *Event) string {
	if event.ImpersonatedUser != nil && event.ImpersonatedUser.Username != "" {
		return event.ImpersonatedUser.Username
	}

	return event.User.Username
}

// isHuman は、ServiceAccount・ノード・コントロールプレーンのコンポーネント以外のユーザーかを返す。
// kubeadm の admin.conf (kubernetes-admin) や、authentik の OIDC で認証したユーザー (authentik:*) が当たる。
func isHuman(username string) bool {
	return username != "" && !strings.HasPrefix(username, "system:")
}

func succeeded(event *Event) bool {
	// exec などのプロトコル切り替え (101) も成功に含める
	return event.ResponseStatus != nil && event.ResponseStatus.Code < 400
}

func isExecLike(ref *ObjectRef) bool {
	return ref.Resource == "pods" && ref.APIGroup == "" && slices.Contains([]string{"exec", "attach", "portforward"}, ref.Subresource)
}

func isHostPodCreation(event *Event) bool {
	ref := event.ObjectRef
	if ref.Resource != "pods" || ref.APIGroup != "" || ref.Subresource != "" || event.Verb != "create" || len(event.RequestObject) == 0 {
		return false
	}

	var pod PodObject
	if err := json.Unmarshal(event.RequestObject, &pod); err != nil {
		// 本文を読めない Pod の作成は、見逃さないよう通知する側に倒す
		return true
	}

	spec := pod.Spec
	if spec.HostNetwork || spec.HostPID || spec.HostIPC {
		return true
	}

	for _, volume := range spec.Volumes {
		if volume.HostPath != nil {
			return true
		}
	}

	for _, container := range slices.Concat(spec.Containers, spec.InitContainers) {
		if container.SecurityContext != nil && container.SecurityContext.Privileged != nil && *container.SecurityContext.Privileged {
			return true
		}
	}

	return false
}
