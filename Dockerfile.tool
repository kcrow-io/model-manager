ARG GO_IMAGE=golang:1.26.0-bookworm
ARG RUNTIME_IMAGE=busybox:1.36
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS
ARG TARGETARCH
ARG GOPROXY=https://goproxy.cn,direct
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api/ api/
COPY internal/ internal/
COPY cmd/model-tool/ cmd/model-tool/
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags='-s -w' -o /model-tool ./cmd/model-tool

FROM ${RUNTIME_IMAGE}
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /model-tool /usr/local/bin/model-tool
ENTRYPOINT ["/usr/local/bin/model-tool"]
