FROM quay.io/curl/curl-base:8.24.0@sha256:9af8492429c5c177cb210a5728b6fdfb7a0dd22c0087da159ecc2aa83528127a

# ベースイメージの更新を待たずに Alpine の修正版を取り込む
RUN apk upgrade --no-cache && apk add --no-cache jq

# ベースイメージの curl_user で動かす。runAsNonRoot で判定できるよう数値で指定する
USER 100:101
