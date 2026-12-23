# Let Claude order

Claude can place the order and pay with a card saved in Yandex Eats. **This spends real money**, so it is off until you turn it on.

<p align="center"><img src="ordering.svg" alt="Three switches must be on. Claude prepares the bill, you say yes to the store and total, and Claude orders once. If your bank asks, Claude waits while you approve in your banking app. An order is placed and paid, not ordered, or unclear; an unclear one puts the store on hold until you check." width="830"></p>

## Turn it on

| | Hosted | On your own computer |
|---|---|---|
| The server allows it | `YANDEX_MCP_ORDERING=on` in `deploy/.env`, then `docker compose … up -d` again | Add it again with the command below |
| You turn it on | **Turn ordering on**, on your site | Same command |
| You set a limit | **Limit for one order**, on your site | `bin/yandex-mcp set limit 10000 KZT` |

```sh
claude mcp remove yandex --scope user
claude mcp add yandex --scope user --env YANDEX_MCP_ORDERING=on -- "$PWD/bin/yandex-mcp" stdio
```

With several cards, choose one on your site or with `bin/yandex-mcp set card`. Yandex Eats lists cards only while you have a basket.

## When your bank asks

Claude tells you, and waits while you approve the payment in your banking app. If no prompt comes, ask Claude for the link to the bank's page.

- Until it is settled, Claude can order nothing else for you, at any store.
- Don't open Yandex Eats' own checkout meanwhile: it cancels the waiting order.
- After 15 minutes unpaid, the server gives the order up in Yandex Eats and Claude tells you. The basket is not put back; Claude can fill it again.

## Good to know

- **Plus points** are never spent.
- **Delivery** is the standard speed unless you ask for the faster one.
- **Sold by weight:** your bank may hold more than the total in case the item weighs more, and the final price follows the real weight. The limit applies to the larger amount.
- **What Yandex Eats asks you to accept** for an order, saying yes accepts too. Claude tells you first.
- **Cancelling and refunds** happen in Yandex Eats.
- **Linking Yandex again** on your site turns ordering off. Turn it back on there.
