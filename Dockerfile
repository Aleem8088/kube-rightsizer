# syntax=docker/dockerfile:1
# Multi-stage build from source, used for local images and the kind e2e test.
# Release images are built by GoReleaser from goreleaser.Dockerfile instead,
# reusing the release binaries.

FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG TARGETOS TARGETARCH VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/kube-rightsizer ./cmd/kube-rightsizer

# distroless/static: no shell, no package manager, runs as uid 65532.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/kube-rightsizer /usr/local/bin/kube-rightsizer
USER 65532:65532
# A one-shot CLI, not a server, so there is no HEALTHCHECK to run.
ENTRYPOINT ["/usr/local/bin/kube-rightsizer"]
