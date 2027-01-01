FROM golang:1.27-alpine AS builder

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Not -o twitch: /build/twitch is a source directory, so the binary would go
# inside it.
RUN CGO_ENABLED=0 GOOS=linux go build -o /out/twitch ./cli/twitch

# kei-proxy: the release pinned in deploy/kei (kei-proxy.version and its
# checksums in kei-proxy.sha256). KEI_PROXY_VERSION may be left empty or must
# equal the pin.
FROM alpine:3.24 AS kei-proxy

ARG TARGETARCH
ARG KEI_PROXY_VERSION=

RUN apk add --no-cache ca-certificates curl

COPY deploy/kei/kei-proxy.version deploy/kei/kei-proxy.sha256 deploy/kei/require-pinned-kei-proxy.sh deploy/kei/install-kei-proxy.sh /kei/
RUN version="$(sh /kei/require-pinned-kei-proxy.sh "$KEI_PROXY_VERSION" /kei/kei-proxy.version)" \
    && TARGETARCH="$TARGETARCH" sh /kei/install-kei-proxy.sh "$version" /kei/kei-proxy.sha256

FROM alpine:3.24

RUN apk add --no-cache ca-certificates

WORKDIR /app

EXPOSE 6060

COPY --from=builder /out/twitch /app/twitch
# Fail the build if the default command is not an executable file.
RUN test -f /app/twitch && test -x /app/twitch

# Pedro's tool templates, GitHub allowlist and info_lookup facts; the
# -toolsDir, -infoDir and -githubAllowlistFile defaults resolve under /app.
COPY --from=builder /build/configs/tools /app/configs/tools
COPY --from=builder /build/configs/info /app/configs/info

COPY --from=kei-proxy /usr/local/bin/kei-proxy /usr/local/bin/kei-proxy
COPY deploy/kei/entrypoint.sh /usr/local/bin/pedro-entrypoint

# kei-proxy keeps its state in /data/kei-proxy and its socket in /run/kei-proxy.
# Mount volumes on /data (not /data/kei-proxy, which UID 10001 must own) and
# /run/kei-proxy, writable by UID 10001.
RUN addgroup -g 10001 pedro \
    && adduser -D -u 10001 -G pedro pedro \
    && mkdir -p /data/kei-proxy /run/kei-proxy \
    && chown pedro:pedro /data /data/kei-proxy /run/kei-proxy \
    && chmod 0700 /data/kei-proxy /run/kei-proxy
USER 10001:10001

ENV KEI_RUNTIME_STATE_DIR=/data/kei-proxy \
    KEI_RUNTIME_SOCKET_PATH=/run/kei-proxy/runtime.sock

# The entrypoint starts kei-proxy and then the command. Overriding the
# entrypoint (`command:` in Kubernetes) skips kei-proxy.
ENTRYPOINT ["/usr/local/bin/pedro-entrypoint"]
CMD ["/app/twitch"]
