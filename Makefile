VERSION ?= dev
LDFLAGS := -s -w -X bento/internal/cli.Version=$(VERSION)
LINUX_ARCH ?= $(shell go env GOARCH)

.PHONY: build web go linux test test-docker vet

build: web go linux

web:
	cd web && pnpm install --frozen-lockfile && pnpm build

go:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/bento ./cmd/bento

# The gate runs in a Linux container, so a runner on another system needs this build.
linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(LINUX_ARCH) go build -trimpath -ldflags "$(LDFLAGS)" -o bin/bento-linux ./cmd/bento

vet:
	go vet ./...

test:
	go test -short ./...
	cd web && pnpm typecheck && pnpm test

test-docker:
	go test ./...
