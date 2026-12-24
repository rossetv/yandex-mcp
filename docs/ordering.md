# Let Claude order

Claude can place the order and pay with a card saved in Yandex Eats. **This spends real money**, so it starts off.

<p align="center"><img src="ordering.svg" alt="Three switches must be on. Claude prepares the bill, you say yes to the store and total, and Claude orders once. If your bank asks, you open the link Claude gives, then approve in your banking app, while Claude waits. An order is placed and paid, not ordered, or unclear; an unclear one puts the store on hold until you check." width="830"></p>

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

In Claude Desktop, instead add `"env": { "YANDEX_MCP_ORDERING": "on" }` to [its entry](own-computer.md#claude-desktop). Claude can change the limit too; only its instructions keep it to amounts you say. With several cards, choose one on your site or with [`set card`](own-computer.md#choose-an-address-and-a-card). On a site, [linking again](linking.md#link-again) turns ordering off; on your own computer it follows `YANDEX_MCP_ORDERING` alone.

## When your bank asks

Claude gives you a link to the bank's page, if there is one, and waits.

1. Open the link, and leave it open.
2. The page sends you to your banking app, which only then asks you to approve.

That is how it went with one bank. Another may ask on the page itself. With no link, approve in your banking app if it asks.

- While the order waits, Claude can order nothing else for you, at any store.
- Don't open Yandex Eats' own checkout meanwhile: that could cancel the order.
- If the payment fails, or is still unpaid after 15 minutes, the server cancels the order. Your bank may have refused it, or you were too slow. Claude can refill the basket.
- An order becomes [unclear](when-it-breaks.md#an-order-is-unclear) if no clear answer came back when it was sent, if the sign-in ended or changed while it waited, if a restart cut off its sending, or if the payment cannot be read or the cancel confirmed. Do not count on the server to cancel an unclear order: check the Yandex Eats app.
- On your own computer the server runs only while Claude has it open, so an overdue order waits until then.

## Good to know

- **Goods needing a document check**, such as ID, cannot be ordered.
- **Plus points** are never spent.
- **Delivery** is the standard speed unless you ask for the faster one.
- **Sold by weight:** your bank may hold more than the total, and the price follows the real weight. The limit applies to the amount held.
- **What Yandex Eats asks you to accept**, your yes accepts. Claude tells you first. Where it says a text is cut, read it all at Yandex Eats' checkout first.
- **Cancelling and refunds** happen in Yandex Eats. Claude can tell you that an order was cancelled, not whether you were charged: check your bank.
