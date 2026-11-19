IMAGE ?= golang:1.25
TEST_IMAGE ?= aru-go-test-zsh:1.25
VOL ?= $(if $(GATE_HUB_GO_CACHE_DIR),$(GATE_HUB_GO_CACHE_DIR),aru-go-cache)
UID := $(shell id -u)
GID := $(shell id -g)

ifneq ($(GATE_HUB_GO_CACHE_DIR),)
CACHE_MOUNT = -v "$(VOL):/cache"
else
CACHE_MOUNT = -v $(VOL):/cache
endif

export VERSION

DOCKER := docker run --rm --user $(UID):$(GID) \
	-e HOME=/tmp \
	-e GOCACHE=/cache/go-build \
	-e GOMODCACHE=/cache/go-mod \
	-e GOPATH=/cache/go-path \
	-e GOTMPDIR=/tmp \
	-e GOFLAGS=-buildvcs=false \
	-e VERSION \
	-v "$(CURDIR)":/src \
	$(CACHE_MOUNT) \
	-w /src \
	$(IMAGE)
TEST_DOCKER := $(subst $(IMAGE),$(TEST_IMAGE),$(DOCKER))

.PHONY: cache-init lint test test-macos-signing test-image dist

ifneq ($(GATE_HUB_GO_CACHE_DIR),)
cache-init:
	@if [ ! -d "$(GATE_HUB_GO_CACHE_DIR)" ]; then echo "cache-init: GATE_HUB_GO_CACHE_DIR directory does not exist: $(GATE_HUB_GO_CACHE_DIR)" >&2; exit 1; fi
	@if [ ! -w "$(GATE_HUB_GO_CACHE_DIR)" ]; then echo "cache-init: GATE_HUB_GO_CACHE_DIR is not writable by UID $(UID): $(GATE_HUB_GO_CACHE_DIR)" >&2; exit 1; fi
else
cache-init:
	@docker volume create $(VOL) >/dev/null
	@docker run --rm -v $(VOL):/cache $(IMAGE) chown -R $(UID):$(GID) /cache
endif

lint: cache-init
	$(DOCKER) bash -ec 'set -euo pipefail; \
		bash scripts/lint-test-build.sh; \
		unformatted=$$(gofmt -l .); \
		if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi; \
		go vet ./...; \
		CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...; \
		CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...; \
		CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...; \
		bad=$$(go list -deps -f "{{if not .Standard}}{{.ImportPath}}{{end}}" ./gateway | awk "/\\/adapter\\// && !/\\/decl$$/"); \
		if [ -n "$$bad" ]; then echo "gateway imported adapter execution packages:"; echo "$$bad"; exit 1; fi'
	@if command -v zsh >/dev/null 2>&1; then \
		zsh -n packaging/macos/aru-node.zsh; \
		zsh -n packaging/macos/aru-signing.zsh; \
	else \
		echo "skip zsh -n: zsh not found"; \
	fi

test-image:
	printf 'FROM %s\nRUN apt-get update && apt-get install -y --no-install-recommends zsh && rm -rf /var/lib/apt/lists/*\n' '$(IMAGE)' | docker build -t '$(TEST_IMAGE)' -

test-macos-signing: cache-init test-image
	$(TEST_DOCKER) env CGO_ENABLED=1 go test -race ./packaging/macos

test: cache-init test-image
	$(TEST_DOCKER) env CGO_ENABLED=1 go test -race ./...

dist: cache-init
	@test -n "$$VERSION" || { echo "VERSION is required (for example: make dist VERSION=0.1.0)" >&2; exit 1; }
	$(DOCKER) bash -ec ' \
		set -euo pipefail; \
		version_re="^(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)(\\.(0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*))*))?(\\+[0-9A-Za-z-]+(\\.[0-9A-Za-z-]+)*)?$$"; \
		if [[ ! "$$VERSION" =~ $$version_re ]]; then echo "VERSION is not a valid version: $$VERSION" >&2; exit 1; fi; \
		rm -rf dist; mkdir -p dist; \
		for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do \
			os="$${target%/*}"; arch="$${target#*/}"; suffix=; \
			if [[ "$$os" == windows ]]; then suffix=.exe; fi; \
			CGO_ENABLED=0 GOOS="$$os" GOARCH="$$arch" go build -trimpath -ldflags="-X main.version=$$VERSION" -o "dist/aru_$${VERSION}_$${os}_$${arch}$$suffix" ./cmd/aru; \
		done; \
		(cd dist && sha256sum aru_$${VERSION}_* > SHA256SUMS)'
