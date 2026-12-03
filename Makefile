# goi — the same commands CI runs (.github/workflows/test.yml).

GO          ?= go
OUT_DIR     ?= bin
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null)
STATICCHECK ?= honnef.co/go/tools/cmd/staticcheck@v0.8.2
COVER_OUT   ?= cover.out

.PHONY: all build test lint cover clean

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

clean:
	$(GO) clean
	rm -f $(OUT_DIR)/goi $(COVER_OUT)
