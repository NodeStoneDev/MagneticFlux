# MagneticFlux build targets.
#
# VERSION is stamped into the binary by the linker, so a released artifact can be identified with
# `magneticflux -version`. Override it on the command line: make build VERSION=1.2.3
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
GOFLAGS :=
BIN     := magneticflux

# Toolchain used for `make docker`. It must be >= the go directive in go.mod: the stdlib it
# compiles against ends up inside the image, advisories included.
GO_VERSION ?= 1.27

.PHONY: all build test race cover vet fmt lint tidy vuln docker keys clean verify

all: build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN) ./cmd/provider

test:
	go test ./...

race:
	go test -race ./...

cover:
	go test -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal
	@out="$$(gofmt -l cmd internal)"; if [ -n "$$out" ]; then echo "unformatted: $$out"; exit 1; fi

# golangci-lint is optional: the CI job installs it, a plain checkout may not have it.
lint:
	@command -v golangci-lint >/dev/null 2>&1 || { echo "golangci-lint not installed"; exit 1; }
	golangci-lint run ./...

tidy:
	go mod tidy
	go mod verify

vuln:
	@command -v govulncheck >/dev/null 2>&1 || { echo "govulncheck not installed: go install golang.org/x/vuln/cmd/govulncheck@latest"; exit 1; }
	govulncheck ./...

docker:
	docker build --build-arg GO_VERSION=$(GO_VERSION) --build-arg VERSION=$(VERSION) -t magneticflux:$(VERSION) .

# The same artifact the release workflow publishes: a git archive of the tagged tree, source only.
srcdist:
	mkdir -p dist
	git archive --format=tar.gz --prefix=magneticflux-$(VERSION)/ -o dist/magneticflux-$(VERSION)-src.tar.gz HEAD
	cd dist && sha256sum magneticflux-$(VERSION)-src.tar.gz > SHA256SUMS

# Generates a signing keypair into ./data/keys. Refuses to overwrite an existing key.
keys:
	./$(BIN) -keygen ./data/keys/minisign.key

# The same gate CI runs, in the same order.
verify: fmt vet test

clean:
	rm -f $(BIN) $(BIN).exe coverage.out
