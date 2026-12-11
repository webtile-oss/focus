# webtile-focus build, test, and quality-gate targets.

MODULE  := github.com/webtile-oss/focus
BIN     := bin/webtile-focus
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X $(MODULE)/internal/version.Version=$(VERSION) -X $(MODULE)/internal/version.Commit=$(COMMIT) -X $(MODULE)/internal/version.Date=$(DATE)
ALLOWED_LICENSES := MIT,BSD-2-Clause,BSD-3-Clause,Apache-2.0,ISC,Unlicense

.PHONY: build test test-race test-stress check-install bench lint vet vet-cross fmt fmt-check tidy-check vuln check-licenses clean check

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/webtile-focus

test:
	go test ./...

test-race:
	go test -race ./...

test-stress:
	go test -race -count=5 ./...

check-install:
	@test -n "$(TMPDIR)" || { echo "check-install needs TMPDIR, the disk-backed scratch directory" >&2; exit 1; }
	sh scripts/install_test.sh

bench:
	go test -run xxx -bench . -benchmem ./...

lint:
	golangci-lint run ./...

vet:
	go vet ./...

vet-cross:
	GOOS=windows GOARCH=amd64 go vet ./...
	GOOS=darwin GOARCH=arm64 go vet ./...
	GOOS=linux GOARCH=arm64 go vet ./...

fmt:
	gofmt -s -w .

fmt-check:
	@test -z "$$(gofmt -s -l .)" || { gofmt -s -l .; echo "gofmt: run make fmt"; exit 1; }

tidy-check:
	go mod tidy -diff

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

check-licenses:
	go run github.com/google/go-licenses@v1.6.0 check ./... --allowed_licenses=$(ALLOWED_LICENSES)

clean:
	rm -f $(BIN)

check: fmt-check tidy-check vet lint test-race build
