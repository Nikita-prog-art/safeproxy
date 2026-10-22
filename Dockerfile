# syntax=docker/dockerfile:1

FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags "-s -w \
      -X github.com/Nikita-prog-art/safeproxy/internal/version.Version=${VERSION} \
      -X github.com/Nikita-prog-art/safeproxy/internal/version.Commit=${COMMIT} \
      -X github.com/Nikita-prog-art/safeproxy/internal/version.Date=${DATE}" \
    -o /out/safeproxy ./cmd/safeproxy

FROM alpine:3.20
RUN apk add --no-cache ca-certificates \
    && addgroup -g 65532 -S safeproxy \
    && adduser -u 65532 -S -G safeproxy -H safeproxy \
    && mkdir -p /tmp \
    && chmod 1777 /tmp
COPY --from=build /out/safeproxy /usr/local/bin/safeproxy
USER 65532:65532
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/safeproxy"]
