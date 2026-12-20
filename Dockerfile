FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/para ./cmd/para

FROM alpine:3.23 AS runtime
RUN apk add --no-cache ca-certificates \
    && mkdir -p /etc/para /var/lib/para \
    && touch /var/lib/para/.keep \
    && chown -R 10001:10001 /var/lib/para \
    && chmod 0700 /var/lib/para
COPY --from=build /out/para /usr/local/bin/para
USER 10001:10001
EXPOSE 8080
HEALTHCHECK --interval=15s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -q -T 2 -O /dev/null http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/para"]
CMD ["-config", "/etc/para/config.yaml"]

FROM alpine:3.23 AS codex-download
# Match the SHA-256 digests published for the official standalone musl assets.
RUN apk add --no-cache ca-certificates curl \
    && case "$(apk --print-arch)" in \
        x86_64) codex_arch=x86_64; sha256=8b465d21c85547983e2b4c789f5c05075b746fcff7cd67455b65481c78c93e74 ;; \
        aarch64) codex_arch=aarch64; sha256=822d7addc8c196cb61a6e34a6f5f95bbd8a60932c348784e70d6535582097a04 ;; \
        *) echo 'Codex login image supports only linux/amd64 and linux/arm64' >&2; exit 1 ;; \
    esac \
    && asset="codex-${codex_arch}-unknown-linux-musl" \
    && curl -fsSL --retry 3 -o /tmp/codex.tar.gz "https://github.com/openai/codex/releases/download/rust-v0.179.0/${asset}.tar.gz" \
    && printf '%s  %s\n' "$sha256" /tmp/codex.tar.gz | sha256sum -c - \
    && tar -xOzf /tmp/codex.tar.gz "$asset" > /codex \
    && chmod 0755 /codex \
    && rm /tmp/codex.tar.gz

FROM runtime AS codex-login
COPY --from=codex-download /codex /usr/local/bin/codex
ENV PARA_CODEX_EXECUTABLE=/usr/local/bin/codex

FROM runtime AS default
