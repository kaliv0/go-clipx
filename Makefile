GOLANGCI_VERSION ?= v2.15.0

.PHONY: help tidy vet lint staticcheck build test test-race test-x11 test-wayland all

help:
	@echo "Targets:"
	@echo "  tidy          go mod tidy"
	@echo "  vet           go vet ./..."
	@echo "  lint          golangci-lint via go run ($(GOLANGCI_VERSION))"
	@echo "  staticcheck   staticcheck ./..."
	@echo "  build         go build -v ./..."
	@echo "  test          go test ./... (overwrites your clipboard)"
	@echo "  test-race     go test -race ./... (overwrites your clipboard)"
	@echo "  test-x11      X11 tests in a container"
	@echo "  test-wayland  Wayland tests in a container"
	@echo "  all           tidy, lint, build, test-race"

tidy:
	go mod tidy

vet:
	go vet ./...

lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION) run ./...

staticcheck:
	go run honnef.co/go/tools/cmd/staticcheck@latest ./...

build:
	go build -v ./...

test:
	go test ./...

test-race:
	go test -race ./...

test-x11:
	hack/test-linux.sh

test-wayland:
	hack/test-wayland.sh

all: tidy lint build test-race
