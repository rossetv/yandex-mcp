# Let Claude order

Claude can place the order and pay with the card saved in Wolt. **This spends real money**, so it is off until you turn it on.

<p align="center"><img src="ordering.svg" alt="Three switches must be on. Claude prepares the bill, you say yes to the store and total, and Claude orders once. An order is placed, not ordered, or unclear; an unclear one puts the store on hold until you check." width="830"></p>

## Turn it on

| | Hosted | On your own computer |
|---|---|---|
| The server allows it | `WOLT_MCP_ORDERING=on` in `deploy/.env`, then `docker compose … up -d` again | Add it again with the command below |
| You turn it on | **Turn ordering on**, on your site | Same command |
| You set a limit | **Limit for one order**, on your site | `bin/wolt-mcp set limit 40 EUR` |

```sh
claude mcp remove wolt --scope user
claude mcp add wolt --scope user --env WOLT_MCP_ORDERING=on -- "$PWD/bin/wolt-mcp" stdio
```

Claude pays with Wolt's default card. To use another, choose it on your site or with `bin/wolt-mcp set card`; Wolt lists cards only while you have a basket.

## Good to know

- **Sold by weight:** the total includes a little extra that Wolt holds in case the item weighs more. You pay for what is delivered.
- **Alcohol and other restricted items:** saying yes also accepts what Wolt asks, such as showing ID at the door. Claude tells you first.
- **Cancelling and refunds** happen in the Wolt app.
- **Your browser and device id:** an order carries the [browser recorded for you](hosting.md#what-wolt-sees), or a standard one, and a device id. Linking again on the site records the browser you are in, and forgets a device id you pasted. Unlinking forgets it too.
- **Linking Wolt again** on your site turns ordering off. Turn it back on there.
