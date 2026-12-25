VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# Release tags are v-prefixed; the binary reports the bare semver ("gokupper 1.1.0").
VERSION := $(patsubst v%,%,$(VERSION))
UPDATE_REPO ?= GokhanOfficial/Gokupper

# -s -w strips the symbol table and DWARF; the two -X values are what
# `gokupper version` and the self-updater read at runtime.
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.updateRepo=$(UPDATE_REPO)

.PHONY: build vet test test-race test-docker dist clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o gokupper .

vet:
	go vet ./...

test:
	go test ./... -count=1

test-race:
	go test -race ./... -count=1

# Real containers: only on a Docker daemon that runs nothing else.
test-docker:
	GOKUPPER_DOCKER_TESTS=1 go test -timeout 15m -run '^TestDocker' -count=1 -v .

dist:
	VERSION="$(VERSION)" UPDATE_REPO="$(UPDATE_REPO)" ./build.sh

clean:
	rm -rf gokupper dist
