VERSION ?= dev
LDFLAGS := -s -w -X bento/internal/cli.Version=$(VERSION)
LINUX_ARCH ?= $(shell go env GOARCH)

.PHONY: build web go linux test test-docker test-e2e vet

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

test-docker: test-e2e
	go test ./...

# The real binaries on this machine's Docker, with a Git host and a registry of their own.
test-e2e:
	BENTO_E2E=1 go test -count=1 -timeout 10m -v ./internal/e2e
