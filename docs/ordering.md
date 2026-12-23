# Let Claude order

Claude can place the order and pay with the card saved in Yandex Eats. **This spends real money**, so it is off until you turn it on.

<p align="center"><img src="ordering.svg" alt="Three switches must be on. Claude prepares the bill, you say yes to the store and total, and Claude orders once. An order is placed, not ordered, or unclear; an unclear one puts the store on hold until you check." width="830"></p>

## Turn it on

| | Hosted | On your own computer |
|---|---|---|
| The server allows it | `YANDEX_MCP_ORDERING=on` in `deploy/.env`, then `docker compose … up -d` again | Add it again with the command below |
| You turn it on | **Turn ordering on**, on your site | Same command |
| You set a limit | **Limit for one order**, on your site | `bin/yandex-mcp set limit 40 EUR` |

```sh
claude mcp remove yandex --scope user
claude mcp add yandex --scope user --env YANDEX_MCP_ORDERING=on -- "$PWD/bin/yandex-mcp" stdio
```

Claude pays with Yandex Eats' default card. To use another, choose it on your site or with `bin/yandex-mcp set card`; Yandex Eats lists cards only while you have a basket.

## Good to know

- **Sold by weight:** the total includes a little extra that Yandex Eats holds in case the item weighs more. You pay for what is delivered.
- **Alcohol and other restricted items:** saying yes also accepts what Yandex Eats asks, such as showing ID at the door. Claude tells you first.
- **Cancelling and refunds** happen in the Yandex Eats app.
- **Your browser and device id:** an order carries the [browser recorded for you](hosting.md#what-yandex-eats-sees), or a standard one, and a device id. Linking again on the site records the browser you are in, and forgets a device id you pasted. Unlinking forgets it too.
- **Linking Yandex again** on your site turns ordering off. Turn it back on there.
