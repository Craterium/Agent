# Craterium agent. Run `make help` for the targets.

VERSION ?= dev

ifeq ($(OS),Windows_NT)
EXE := .exe
endif

BIN     := bin/craterium-agent$(EXE)
LDFLAGS := -s -w -X main.version=$(VERSION)

.DEFAULT_GOAL := help
.PHONY: help build test vet fmt check notices docker snapshot clean

help: ## show this help
	@grep -hE '^[a-z -]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  \033[1m%-12s\033[0m %s\n", $$1, $$2}'

build: ## static binary: bin/craterium-agent (VERSION=... sets -version)
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BIN) ./cmd/craterium-agent

test: ## Go tests
	go test -cover ./...

vet:
	go vet ./...
	GOOS=windows GOARCH=amd64 go vet ./...
	GOOS=darwin GOARCH=arm64 go vet ./...

fmt: ## format Go code
	gofmt -s -w cmd internal tools

check: vet test ## vet (all release targets), tests, third-party notices up to date, shellcheck install.sh
	@out=$$(gofmt -l cmd internal tools); if [ -n "$$out" ]; then echo "not gofmt'ed:"; echo "$$out"; exit 1; fi
	go run ./tools/notices -check
	@if command -v shellcheck >/dev/null; then shellcheck -s sh install.sh; else echo "shellcheck not installed, skipped"; fi

notices: ## regenerate THIRD_PARTY_NOTICES.txt (fails on licenses not compatible with AGPL-3.0)
	go run ./tools/notices

docker: ## local image craterium-agent:latest
	docker build --build-arg VERSION=$(VERSION) -t craterium-agent:latest .

snapshot: ## release archives in dist/ without publishing or signing (needs goreleaser)
	goreleaser release --snapshot --clean --skip=sign

clean:
	rm -rf bin dist
