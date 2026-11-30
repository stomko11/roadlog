# --- Build ---
# Pure Go (no cgo): the build runs natively and cross-compiles for every target platform.
ARG BUILDPLATFORM
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder
WORKDIR /app
COPY backend/go.mod backend/go.sum ./
RUN go mod download
COPY backend/ .
ARG VERSION=dev
ARG TARGETOS TARGETARCH TARGETVARIANT
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} \
    go build -trimpath -ldflags "-s -w -X main.Version=${VERSION}" -o roadlog .

# --- Runtime ---
FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /app/roadlog .
RUN mkdir -p /data
VOLUME /data
EXPOSE 3000
ENV DATA_DIR=/data
LABEL net.unraid.docker.icon="https://raw.githubusercontent.com/stomko11/roadlog/main/icon.png"
LABEL net.unraid.docker.webui="http://[IP]:[PORT:3000]/"
CMD ["./roadlog"]
