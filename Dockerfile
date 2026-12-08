FROM --platform=$BUILDPLATFORM golang:1.23-bookworm AS builder
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH
ARG BUILDARCH

# 跨架构构建（如 amd64 宿主机编译 arm64）时安装对应交叉编译工具链，避免 QEMU 模拟编译 sqlite3.c；
# 本地同架构 docker compose build 仅安装基础编译依赖。
RUN set -eux; \
    apt-get update; \
    PKGS="build-essential ca-certificates"; \
    if [ -n "${TARGETARCH}" ] && [ "${TARGETARCH}" != "${BUILDARCH}" ]; then \
      case "${TARGETARCH}" in \
        arm64) PKGS="${PKGS} gcc-aarch64-linux-gnu libc6-dev-arm64-cross" ;; \
        arm)   PKGS="${PKGS} gcc-arm-linux-gnueabihf libc6-dev-armhf-cross" ;; \
        amd64) PKGS="${PKGS} gcc-x86-64-linux-gnu libc6-dev-amd64-cross" ;; \
      esac; \
    fi; \
    apt-get install -y --no-install-recommends ${PKGS}; \
    rm -rf /var/lib/apt/lists/*

WORKDIR /src
COPY go.mod ./
# 先拷贝极少变动的 SQLite CGO 子包并预编译到构建层缓存，后续改业务代码不再重编 sqlite3.c
COPY third_party ./third_party
COPY internal/sqlite ./internal/sqlite
RUN set -eux; \
    CC_BIN="gcc"; \
    if [ -n "${TARGETARCH}" ] && [ "${TARGETARCH}" != "${BUILDARCH}" ]; then \
      case "${TARGETARCH}" in \
        arm64) CC_BIN="aarch64-linux-gnu-gcc" ;; \
        arm)   CC_BIN="arm-linux-gnueabihf-gcc" ;; \
        amd64) CC_BIN="x86_64-linux-gnu-gcc" ;; \
      esac; \
    fi; \
    CGO_ENABLED=1 GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH:-${BUILDARCH}}" CC="${CC_BIN}" \
      go build -trimpath -buildvcs=false -tags "netgo osusergo" ./internal/sqlite

COPY cmd ./cmd
COPY internal ./internal
COPY public ./public
RUN set -eux; \
    CC_BIN="gcc"; \
    if [ -n "${TARGETARCH}" ] && [ "${TARGETARCH}" != "${BUILDARCH}" ]; then \
      case "${TARGETARCH}" in \
        arm64) CC_BIN="aarch64-linux-gnu-gcc" ;; \
        arm)   CC_BIN="arm-linux-gnueabihf-gcc" ;; \
        amd64) CC_BIN="x86_64-linux-gnu-gcc" ;; \
      esac; \
    fi; \
    CGO_ENABLED=1 GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH:-${BUILDARCH}}" CC="${CC_BIN}" \
      go build -trimpath -buildvcs=false -tags "netgo osusergo" \
      -ldflags "-s -w -X main.Version=${VERSION} -extldflags -static" \
      -o /out/emby-in-one-next ./cmd/emby-in-one-next

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata wget && rm -rf /var/lib/apt/lists/*
WORKDIR /app
RUN mkdir -p /app/config /app/data /app/public
COPY public ./public
COPY --from=builder /out/emby-in-one-next ./emby-in-one-next
# 非 root 运行 (uid 1000，与 docker-compose.yml 的 user 一致)
RUN useradd -r -u 1000 -U -s /usr/sbin/nologin eio && chown -R eio:eio /app
USER eio
EXPOSE 8096
# 健康检查打的是 Emby 兼容的公开端点（改过 server.port 时需同步调整）
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8096/System/Info/Public || exit 1
CMD ["./emby-in-one-next"]
