# Run it on your own computer

For you alone, on macOS or Linux (on Windows use WSL, as `link` would show the cookies there). You need [Go](https://go.dev/dl/) and [Claude Code](https://code.claude.com/docs) or Claude Desktop.

```sh
git clone https://github.com/rossetv/yandex-mcp.git && cd yandex-mcp
make build
bin/yandex-mcp link
claude mcp add yandex --scope user -- "$PWD/bin/yandex-mcp" stdio
```

`link` asks for [two cookies from your browser](linking.md#find-the-two-cookies).

> [!IMPORTANT]
> [They sign in to your whole Yandex account](linking.md#what-they-give-access-to), not only Yandex Eats.

## Claude Desktop

Instead of the last command, open Settings → Developer → Edit Config and add the server, with the full path of your clone:

```json
{
  "mcpServers": {
    "yandex": { "command": "/full/path/to/yandex-mcp/bin/yandex-mcp", "args": ["stdio"] }
  }
}
```

## Choose an address and a card

With several saved addresses, list them and pick one:

```sh
bin/yandex-mcp set address
bin/yandex-mcp set address <id>
```

`set card` works the same way, for [ordering](ordering.md). Yandex Eats lists cards only while you have a basket. After linking again, choose both anew.

## Remove it

First look in the Yandex Eats app for any order whose outcome is unclear: deleting the files forgets it, and you could pay twice.

```sh
claude mcp remove yandex --scope user
```

In Claude Desktop, delete the entry instead and quit the app. Then delete the folders `yandex-mcp` (the stored cookies) and `yandex-mcp-key` (their key) in your config folder: `~/Library/Application Support` on macOS, `~/.config` on Linux (or `XDG_CONFIG_HOME`, if set). If you set `YANDEX_MCP_DATA_DIR` or `YANDEX_MCP_KEY_FILE`, delete those instead. This does not [sign you out at Yandex](linking.md#unlink).

To change a [setting](settings.md), add `--env NAME=value` to the `claude mcp add` command, and put the same `NAME=value` in front of `link` and `set`.
