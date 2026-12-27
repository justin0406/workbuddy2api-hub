# syntax=docker/dockerfile:1
# 编译阶段固定在构建机原生平台（$BUILDPLATFORM）并显式交叉编译到 $TARGETOS/$TARGETARCH：
# 多架构构建 arm64 镜像时 Go 编译器在 amd64 上原生跑，不再走 QEMU 模拟编译。
# 运行阶段 alpine 仍按目标平台拉取（其中 RUN apk add 需要 QEMU，无法移除 setup-qemu）。
FROM --platform=$BUILDPLATFORM golang:1.26.10-alpine AS build
ARG TARGETOS
ARG TARGETARCH
# Go module 代理：默认官方源（境外/CI 不多绕一跳）；境内或镜像环境用
# --build-arg 覆盖，容器内直连 proxy.golang.org 在境内会长时间卡住：
#   docker compose build --build-arg GOPROXY=https://goproxy.cn,direct
# 也可写进 .env（compose 会把 .env 变量当 build-arg 传入）。
# direct 兜底：代理未收录的模块仍能直接回源，不会因缺包而构建失败。
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
WORKDIR /src
COPY go.mod go.sum ./
# 模块与编译缓存挂载为 BuildKit cache：任何源码改动都不再让 4 个二进制的依赖下载/
# 编译层全量失效（cache 不进镜像层，CI 与本地都受益）。需要 BuildKit（docker buildx
# / DOCKER_BUILDKIT=1，Docker 23+ 默认开启）。
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG APP_VERSION=dev
# 一次编译全部二进制（工具进镜像，容器内可直接跑脚本）。全部 -trimpath -s -w。
# 四个二进制都按目标 OS/架构原生交叉编译（CGO_ENABLED=0 无 C 工具链依赖）。
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w -X main.appVersion=${APP_VERSION}" -o /out/wb2api ./cmd/server \
 && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/signin_bin ./cmd/signin \
 && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/login ./cmd/login \
 && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/credit ./cmd/credit

FROM alpine:3.20
# python3：login.sh 的 JSON 解析 / 签到 / 落盘；bash：shell 脚本体。
RUN apk add --no-cache wget ca-certificates tzdata python3 bash \
 && adduser -D -u 10001 app \
 && mkdir -p /app/auths /app/data \
 && chown -R app:app /app
WORKDIR /app
# 脚本置入 + 去 CRLF（Windows 检出可能性）在切到 app 之前以 root 完成——
# app 对 root 所有文件无写权限，sed -i 需要写权限。
COPY --from=build /out/wb2api /app/wb2api
COPY --from=build /out/signin_bin /app/signin_bin
COPY --from=build /out/login /app/login
COPY --from=build /out/credit /app/credit
COPY login.sh signin.sh credit.sh /app/
COPY scripts/probe_active.py /app/scripts/probe_active.py
RUN sed -i 's/\r$//' /app/login.sh /app/signin.sh /app/credit.sh && chmod 755 /app/login.sh /app/signin.sh /app/credit.sh
# 镜像不带任何配置：/app/config.json 缺失时由程序首启自动生成（含随机 api_key）。
# 绝不把带样例凭据的 config.example.json 当默认配置发进镜像。
USER app
EXPOSE 7863
# 探活端口参数化：监听可由 config.listen / WB2A_LISTEN 覆盖，写死 7863 会让改端口的
# 部署永久假 unhealthy。WB2A_PORT 缺省 7863（与 EXPOSE 一致），docker-compose.yml 里显式注入。
# start-period 20s：读配置 + 起调度器在 2C 小机器上可能超过 5s。
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s \
  CMD sh -c 'wget -qO- "http://127.0.0.1:${WB2A_PORT:-7863}/healthz" || exit 1'
ENTRYPOINT ["/app/wb2api", "-config", "/app/config.json"]
