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

With several cards, choose one on your site or with `bin/yandex-mcp set card`. Yandex Eats lists cards only while you have a basket, and they are not listed while an order waits for its payment.

## When your bank asks

If your banking app shows a prompt, approve it there; Claude waits. If no prompt comes, ask Claude for the link to the bank's page, if Yandex Eats gave one.

- While the order waits, Claude can order nothing else for you, at any store.
- Don't open Yandex Eats' own checkout meanwhile: that could cancel the order.
- If the payment fails, or is still unpaid after 15 minutes, the server cancels the order in Yandex Eats. It does not cancel one whose sending a restart cut off, since it cannot tell it from an order you made by hand: that order becomes unclear. When Claude next checks (you can ask it to), it says what happened. A failed payment can mean that your bank or card refused it, or that you did not approve it in time. The basket is not put back; Claude can fill it again.
- If the payment cannot be read or the cancel cannot be confirmed, the order is unclear: look in the Yandex Eats app.
- On your own computer the server runs only while Claude has it open, so an overdue order waits until it next starts.

## Good to know

- **Goods the courier must check a document for**, such as an ID, cannot be ordered through Claude.
- **An unclear order** stops ordering at its store until it is recorded. Where Yandex Eats gave no order number, Claude records "not ordered" only after you have checked your bank statement or Yandex's message. If Yandex Eats shows an order that might be it, say "that is a different order" only if you know it is.
- **Plus points** are never spent.
- **Delivery** is the standard speed unless you ask for the faster one.
- **Sold by weight:** your bank may hold more than the total in case the item weighs more, and the final price follows the real weight. The limit applies to the larger amount.
- **What Yandex Eats asks you to accept** for an order, saying yes accepts too. Claude tells you first. Where it says a text is cut, read the whole of it at the checkout in Yandex Eats before you say yes.
- **Cancelling and refunds** happen in Yandex Eats.
- **Linking Yandex again** on your site turns ordering off. Turn it back on there. On your own computer ordering follows `YANDEX_MCP_ORDERING` alone, also after `link`.
