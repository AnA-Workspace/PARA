FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/para ./cmd/para

FROM alpine:3.23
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
