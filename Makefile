.PHONY: check secrets test build dev hooks

# A proxy that refuses, loopback excepted: a test that forgets to replace a host fails instead of reaching it.
OFFLINE = HTTPS_PROXY=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 NO_PROXY=127.0.0.1,localhost

# The secret scan, formatting, vet, lint and tests. CI also runs the race detector and govulncheck,
# reviews dependency changes and builds the image.
check: secrets
	@test -z "$$(gofmt -l .)" || { echo "run gofmt on:"; gofmt -l .; exit 1; }
	go vet ./...
	golangci-lint run ./...
	$(MAKE) test

secrets:
	scripts/hooks/scan

test:
	go mod download
	$(OFFLINE) go test -p 4 ./...

build:
	CGO_ENABLED=0 go build -trimpath -o bin/yandex-mcp ./cmd/yandex-mcp

dev:
	go run ./cmd/dev

# Installs the pre-push hook in this clone, unless a hook of that name is already there.
hooks:
	@hook="$$(git rev-parse --git-path hooks/pre-push)"; \
	if [ -e "$$hook" ] || [ -L "$$hook" ]; then \
		echo "$$hook exists; call $(CURDIR)/scripts/hooks/pre-push from it"; exit 1; \
	fi; \
	mkdir -p "$$(dirname "$$hook")" && ln -s "$(CURDIR)/scripts/hooks/pre-push" "$$hook" && echo "installed $$hook"
