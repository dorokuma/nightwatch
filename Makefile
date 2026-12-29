.PHONY: all build test vet fmt fmt-check check release-check release-artifacts clean

BINARY := bin/nightwatch
GO ?= go
VERSION := $(shell tr -d '[:space:]' < VERSION 2>/dev/null || echo 0.1.0)
LDFLAGS := -s -w -X main.version=$(VERSION)

all: check

build:
	@mkdir -p bin
	CGO_ENABLED=0 $(GO) build -p 1 -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/nightwatch

fmt:
	gofmt -s -w .

fmt-check:
	@unformatted="$$(gofmt -s -l .)" || exit $$?; \
	if [ -n "$$unformatted" ]; then \
		echo "ERROR: the following Go files are not formatted with 'gofmt -s':"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

vet:
	$(GO) vet -p 1 ./...

test:
	$(GO) test -race -p 1 -count=1 -timeout 120s ./...

check: fmt-check vet test build
	@echo "✅ nightwatch make check passed (gofmt + go vet + go test -race + build)"

release-check:
	./scripts/release-check.sh

release-artifacts:
	@rm -rf dist && mkdir -p dist
	@for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do \
		os=$${target%/*}; arch=$${target#*/}; \
		out="dist/nightwatch-$(VERSION)-$$os-$$arch"; \
		echo "Building $$out ..."; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -p 1 -trimpath -ldflags "$(LDFLAGS)" -o "$$out" ./cmd/nightwatch; \
	done
	@(cd dist && sha256sum nightwatch-$(VERSION)-* > SHA256SUMS)
	@ls -lh dist/

clean:
	rm -rf bin/ dist/
