SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GO ?= go
DOCKER ?= docker
HELM ?= helm
CONTROLLER_GEN_VERSION := v0.23.0
GOOS ?= linux
GOARCH ?= $(shell $(GO) env GOARCH)
ARCHS ?= amd64 arm64
PLATFORMS ?= linux/amd64,linux/arm64
REGISTRY ?= ghcr.io/kcrow-io
TAG ?= dev
CONTROLLER_IMAGE ?= $(REGISTRY)/model-manager
TOOL_IMAGE ?= $(REGISTRY)/model-manager-tool
GO_IMAGE ?= golang:1.26.0-bookworm
RUNTIME_IMAGE ?= busybox:1.36
GOPROXY ?= https://goproxy.cn,direct
CHART := charts/model-manager
IMAGE_BUILD_ARGS = --build-arg "GO_IMAGE=$(GO_IMAGE)" --build-arg "RUNTIME_IMAGE=$(RUNTIME_IMAGE)" --build-arg "GOPROXY=$(GOPROXY)"

.PHONY: help generate manifests fmt fmt-check vet test race build build-arch build-amd64 build-arm64 build-all check ci chart-sync chart-check chart-package docker-build docker-build-amd64 docker-build-arm64 docker-push docker-push-all docker-buildx

help: ## Show available targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "%-23s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

generate: ## Generate API deepcopy methods
	$(GO) run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION) object paths=./api/...

manifests: ## Generate CRDs/RBAC and sync chart copies
	$(GO) run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION) crd rbac:roleName=model-manager-controller paths=./api/... paths=./internal/controller/... output:crd:artifacts:config=config/crd output:rbac:artifacts:config=config/rbac
	$(MAKE) chart-sync

fmt: ## Format Go code
	gofmt -w api cmd internal hack

fmt-check: ## Reject unformatted Go code without rewriting it
	@files="$$(gofmt -l api cmd internal hack)"; if [[ -n "$$files" ]]; then printf '%s\n' "$$files"; exit 1; fi

vet: ## Run Go static analysis
	$(GO) vet -mod=readonly ./...

test: ## Run Go tests with coverage
	mkdir -p artifacts
	$(GO) test -mod=readonly -count=1 -coverprofile=artifacts/coverage.out ./...

race: ## Run race detector (requires a C compiler)
	CGO_ENABLED=1 $(GO) test -mod=readonly -race ./...

build: ## Build native static binaries into bin/ for local use
	CGO_ENABLED=0 $(GO) build -mod=readonly -trimpath -ldflags='-s -w' -o bin/controller ./cmd/controller
	CGO_ENABLED=0 $(GO) build -mod=readonly -trimpath -ldflags='-s -w' -o bin/model-tool ./cmd/model-tool

build-arch: ## Cross-build both binaries into bin/GOOS/GOARCH/
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO) build -mod=readonly -trimpath -ldflags='-s -w' -o bin/$(GOOS)/$(GOARCH)/controller ./cmd/controller
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO) build -mod=readonly -trimpath -ldflags='-s -w' -o bin/$(GOOS)/$(GOARCH)/model-tool ./cmd/model-tool

build-amd64: ## Cross-build linux/amd64 binaries
	$(MAKE) build-arch GOOS=linux GOARCH=amd64

build-arm64: ## Cross-build linux/arm64 binaries
	$(MAKE) build-arch GOOS=linux GOARCH=arm64

build-all: ## Cross-build linux binaries for ARCHS (default amd64 arm64)
	@for arch in $(ARCHS); do $(MAKE) build-arch GOOS=linux GOARCH="$$arch"; done

chart-sync: ## Copy generated CRDs/RBAC into the chart
	mkdir -p $(CHART)/crds $(CHART)/files
	cp config/crd/models.modelmanager.io_*.yaml $(CHART)/crds/
	cp config/rbac/role.yaml $(CHART)/files/rbac.yaml

chart-check: ## Lint/render chart and check deployment and RBAC contracts
	GO="$(GO)" HELM="$(HELM)" bash hack/verify-chart.sh

chart-package: chart-check ## Package chart into artifacts/ (no upload)
	mkdir -p artifacts
	$(HELM) package $(CHART) --destination artifacts

check: generate manifests fmt-check vet test build chart-check ## Generate and run local checks

ci: fmt-check vet test build chart-check ## Run non-mutating CI checks

docker-build: ## Build both images locally for GOARCH; never push
	$(DOCKER) build --platform linux/$(GOARCH) $(IMAGE_BUILD_ARGS) -f Dockerfile -t $(CONTROLLER_IMAGE):$(TAG)-$(GOARCH) .
	$(DOCKER) build --platform linux/$(GOARCH) $(IMAGE_BUILD_ARGS) -f Dockerfile.tool -t $(TOOL_IMAGE):$(TAG)-$(GOARCH) .

docker-build-amd64: ## Build/load both linux/amd64 images
	$(MAKE) docker-build GOARCH=amd64

docker-build-arm64: ## Build/load both linux/arm64 images
	$(MAKE) docker-build GOARCH=arm64

docker-push: docker-build ## Build/push both single-arch images with TAG-GOARCH tags
	$(DOCKER) push $(CONTROLLER_IMAGE):$(TAG)-$(GOARCH)
	$(DOCKER) push $(TOOL_IMAGE):$(TAG)-$(GOARCH)

docker-push-all: ## Build/push separate TAG-ARCH images for ARCHS
	@for arch in $(ARCHS); do $(MAKE) docker-push GOARCH="$$arch"; done

docker-buildx: ## Build/push both multi-arch TAG images (default amd64 + arm64)
	$(DOCKER) buildx build --platform $(PLATFORMS) $(IMAGE_BUILD_ARGS) -f Dockerfile -t $(CONTROLLER_IMAGE):$(TAG) --push .
	$(DOCKER) buildx build --platform $(PLATFORMS) $(IMAGE_BUILD_ARGS) -f Dockerfile.tool -t $(TOOL_IMAGE):$(TAG) --push .
