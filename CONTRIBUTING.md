# Contributing

Pull requests are welcome. For a large change, open a draft that describes it before you code. Report a vulnerability [privately](SECURITY.md).

## Run it

You need Go 1.27.5, and nothing real: `make dev` uses a fake Yandex Eats and a fake sign-in.

```sh
git clone https://github.com/rossetv/yandex-mcp.git && cd yandex-mcp
make dev                        # open http://127.0.0.1:8080
go run ./cmd/dev -ordering      # the same, with the ordering tools
```

## Find your way

Everything is in `internal/`:

<p align="center"><img src="docs/code-map.svg" alt="access checks the sign-in; mcp or site answers; order, shop and images do the work; accounts opens the person's record and session; yandex sends the calls and vault encrypts the records." width="830"></p>

## Send it

1. Branch from `main`: `fix/…`, `feat/…` or `ci/…`.
2. Add tests: one for new behaviour, or one that fails without your fix.
3. Run `make check`. It needs [gitleaks](https://github.com/gitleaks/gitleaks) and [golangci-lint](https://golangci-lint.run). `make hooks` runs it before every push.
4. Use [Conventional Commits](https://www.conventionalcommits.org/), one logical change each, and sign them.

Comment only a why that the code cannot show. For a bug, say which commit or image you ran, and leave secrets out of the logs.
