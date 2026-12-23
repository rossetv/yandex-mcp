# Let Claude order

Claude can place the order and pay with a card saved in Yandex Eats. **This spends real money**, so it starts off.

<p align="center"><img src="ordering.svg" alt="Three switches must be on. Claude prepares the bill, you say yes to the store and total, and Claude orders once. If your bank asks, Claude waits while you approve in your banking app. An order is placed and paid, not ordered, or unclear; an unclear one puts the store on hold until you check." width="830"></p>

## Turn it on

| | Hosted | Your own computer |
|---|---|---|
| The server allows it | `YANDEX_MCP_ORDERING=on` in `deploy/.env`, then `docker compose -f deploy/docker-compose.example.yml up -d` | The commands below |
| You turn it on | **Turn ordering on**, on your site | The same commands |
| You set a limit | **Limit for one order**, on your site | `bin/yandex-mcp set limit 10000 KZT` |

```sh
claude mcp remove yandex --scope user
claude mcp add yandex --scope user --env YANDEX_MCP_ORDERING=on -- "$PWD/bin/yandex-mcp" stdio
```

In Claude Desktop, instead add `"env": { "YANDEX_MCP_ORDERING": "on" }` to [its entry](own-computer.md#claude-desktop). With several cards, choose one on your site or with [`set card`](own-computer.md#choose-an-address-and-a-card). On a site, [linking again](linking.md#link-again) turns ordering off; on your own computer it follows `YANDEX_MCP_ORDERING` alone.

## When your bank asks

Approve the prompt in your banking app; Claude waits. If none comes, ask Claude for the bank page's link, if Yandex Eats gave one.

- While the order waits, Claude can order nothing else for you, at any store.
- Don't open Yandex Eats' own checkout meanwhile: that could cancel the order.
- If the payment fails, or is still unpaid after 15 minutes, the server cancels the order. A failure can mean your bank refused it, or you did not approve in time. Claude can fill the basket again.
- An order becomes [unclear](when-it-breaks.md#an-order-is-unclear) if a restart cut off its sending (the server cannot tell it from one you made by hand, so does not cancel it), or if the payment cannot be read or the cancel confirmed.
- Ask Claude to check, and it says what happened.
- On your own computer the server runs only while Claude has it open, so an overdue order waits until then.

## Good to know

- **Goods the courier must check a document for**, such as an ID, cannot be ordered.
- **Plus points** are never spent.
- **Delivery** is the standard speed unless you ask for the faster one.
- **Sold by weight:** your bank may hold more than the total in case the item weighs more, and the final price follows the real weight. The limit applies to the larger amount.
- **What Yandex Eats asks you to accept**, your yes accepts. Claude tells you first. Where it says a text is cut, read the whole of it at the checkout in Yandex Eats before you say yes.
- **Cancelling and refunds** happen in Yandex Eats.
