# yandex-mcp

Claude does your [Yandex Eats](https://eda.yandex.kz) grocery shopping. You say what you need, it fills your basket, you pay.

<p align="center"><img src="docs/how-it-works.svg" alt="You ask Claude for carbonara. Claude finds a store that delivers and fills your Yandex Eats basket with the exact bill. You pay in the Yandex Eats app, or let Claude order." width="830"></p>

> [!WARNING]
> **Unofficial.** It uses Yandex Eats' private web API, which can change without notice. Yandex Eats' terms forbid automated
> use, so your account could be suspended.

## Ask for things like

- "Milk, eggs and 500 g of mince from the cheapest store near me."
- "The same as last week, but without the beer."
- "Show me the olive oils they have."
- "Where is my order?"

## Set it up

| You want it | Do this |
|---|---|
| On claude.ai and your phone, or for several people | [Host it](docs/hosting.md) |
| Only on your own computer | The four commands below |

With [Go](https://go.dev/dl/) and [Claude Code](https://code.claude.com/docs) installed:

```sh
git clone https://github.com/rossetv/yandex-mcp.git && cd yandex-mcp
make build
bin/yandex-mcp link
claude mcp add yandex --scope user -- "$PWD/bin/yandex-mcp" stdio
```

`link` asks for a sign-in link. Request a sign-in email at wolt.com and **copy** the link from it. Don't open it: it works once.

Link the Yandex account you already order with. Yandex Eats treats a second account as a duplicate and can ban you for it. Prefer the sign-in link: it gives this server a sign-in of its own. Pasting a browser's `__wrtoken` cookie instead uses up that browser's sign-in, so close Yandex Eats there and do not open it again in that browser, or Yandex Eats may end the link.

On your own computer, Yandex Eats sees a desktop Chrome on a Mac, the one built into this version of the server, in your computer's time zone; there is no setting for it.

In Claude Desktop, add it to the config file instead: the command is the full path of `bin/yandex-mcp`, with the argument `stdio`.

If your Yandex account has several addresses, `bin/yandex-mcp set address` lists them and `bin/yandex-mcp set address <id>` picks one.

## More

- [Let Claude order](docs/ordering.md): off by default, and what keeps it safe
- [Host it](docs/hosting.md): install, settings, and what to do about a lost key
- [Contribute](CONTRIBUTING.md) · [Report a vulnerability](SECURITY.md) · [GNU GPL](LICENSE)
