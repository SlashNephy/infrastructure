# https://github.com/OpenWonderLabs/switchbot-openapi-cli
# 公式のイメージは配布されていないので、npm で配布されているものを入れる。
FROM node:26-trixie-slim@sha256:a74d637856659a6f5bb7e8e815a0c9c0be1901711ae0d0279c1e8a53e8d0c27e AS build
WORKDIR /app

COPY ./package.json ./package-lock.json ./
RUN npm ci --omit=dev --ignore-scripts

FROM gcr.io/distroless/nodejs24-debian13:nonroot@sha256:5fdb66b60fd1637afb585b529db7d4a3c58df77d6deecae93e6fb918844497fe
WORKDIR /app

COPY --from=build /app ./

# ベースイメージの nonroot ユーザーで動かす。runAsNonRoot で判定できるよう数値で指定する
USER 65532:65532

ENTRYPOINT ["/nodejs/bin/node", "/app/node_modules/@switchbot/openapi-cli/dist/index.js"]
