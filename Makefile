IMAGE ?= golang:1.25
VOL ?= aru-go-cache
UID := $(shell id -u)
GID := $(shell id -g)

DOCKER := docker run --rm --user $(UID):$(GID) \
	-e HOME=/tmp \
	-e GOCACHE=/cache/go-build \
	-e GOMODCACHE=/cache/go-mod \
	-e GOPATH=/cache/go-path \
	-e GOTMPDIR=/tmp \
	-e GOFLAGS=-buildvcs=false \
	-v "$(CURDIR)":/src \
	-v $(VOL):/cache \
	-w /src \
	$(IMAGE)

.PHONY: cache-init lint test

cache-init:
	@docker volume create $(VOL) >/dev/null
	@docker run --rm -v $(VOL):/cache $(IMAGE) chown -R $(UID):$(GID) /cache

lint: cache-init
	$(DOCKER) bash -ec 'set -euo pipefail; \
		unformatted=$$(gofmt -l .); \
		if [ -n "$$unformatted" ]; then echo "gofmt needed:"; echo "$$unformatted"; exit 1; fi; \
		go vet ./...; \
		CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...; \
		CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ./...; \
		CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...; \
		bad=$$(go list -deps -f "{{if not .Standard}}{{.ImportPath}}{{end}}" ./gateway | awk "/\\/adapter\\// && !/\\/decl$$/"); \
		if [ -n "$$bad" ]; then echo "gateway imported adapter execution packages:"; echo "$$bad"; exit 1; fi'

test: cache-init
	$(DOCKER) env CGO_ENABLED=1 go test -race ./...
