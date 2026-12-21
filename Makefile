.PHONY: build install release lint test test-race check-build check

build:
	go build -o orgit .

install:
	go build -o ~/bin/orgit .

release:
	goreleaser release --clean

GOLANGCI_LINT ?= golangci-lint
LINT_VERSION = $(shell awk '$$1 == "golangci-lint" {print $$2}' .tool-versions)

lint:
	@test "$$($(GOLANGCI_LINT) version --short)" = "$(LINT_VERSION)" || { echo "Install golangci-lint $(LINT_VERSION)" >&2; exit 1; }
	$(GOLANGCI_LINT) config verify
	$(GOLANGCI_LINT) run ./...

test:
	go test ./...

test-race:
	go test -race -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out

check-build:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /dev/null .
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o /dev/null .
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o /dev/null .

check: lint test test-race check-build
