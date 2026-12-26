# 镜像仓库同步平台 - 多阶段多架构 Dockerfile
# 不使用 `# syntax=` 指令以避免 buildx 从 docker.io 拉取 frontend(内网受限)。
# 默认 Dockerfile frontend 完全支持 --platform=$BUILDPLATFORM 与 TARGETARCH。
#
# 构建源切换(单参数 ZONE):
#   默认(global):公共源(registry.npmjs.org / proxy.golang.org / sum.golang.org /
#                 dl-cdn.alpinelinux.org),任何环境(含 GitHub Actions 托管 runner)
#                 直接 `docker build .` 即可成功。
#   内网(cn):   docker build --build-arg ZONE=cn ...
#                 (走内网 Nexus npm/go 代理;apk 沿用基础镜像内置的内网源)。
#   细粒度覆盖: NPM_REGISTRY / GOPROXY / GOSUMDB 可单独传 build-arg(作为 global 模式默认值)。

# ===== 阶段 1: 构建前端(与 CPU 架构无关,固定 amd64) =====
# --platform=$BUILDPLATFORM 让此阶段始终在 amd64 上执行,加快构建。
FROM --platform=$BUILDPLATFORM registry.cn-hangzhou.aliyuncs.com/lpx03/node:20.11.1-bookworm AS web
ARG ZONE=global
ARG NPM_REGISTRY=https://registry.npmjs.org
ARG CN_NPM_REGISTRY=https://registry.npmmirror.com/
WORKDIR /web
RUN case "${ZONE}" in \
      cn) npm config set registry "${CN_NPM_REGISTRY}" ;; \
      *)  npm config set registry "${NPM_REGISTRY}" ;; \
    esac
# 先拷依赖描述,利用 docker 层缓存。
COPY web/package*.json ./
# 删除 lockfile 确保 npm install 完全走当前 registry 解析,
# 避免 lockfile 中 resolved URL 指向不可达的内网地址。
RUN rm -f package-lock.json && npm install --no-audit --no-fund
COPY web/ ./
RUN npm run build
# 产物在 /web/dist

# ===== 阶段 2: 构建后端(纯 Go,免 CGO) =====
# --platform=$BUILDPLATFORM 让 go 编译器始终在 amd64 上运行,通过 TARGETARCH 交叉编译
# 出对应架构的二进制,从而避免在 QEMU 中跑 go 编译器(慢且偶发工具链崩溃)。
# Go 1.23.12 LTS,规避 Go 1.26 在并发编译 ugorji/codec 与 modernc/sqlite 时的 SIGSEGV 工具链 bug。
FROM --platform=$BUILDPLATFORM registry.cn-hangzhou.aliyuncs.com/lpx03/golang:1.23.12-bookworm AS go
ARG ZONE=global
ARG GOPROXY=https://proxy.golang.org,direct
ARG GOSUMDB=sum.golang.org
ARG CN_GOPROXY=https://goproxy.cn
# TARGETARCH 由 buildx 自动注入(build 时为 amd64 / arm64)。
ARG TARGETARCH
WORKDIR /src
# 按构建源生成 go 环境文件,后续每个 go 命令 source 后执行
# (cn: 内网代理 + 关闭 sumdb 校验,内网无法访问 sum.golang.org)。
RUN case "${ZONE}" in \
      cn) printf 'export GOPROXY=%s\nexport GOSUMDB=off\n' "${CN_GOPROXY}" > /goenv.sh ;; \
      *)  printf 'export GOPROXY=%s\nexport GOSUMDB=%s\n' "${GOPROXY}" "${GOSUMDB}" > /goenv.sh ;; \
    esac
# 先拷依赖描述(go mod 只与模块图有关,与目标架构无关,只跑一次)。
COPY go.mod go.sum ./
RUN . /goenv.sh && go mod download
# manifest-tool:「AMD64+ARM64」架构模式用它把各平台的临时 tag 合并成 manifest list
# (skopeo copy 只有「单架构」与「全部」两种粒度,无法按白名单过滤)。纯静态二进制,同样按
# TARGETARCH 交叉编译;go install pkg@version 独立于本模块解析依赖,不改动 go.mod,
# 源走同一个 GOPROXY。放在 COPY . . 之前,源码变动不会让本层缓存失效。
# 注意:交叉编译时 go install 不允许设置 GOBIN(报 "cannot install cross-compiled binaries when
# GOBIN is set"),产物落在 $GOPATH/bin(与构建机同架构)或 $GOPATH/bin/$GOOS_$GOARCH
# (交叉编译),这里统一归拢到 /out。
# 本阶段不要执行 /out 下的产物做校验(--version 之类):Go 阶段始终在构建机上原生执行,
# 交叉编译出的二进制在没有 QEMU binfmt 的构建机上会报 "Exec format error"(Docker Desktop
# 自带 QEMU,本地能跑过,是假阳性)。可执行性检查放在按目标架构构建的运行阶段。
ARG MANIFEST_TOOL_VERSION=v2.2.1
RUN . /goenv.sh && CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go install -ldflags "-X main.version=${MANIFEST_TOOL_VERSION}" \
    github.com/estesp/manifest-tool/v2/cmd/manifest-tool@${MANIFEST_TOOL_VERSION} && \
    bin="$(go env GOPATH)/bin" && mkdir -p /out && \
    if [ -f "$bin/manifest-tool" ]; then cp "$bin/manifest-tool" /out/manifest-tool; \
    else cp "$bin/linux_${TARGETARCH}/manifest-tool" /out/manifest-tool; fi && \
    test -s /out/manifest-tool
COPY . .
# 用阶段 1 的前端产物覆盖占位目录,供 go:embed 打进二进制。
COPY --from=web /web/dist ./web/dist
# CGO_ENABLED=0 纯静态;GOARCH=$TARGETARCH 交叉编译目标架构。
# modernc 纯 Go sqlite 驱动,无需 CGO,交叉编译零障碍。
RUN . /goenv.sh && CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -trimpath -o /out/server .

# ===== 阶段 3: 运行镜像(分架构,buildx 会为每个平台分别构建此阶段) =====
FROM registry.cn-hangzhou.aliyuncs.com/lpx03/alpine:3.21.5-cn
ARG ZONE=global
# skopeo 用于镜像同步;ca-certificates 用于 HTTPS;tzdata 用于时区。
# alpine 的 skopeo 包同时提供 amd64 和 arm64。
# global: 显式改用官方 apk 源,不依赖基础镜像内置配置(保证任何环境可构建);
# cn:     沿用基础镜像内置的内网源。
RUN case "${ZONE}" in \
      global) echo "https://dl-cdn.alpinelinux.org/alpine/v3.21/main" > /etc/apk/repositories && \
              echo "https://dl-cdn.alpinelinux.org/alpine/v3.21/community" >> /etc/apk/repositories ;; \
    esac && \
    apk add --no-cache skopeo ca-certificates tzdata

COPY --from=go /out/server /app/server
COPY --from=go /out/manifest-tool /usr/local/bin/manifest-tool
# 运行阶段按目标架构构建(arm64 的 apk add 同样在 QEMU 下执行),在这里确认 manifest-tool
# 确实能在目标环境里运行。
RUN manifest-tool --version

# 数据目录(SQLite 落盘于此)。容器以默认用户运行,以便能写入任意 uid 拥有的挂载卷
# (SQLite 文件 + skopeo 缓存;本工具为单容器部署,不对外提权,root 运行可接受)。
RUN mkdir -p /data
VOLUME ["/data"]

ENV PORT=8080 \
    DB_PATH=/data/images-repo-sync.db \
    TZ=Asia/Shanghai
# 敏感配置(JWT_SECRET / ENCRYPT_KEY / ADMIN_USERNAME / ADMIN_PASSWORD)请在运行时通过
# `docker run -e ...` 或 docker-compose 的 environment 注入,不在镜像中固化。

EXPOSE 8080
WORKDIR /app
ENTRYPOINT ["/app/server"]
