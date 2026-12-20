# syntax=docker/dockerfile:1.7

# ==================== Stage 1: 前端静态资源构建 ====================
FROM --platform=$BUILDPLATFORM node:22-alpine AS web-builder
WORKDIR /src/web
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN corepack enable && corepack prepare pnpm@10.28.2 --activate && pnpm install --frozen-lockfile
# 官方插件源码已拆离至独立仓库 4Nest/moviepilot-neo-go-plugins；
# 主站 tokens.css 通过 @source inline(...) 显式声明外部插件共享安全样式类，主镜像构建零依赖插件源码。
COPY web/ ./

# 构建主站前端并校验外部插件共享样式类已生成
RUN pnpm build \
 && grep -Fq 'lg\:col-span-3' /src/web/dist/assets/*.css \
 && grep -Fq 'lg\:col-span-9' /src/web/dist/assets/*.css \
 && grep -Fq 'min-w-\[540px\]' /src/web/dist/assets/*.css

# ==================== Stage 2: 纯 Go 无 CGO 单静态二进制构建 ====================
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS go-builder
# BuildKit 自动注入目标平台预定义变量：严禁赋予 = 默认值，否则会遮蔽多架构注入导致 arm64 误编为 amd64
ARG TARGETOS
ARG TARGETARCH
ARG TARGETVARIANT
WORKDIR /src
COPY go.mod go.sum ./
COPY pkg/pluginsdk/go.mod pkg/pluginsdk/go.sum ./pkg/pluginsdk/
RUN go mod download
COPY . .
COPY --from=web-builder /src/web/dist ./web/dist

ARG VERSION=v2.0.0-go
ARG BUILD_SHA=docker
ARG BUILD_TIME=unknown
RUN set -eu; \
    GO_OS="${TARGETOS:-linux}"; \
    GO_ARCH="${TARGETARCH:-amd64}"; \
    GO_ARM=""; \
    if [ "${GO_ARCH}" = "arm" ]; then \
        GO_ARM="${TARGETVARIANT:-}"; \
        GO_ARM="${GO_ARM#v}"; \
    fi; \
    CGO_ENABLED=0 GOOS="${GO_OS}" GOARCH="${GO_ARCH}" GOARM="${GO_ARM}" go build -trimpath \
        -ldflags="-s -w -X 'github.com/4Nest/moviepilot-neo-go/internal/config.AppVersion=${VERSION}' -X 'github.com/4Nest/moviepilot-neo-go/internal/config.BuildSHA=${BUILD_SHA}' -X 'github.com/4Nest/moviepilot-neo-go/internal/config.BuildTime=${BUILD_TIME}'" \
        -o /out/mp-neo ./cmd/mp-neo; \
    if [ "${GO_OS}" != "linux" ]; then \
        echo "unsupported TARGETOS for alpine runtime: ${GO_OS}" >&2; \
        exit 1; \
    fi; \
    # 构建期 ELF 架构硬断言（纯 POSIX dd + BusyBox od，零额外依赖）
    ELF_MAGIC="$(dd if=/out/mp-neo bs=1 count=4 2>/dev/null | od -An -tx1 | tr -d ' \t\r\n')"; \
    ELF_MACH="$(dd if=/out/mp-neo bs=1 skip=18 count=2 2>/dev/null | od -An -tx1 | tr -d ' \t\r\n')"; \
    case "${GO_ARCH}" in \
        amd64) WANT_MACH="3e00" ;; \
        arm64) WANT_MACH="b700" ;; \
        arm)   WANT_MACH="2800" ;; \
        *)     echo "unsupported linux TARGETARCH=${GO_ARCH}" >&2; exit 1 ;; \
    esac; \
    if [ "${ELF_MAGIC}" != "7f454c46" ] || [ "${ELF_MACH}" != "${WANT_MACH}" ]; then \
        echo "ELF arch mismatch for /out/mp-neo: target=${GO_OS}/${GO_ARCH} magic=${ELF_MAGIC} e_machine=${ELF_MACH} want=${WANT_MACH}" >&2; \
        exit 1; \
    fi

# ==================== Stage 3: 精简运行镜像 ====================
FROM alpine:3.21

RUN apk add --no-cache \
    ca-certificates \
    tzdata \
    mediainfo \
    ffmpeg \
    su-exec \
    shadow \
    && rm -rf /var/cache/apk/*

ENV TZ=Asia/Shanghai \
    PUID=0 \
    PGID=0 \
    UMASK=022 \
    HOST=0.0.0.0 \
    PORT=3000 \
    CONFIG_DIR=/config \
    GOMEMLIMIT=384MiB \
    GOGC=100

WORKDIR /app
COPY --from=go-builder /out/mp-neo /app/mp-neo

# 最终镜像层跨层架构一致断言：确保 /app/mp-neo 与运行层原生 /sbin/su-exec 的 ELF e_machine 100% 一致
RUN set -eu; \
    BIN_MAGIC="$(dd if=/app/mp-neo bs=1 count=4 2>/dev/null | od -An -tx1 | tr -d ' \t\r\n')"; \
    BIN_MACH="$(dd if=/app/mp-neo bs=1 skip=18 count=2 2>/dev/null | od -An -tx1 | tr -d ' \t\r\n')"; \
    SYS_MACH="$(dd if=/sbin/su-exec bs=1 skip=18 count=2 2>/dev/null | od -An -tx1 | tr -d ' \t\r\n')"; \
    if [ "${BIN_MAGIC}" != "7f454c46" ] || [ -z "${BIN_MACH}" ] || [ "${BIN_MACH}" != "${SYS_MACH}" ]; then \
        echo "runtime arch mismatch: /app/mp-neo magic=${BIN_MAGIC} e_machine=${BIN_MACH}, /sbin/su-exec e_machine=${SYS_MACH}" >&2; \
        exit 1; \
    fi

# 容器入口脚本：
# 1. 自动清理旧模板残留的无效 LD_PRELOAD（如 libjemalloc.so）；
# 2. 兼容 MP_NEO_PORT / NGINX_PORT / PORT 端口配置；
# 3. 准备配置/插件/日志目录（官方插件改由插件商店独立下载安装，不再随主镜像强行覆写）；
# 4. 轻量 PUID/PGID 权限修正与 PID 1 信号直传。
RUN cat <<'EOF' > /entrypoint.sh && chmod +x /entrypoint.sh
#!/bin/sh
set -e

if [ -n "${LD_PRELOAD:-}" ] && [ ! -f "${LD_PRELOAD}" ]; then
    unset LD_PRELOAD
fi

if [ -n "${MP_NEO_PORT:-}" ]; then
    export PORT="${MP_NEO_PORT}"
elif [ -n "${NGINX_PORT:-}" ]; then
    export PORT="${NGINX_PORT}"
elif [ -z "${PORT:-}" ]; then
    export PORT="3000"
fi

umask "${UMASK:-022}"
CFG_DIR="${CONFIG_DIR:-/config}"
mkdir -p "${CFG_DIR}/plugins" "${CFG_DIR}/logs"

if [ "${PUID:-0}" != "0" ] || [ "${PGID:-0}" != "0" ]; then
    GROUP_NAME="mpneo"
    USER_NAME="mpneo"
    if ! getent group "${PGID}" >/dev/null 2>&1; then
        addgroup -g "${PGID}" "${GROUP_NAME}"
    else
        GROUP_NAME="$(getent group "${PGID}" | cut -d: -f1)"
    fi
    if ! getent passwd "${PUID}" >/dev/null 2>&1; then
        adduser -D -H -u "${PUID}" -G "${GROUP_NAME}" "${USER_NAME}"
    else
        USER_NAME="$(getent passwd "${PUID}" | cut -d: -f1)"
    fi
    chown "${PUID}:${PGID}" "${CFG_DIR}" "${CFG_DIR}/plugins" "${CFG_DIR}/logs" 2>/dev/null || true
    exec su-exec "${PUID}:${PGID}" /app/mp-neo "$@"
fi

exec /app/mp-neo "$@"
EOF

EXPOSE 3000
VOLUME ["/config"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD sh -c 'P="${MP_NEO_PORT:-${NGINX_PORT:-${PORT:-3000}}}"; wget -qO- "http://127.0.0.1:${P}/healthz" >/dev/null 2>&1' || exit 1

ENTRYPOINT ["/entrypoint.sh"]
