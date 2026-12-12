# Stage 1 (Build)
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

RUN apk add --update --no-cache git
WORKDIR /app/
COPY go.mod go.sum /app/
RUN go mod download
COPY . /app/
ARG VERSION=develop
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
    -ldflags="-s -w -X github.com/mythicalltd/feathernest/internal/system.Version=$VERSION" \
    -trimpath \
    -o feathernest \
    .

# Stage 2 (Final)
# Alpine rather than distroless: the loop disk quota needs mkfs.ext4, mount,
# losetup, resize2fs and e2fsck at runtime.
FROM alpine:3.22
RUN apk add --no-cache ca-certificates e2fsprogs e2fsprogs-extra util-linux tzdata
COPY --from=builder /app/feathernest /usr/bin/feathernest
CMD [ "/usr/bin/feathernest", "--config", "/etc/feathernest/config.yml" ]

EXPOSE 8090
