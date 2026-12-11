# Build the embedded Switchyard guest from the exact commit chosen for this build.
ARG SWITCHYARD_SOURCE=checkout
FROM rust:bookworm AS switchyard
ARG SWITCHYARD_COMMIT
WORKDIR /src
RUN test -n "${SWITCHYARD_COMMIT}" \
    && git init -q . \
    && git fetch --depth=1 https://github.com/NVIDIA-NeMo/Switchyard "${SWITCHYARD_COMMIT}" \
    && git checkout --detach FETCH_HEAD \
    && test "$(git rev-parse HEAD)" = "${SWITCHYARD_COMMIT}"
RUN rustup target add wasm32-wasip1
RUN --mount=type=cache,target=/usr/local/cargo/registry \
    --mount=type=cache,id=switchyard-wasm,target=/src/target \
    cargo build --locked --release --target wasm32-wasip1 -p switchyard-ffi \
    && mkdir -p bindings/go/internal/wasm \
    && cp target/wasm32-wasip1/release/switchyard_ffi.wasm bindings/go/internal/wasm/switchyard.wasm

# ---- web UI ----
FROM node:22-bookworm-slim AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# ---- Go dependencies, from a checkout in CI or a published module on release ----
FROM golang:1.26-bookworm AS deps
WORKDIR /src
COPY go.mod go.sum ./

FROM deps AS deps-checkout
COPY --from=switchyard /src/bindings/go/go.mod /src/bindings/go/go.sum ./third_party/switchyard/bindings/go/
RUN go mod download
COPY --from=switchyard /src/bindings/go ./third_party/switchyard/bindings/go
COPY --from=switchyard /src/LICENSE /src/NOTICE /sdk-license/

FROM deps AS deps-release
RUN module=github.com/NVIDIA-NeMo/Switchyard/bindings/go \
    && test "$(go list -mod=readonly -m -f '{{.Version}} {{if .Replace}}replaced{{end}}' "$module")" = "v0.5.0 " \
    && go mod download \
    && dir="$(go list -mod=readonly -m -f '{{.Dir}}' "$module")" \
    && test -f "$dir/LICENSE" && test -f "$dir/NOTICE" \
    && mkdir /sdk-license && cp "$dir/LICENSE" "$dir/NOTICE" /sdk-license/

# ---- yardmaster ----
FROM deps-${SWITCHYARD_SOURCE} AS yardmaster
ARG VERSION=dev
ARG SWITCHYARD_COMMIT
ARG SWITCHYARD_SOURCE
COPY cmd ./cmd
COPY internal ./internal
COPY --from=web /web/dist ./internal/httpapi/dist
RUN if [ "${SWITCHYARD_SOURCE}" = release ]; then SWITCHYARD_COMMIT=v0.5.0; fi \
    && CGO_ENABLED=0 go build -mod=readonly -trimpath \
        -ldflags "-s -w -X main.version=${VERSION} -X main.switchyardVersion=${SWITCHYARD_COMMIT}" \
        -o /yardmaster ./cmd/yardmaster

# ---- final image ----
FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install --no-install-recommends -y ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 1000 yardmaster \
    && useradd --uid 1000 --gid 1000 --home-dir /data --no-create-home yardmaster \
    && mkdir -p /data && chown 1000:1000 /data
COPY --from=yardmaster /sdk-license/ /usr/share/doc/switchyard/
COPY --from=yardmaster /yardmaster /usr/local/bin/yardmaster
ENV HOME=/data \
    YARDMASTER_DATA=/data
USER 1000:1000
VOLUME /data
EXPOSE 8080 8443
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s \
    CMD ["yardmaster", "healthcheck"]
ENTRYPOINT ["yardmaster"]
CMD ["serve"]
