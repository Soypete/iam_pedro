FROM golang:1.27-alpine AS builder

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -o twitch ./cli/twitch

FROM alpine:3.24

RUN apk add --no-cache ca-certificates

WORKDIR /app

EXPOSE 6060

COPY --from=builder /build/twitch /app/twitch

# Pedro's tool templates, GitHub allowlist and info_lookup facts; the
# -toolsDir, -infoDir and -githubAllowlistFile defaults resolve under /app.
COPY --from=builder /build/configs/tools /app/configs/tools
COPY --from=builder /build/configs/info /app/configs/info

CMD ["/app/twitch"]