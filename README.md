# yandex-mcp

Claude does your [Yandex Eats](https://eda.yandex.kz) shopping, from supermarkets and restaurants. You say what you want, it fills your basket, you pay.

<p align="center"><img src="docs/how-it-works.svg" alt="You ask Claude for a burger combo. It asks about the side, drink, sauce and extras in one message, then fills your Yandex Eats basket and shows the bill. You pay in Yandex Eats, or let Claude order." width="830"></p>

> [!WARNING]
> **Unofficial.** Yandex did not make this and does not endorse it. It uses the calls Yandex Eats' own web app makes, which
> are not a public API and can change without notice. Yandex's terms may forbid automated use, so your account could be suspended.

## Ask for things like

- "Milk, eggs and 500 g of mince from the supermarket near me."
- "Who has oat milk, and for how much?"
- "Make the drink a Fanta."
- "Where is my order?"

It covers Kazakhstan. Other countries' Yandex Eats sites are [a setting](docs/hosting.md#settings), but nobody has tried them. Yandex Lavka is left out.

## Set it up

| You want it | Do this |
|---|---|
| On claude.ai and your phone, or for several people | [Host it](docs/hosting.md) |
| Only on your own computer | The four commands below |

On macOS or Linux (on Windows use WSL, as `link` would show the cookies there), with [Go](https://go.dev/dl/) and [Claude Code](https://code.claude.com/docs) installed:

```sh
git clone https://github.com/rossetv/yandex-mcp.git && cd yandex-mcp
make build
bin/yandex-mcp link
claude mcp add yandex --scope user -- "$PWD/bin/yandex-mcp" stdio
```

`link` asks for two cookies. Sign in at [eda.yandex.kz](https://eda.yandex.kz), open the browser's developer tools, then **Application → Cookies → https://eda.yandex.kz**, and copy the values of `Session_id` and `sessionid2`.

> [!IMPORTANT]
> **These two cookies sign in to your whole Yandex account**, not only Yandex Eats: mail, files, taxi and payments too. The
> server keeps them encrypted and sends them to the Yandex Eats site and nowhere else. Signing out of Yandex in that
> browser, or changing your password, may end them, but this has not been checked.

In Claude Desktop, add it to the config file instead: the command is the full path of `bin/yandex-mcp`, with the argument `stdio`.

If your Yandex account has several addresses, `bin/yandex-mcp set address` lists them and `bin/yandex-mcp set address <id>` picks one.

## The tools

| | |
|---|---|
| Find | `find_stores`, `search_items`, `search_all_stores`, `item_options`, `get_item_images` |
| Fill a basket | `update_basket`, `view_baskets`, `clear_baskets` |
| Follow orders | `order_history`, `track_order` |
| Order, only [if you turn it on](docs/ordering.md) | `prepare_order`, `place_order`, `check_payment`, `resolve_order`, `set_order_limit` |

Claude warns you of a price that changed since a basket line was first seen. A restart, linking again or changing the line's choices forgets that first price, so a change across any of these goes unsaid.

## More

- [Let Claude order](docs/ordering.md): off by default, and what keeps it safe
- [Host it](docs/hosting.md): install, settings, and what to do about a lost key
- [Contribute](CONTRIBUTING.md) · [Report a vulnerability](SECURITY.md) · [GNU GPL](LICENSE)

It began as a copy of [rossetv/wolt-mcp](https://github.com/rossetv/wolt-mcp).
