# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/bonuri-sync ./cmd/server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H -u 10001 bonuri \
    && mkdir -p /data/blobs \
    && chown -R bonuri:bonuri /data

COPY --from=builder /out/bonuri-sync /usr/local/bin/bonuri-sync

USER bonuri
WORKDIR /data
EXPOSE 8080

ENV LISTEN_ADDR=:8080 \
    BLOBS_DIR=/data/blobs

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://127.0.0.1:8080/v1/health || exit 1

ENTRYPOINT ["/usr/local/bin/bonuri-sync"]
