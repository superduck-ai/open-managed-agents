# =============================================================================
# open-managed-agents — Go 编译 + 前端构建 + 运行镜像
# =============================================================================
#
# 构建：
#   docker buildx build --platform linux/amd64,linux/arm64 --provenance=false \
#     -t ghcr.io/superduck-ai/open-managed-agents:latest --push .
#
# 国内容户可用 --build-arg GOPROXY=https://goproxy.cn,direct 加速。
# 如需使用国内镜像源: --build-arg REGISTRY=docker.1ms.run/library

ARG REGISTRY=docker.io/library

# ---- Go 后端编译 ------------------------------------------------------------
FROM ${REGISTRY}/golang:1.27.4 AS go-builder

ARG GOPROXY=https://goproxy.cn,direct
ENV GOPROXY=${GOPROXY}

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN ./scripts/generate-go.sh
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /oma-server ./cmd/oma-server
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /oma-harness-worker ./cmd/oma-harness-worker
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /oma-tool-worker ./cmd/oma-tool-worker

# ---- 前端构建 (Bun) ---------------------------------------------------------
FROM ${REGISTRY}/node:22 AS web-builder

WORKDIR /web
COPY web/package.json web/bun.lock ./
RUN npm install -g bun && bun install
COPY web/ .
RUN bun run build

# ---- 运行镜像 ----------------------------------------------------------------
FROM ${REGISTRY}/debian:bookworm-slim

RUN apt-get update -qq \
    && apt-get install -y -qq --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/*

# Go 后端
COPY --from=go-builder /oma-server /usr/local/bin/oma-server
COPY --from=go-builder /oma-harness-worker /usr/local/bin/oma-harness-worker
COPY --from=go-builder /oma-tool-worker /usr/local/bin/oma-tool-worker

# 前端产物（Caddy 通过 compose volume 挂载使用）
COPY --from=web-builder /web/dist /web-dist


RUN useradd --no-create-home --shell /bin/false oma \
    && mkdir -p /etc/open-managed-agents/data \
    && chown -R oma:oma /web-dist /etc/open-managed-agents/data
USER oma

EXPOSE 8080

CMD ["/usr/local/bin/oma-server"]
