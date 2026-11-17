IMAGE ?= golang:1.25
VOL ?= aru-go-cache
UID := $(shell id -u)
GID := $(shell id -g)

export VERSION

QUALITY_ARTIFACT_MOUNT = $(if $(strip $(GATE_ARTIFACT_DIR)),-v "$(GATE_ARTIFACT_DIR):$(GATE_ARTIFACT_DIR)",)

DOCKER := docker run --rm --user $(UID):$(GID) \
	-e HOME=/tmp \
	-e GOCACHE=/cache/go-build \
	-e GOMODCACHE=/cache/go-mod \
	-e GOPATH=/cache/go-path \
	-e GOTMPDIR=/tmp \
	-e GOFLAGS=-buildvcs=false \
	-e VERSION \
	-e GATE_ARTIFACT_DIR \
	-e GATE_QUALITY_JUNIT \
	-e GATE_QUALITY_FAILED_NODEIDS \
	-v "$(CURDIR)":/src \
	-v $(VOL):/cache \
	$(QUALITY_ARTIFACT_MOUNT) \
	-w /src \
	$(IMAGE)

.PHONY: cache-init lint test dist

cache-init:
	@docker volume create $(VOL) >/dev/null
	@docker run --rm -v $(VOL):/cache $(IMAGE) chown -R $(UID):$(GID) /cache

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

test: cache-init
	@if [ -n "$$GATE_QUALITY_JUNIT" ]; then \
		$(DOCKER) bash -ec 'set -o pipefail; CGO_ENABLED=1 go test -json -race ./... | go run ./internal/gatequality/junitcmd'; \
	else \
		$(DOCKER) env CGO_ENABLED=1 go test -race ./...; \
	fi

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
