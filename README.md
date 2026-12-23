# wolt-mcp

Claude does your [Wolt](https://wolt.com) grocery shopping. You say what you need, it fills your basket, you pay.

<p align="center"><img src="docs/how-it-works.svg" alt="You ask Claude for carbonara. Claude finds a store that delivers and fills your Wolt basket with the exact bill. You pay in the Wolt app, or let Claude order." width="830"></p>

> [!WARNING]
> **Unofficial.** It uses Wolt's private web API, which can change without notice. Wolt's terms forbid automated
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
git clone https://github.com/rossetv/wolt-mcp.git && cd wolt-mcp
make build
bin/wolt-mcp link
claude mcp add wolt --scope user -- "$PWD/bin/wolt-mcp" stdio
```

`link` asks for a sign-in link. Request a sign-in email at wolt.com and **copy** the link from it. Don't open it: it works once.

Link the Wolt account you already order with. Wolt treats a second account as a duplicate and can ban you for it. Prefer the sign-in link: it gives this server a sign-in of its own. Pasting a browser's `__wrtoken` cookie instead uses up that browser's sign-in, so close Wolt there and do not open it again in that browser, or Wolt may end the link.

On your own computer, Wolt sees a desktop Chrome on a Mac, the one built into this version of the server, in your computer's time zone; there is no setting for it.

In Claude Desktop, add it to the config file instead: the command is the full path of `bin/wolt-mcp`, with the argument `stdio`.

If your Wolt account has several addresses, `bin/wolt-mcp set address` lists them and `bin/wolt-mcp set address <id>` picks one.

## More

- [Let Claude order](docs/ordering.md): off by default, and what keeps it safe
- [Host it](docs/hosting.md): install, settings, and what to do about a lost key
- [Contribute](CONTRIBUTING.md) · [Report a vulnerability](SECURITY.md) · [GNU GPL](LICENSE)
