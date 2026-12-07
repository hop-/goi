# goi — the same commands CI runs (.github/workflows/test.yml).

GO          ?= go
OUT_DIR     ?= bin
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null)
STATICCHECK ?= honnef.co/go/tools/cmd/staticcheck@v0.8.2
COVER_OUT   ?= cover.out
BUF         ?= github.com/bufbuild/buf/cmd/buf@v1.76.0
ACTIONLINT  ?= github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

.PHONY: all build test lint cover actionlint proto proto-check clean

all: lint test build

build:
	CGO_ENABLED=0 $(GO) build -ldflags "-X github.com/hop-/goi/internal/cmd.Version=$(VERSION)" -o $(OUT_DIR)/goi .

test:
	$(GO) test -race ./...

lint:
	$(GO) build ./...
	@unformatted="$$(gofmt -l .)"; if [ -n "$$unformatted" ]; then echo "files need gofmt:"; echo "$$unformatted"; exit 1; fi
	$(GO) vet ./...
	$(GO) run $(STATICCHECK) ./...
	$(GO) mod tidy -diff

# Per-package statement coverage gate (>= 80%; see scripts/coverage-gate.sh).
cover:
	$(GO) test -race -coverprofile=$(COVER_OUT) ./...
	sh scripts/coverage-gate.sh $(COVER_OUT)

# Lint every workflow in .github/workflows (CI's actionlint job). It runs
# shellcheck on run: scripts when shellcheck is on PATH, as on CI runners.
actionlint:
	$(GO) run $(ACTIONLINT)

# Regenerate api/goi/v1 from proto/ (buf.gen.yaml). buf is pinned and run
# with "go run" so it stays out of go.mod; protoc-gen-go is the version in
# go.mod.
proto:
	$(GO) run $(BUF) lint
	$(GO) run $(BUF) generate

# What CI checks: the schema lints and the committed code is up to date.
proto-check: proto
	git diff --exit-code api/

clean:
	$(GO) clean
	rm -f $(OUT_DIR)/goi $(COVER_OUT)
