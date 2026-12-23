ARG SOURCE_VERSION=1.36.2

FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY .cloner-image/go.mod ./
COPY .cloner-image/cmd ./cmd
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build -ldflags="-s -w" -o /out/icloudpd-webui ./cmd/server

FROM docker.io/icloudpd/icloudpd:${SOURCE_VERSION}
ARG SOURCE_VERSION
ENV ICLOUDPD_VERSION=${SOURCE_VERSION} \
    TZ=Asia/Shanghai \
    DATA_DIR=/data \
    HOME_MOUNT=/mnt/home \
    LISTEN_ADDR=0.0.0.0:8086 \
    ICLOUDPD_BIN=/app/icloudpd \
    UPSTREAM_WEBUI_URL=http://127.0.0.1:8080
COPY --from=builder /out/icloudpd-webui /usr/local/bin/icloudpd-webui
RUN chmod 755 /usr/local/bin/icloudpd-webui
EXPOSE 8086
ENTRYPOINT ["/usr/local/bin/icloudpd-webui"]
