# packsync — build / test / lint, plus reproducible Docker builds.
BINARY      := packsync
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GO_VERSION  := 1.22.2
LDFLAGS     := -s -w -X main.version=$(VERSION)
GOFILES     := $(shell find . -name '*.go' -not -path './vendor/*')
DIST        := dist
PLATFORMS   := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

.DEFAULT_GOAL := build

.PHONY: build
build: ## build the binary for the host (static, versioned)
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(BINARY) .

.PHONY: install
install: ## go install to GOBIN
	CGO_ENABLED=0 go install -trimpath -ldflags '$(LDFLAGS)' .

.PHONY: test
test: ## run tests with the race detector + coverage
	go test -race -cover ./...

.PHONY: fmt
fmt: ## gofmt -w
	gofmt -w $(GOFILES)

.PHONY: vet
vet: ## go vet
	go vet ./...

.PHONY: lint
lint: vet ## gofmt check + vet + staticcheck + golangci-lint (design tier)
	@test -z "$$(gofmt -l $(GOFILES))" || { echo 'gofmt needed on:'; gofmt -l $(GOFILES); exit 1; }
	@command -v staticcheck >/dev/null 2>&1 && staticcheck ./... || echo 'staticcheck not installed (skipping)'
	@command -v golangci-lint >/dev/null 2>&1 && golangci-lint run ./... || echo 'golangci-lint not installed (skipping)'

.PHONY: metrics
metrics: ## report cyclomatic + cognitive complexity (gocyclo, gocognit)
	@command -v gocyclo  >/dev/null 2>&1 && { echo '# cyclomatic';  gocyclo  -top 10 $(GOFILES); } || echo 'gocyclo not installed'
	@command -v gocognit >/dev/null 2>&1 && { echo '# cognitive';   gocognit -top 10 $(GOFILES); } || echo 'gocognit not installed'

.PHONY: tidy
tidy: ## go mod tidy
	go mod tidy

.PHONY: clean
clean: ## remove build artifacts
	rm -rf $(BINARY) $(DIST)

# ---- reproducible Docker builds (Go toolchain pinned in the Dockerfile) ----

.PHONY: docker-build
docker-build: ## build a static linux/amd64 binary in Docker -> ./dist/packsync
	DOCKER_BUILDKIT=1 docker build \
	  --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(VERSION) \
	  --target artifact --output type=local,dest=$(DIST) .
	@echo "-> $(DIST)/packsync"

.PHONY: docker-image
docker-image: ## build a runnable image (packsync + aws + oras)
	DOCKER_BUILDKIT=1 docker build \
	  --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(VERSION) \
	  --target run -t $(BINARY):$(VERSION) .

.PHONY: dist
dist: ## cross-compile static binaries for all platforms in Docker -> ./dist
	@mkdir -p $(DIST)
	@for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; \
	  echo "building $$os/$$arch"; \
	  DOCKER_BUILDKIT=1 docker build \
	    --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(VERSION) \
	    --build-arg TARGETOS=$$os --build-arg TARGETARCH=$$arch \
	    --target artifact --output type=local,dest=$(DIST)/$$os-$$arch . && \
	  mv $(DIST)/$$os-$$arch/packsync $(DIST)/packsync-$$os-$$arch && \
	  rmdir $(DIST)/$$os-$$arch; \
	done
	@ls -1 $(DIST)/packsync-*

.PHONY: help
help: ## list targets
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
	  awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'
