# 0.1.0+491d05e, with .dirty for a build that no commit describes. A runner may be
# one minor version older than the control service, not more.
VERSION ?= $(shell cat VERSION)+$(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)$(shell test -z "$$(git status --porcelain 2>/dev/null)" || echo .dirty)
LDFLAGS := -s -w -X bento/internal/cli.Version=$(VERSION)
LINUX_ARCH ?= $(shell go env GOARCH)

.PHONY: build web go linux test test-docker test-e2e startup sim vet race vuln check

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

race:
	go test -race -short ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

check: vet race vuln

test:
	go test -short ./...
	cd examples/shop && go test ./...
	cd web && pnpm typecheck && pnpm test

test-docker: test-e2e
	go test ./...

# The real binaries on this machine's Docker, with a Git host and a registry of their own.
test-e2e:
	BENTO_E2E=1 go test -count=1 -timeout 10m -v ./internal/e2e

# How long a push takes until its environment is ready, on a host without the
# images and on one that has them. PULL is how many seconds each download takes.
ROUNDS ?= 5
PULL ?= 10
startup:
	BENTO_E2E_STARTUP=$(ROUNDS) BENTO_E2E_PULL=$(PULL) go test -count=1 -timeout 30m -v -run 'TestStartup$$' ./internal/e2e | grep -E 'TIMING|FAIL|ok'

# The simulation of docs/DESIGN.md, "Simulation testing": the control plane on a
# simulated world, one scenario of actions and faults for each seed.
# make sim SEEDS=1-2000 WORKERS=8 runs more of them, make sim SEEDS=417 one.
# Each seed runs in a process with one processor, so that it repeats. PROCS=4
# gives each more, which finds other races and does not always repeat.
SEEDS ?= 1-300
sim:
	go test -count=1 -timeout 120m ./internal/sim -run 'TestSeeds$$' -sim.seeds=$(SEEDS) $(if $(WORKERS),-sim.workers=$(WORKERS)) $(if $(PROCS),-sim.procs=$(PROCS))
