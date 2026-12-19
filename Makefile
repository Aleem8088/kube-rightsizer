BINARY        := kube-rightsizer
VERSION       ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS       := -s -w -X main.version=$(VERSION)
GO_IMAGE      ?= golang:1.27.5
LINT_IMAGE    ?= golangci/golangci-lint:v2.16.0
KIND_CLUSTER  ?= rightsizer-e2e

.PHONY: all build test lint fmt tidy cover docker-test docker-lint image e2e e2e-down snapshot clean

all: lint test build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/$(BINARY) ./cmd/kube-rightsizer

test:
	go test -race -count=1 ./...

cover:
	go test -count=1 -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

lint:
	golangci-lint run ./...

fmt:
	golangci-lint fmt ./...

tidy:
	go mod tidy

# The same checks without a local Go toolchain, using containers.
docker-test:
	docker run --rm -v "$(CURDIR):/src" -w /src -v kr-gomod:/go/pkg/mod $(GO_IMAGE) go test -count=1 ./...

docker-lint:
	docker run --rm -v "$(CURDIR):/src" -w /src -v kr-gomod:/go/pkg/mod $(LINT_IMAGE) golangci-lint run ./...

image:
	docker build --build-arg VERSION=$(VERSION) -t $(BINARY):dev .

# Spins up kind + a small Prometheus + sample workloads and runs the tool
# against them. Needs kind, kubectl, jq and docker. Takes ~6 minutes because
# Prometheus needs a few minutes of samples.
e2e: build image
	KIND_CLUSTER=$(KIND_CLUSTER) BIN=bin/$(BINARY) IMAGE=$(BINARY):dev ./test/e2e/run.sh

e2e-down:
	kind delete cluster --name $(KIND_CLUSTER)

snapshot:
	goreleaser release --snapshot --clean

clean:
	rm -rf bin dist coverage.out
