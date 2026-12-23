# Host it

For claude.ai, your phone, or several people. You need a machine with Docker, and a domain on Cloudflare.

<p align="center"><img src="hosting.svg" alt="Your browser and Claude both pass Cloudflare Access to reach yandex-mcp on your host: the browser at / to link Yandex, Claude at /mcp to shop." width="830"></p>

## Install

**1. Lock both doors.** In Cloudflare Zero Trust, make two [Access applications](https://developers.cloudflare.com/cloudflare-one/policies/access/) on your host, one for the path `/` and one for `/mcp`, that allow the same people. On the `/mcp` one, turn on **Managed OAuth** under Advanced settings, so Claude can sign in.

**2. Make the key and the settings.**

```sh
git clone https://github.com/rossetv/yandex-mcp.git && cd yandex-mcp
openssl rand -hex 32 > deploy/yandex_mcp_key
chmod 0400 deploy/yandex_mcp_key && sudo chown 65532 deploy/yandex_mcp_key
cp deploy/.env.example deploy/.env
```

Fill in the first four settings in `deploy/.env`. Keep a copy of the key, but never beside a backup of the data.

**3. Start it,** and point your tunnel or proxy at `127.0.0.1:8080`.

```sh
docker compose -f deploy/docker-compose.example.yml up -d
```

**4. Each person links Yandex.** Open your site and follow its three steps, then add `https://your-host/mcp` in Claude under Settings → Connectors → Add custom connector.

Link the Yandex account you already order with. Yandex Eats treats a second account as a duplicate and can ban you for it. Prefer the sign-in link: it gives this server a sign-in of its own. Pasting a browser's `__wrtoken` cookie instead uses up that browser's sign-in, so close Yandex Eats there and do not open it again in that browser, or Yandex Eats may end the link.

## What Yandex Eats sees

Linking records the browser you link from: user agent, language, screen size, colour depth and time zone. Requests to Yandex Eats for you then carry that user agent and the headers Yandex Eats' web app sends, and an order names the browser in its body. The language stays `YANDEX_MCP_LANGUAGE` wherever your browser's differs. The time zone is kept by name, so it follows clock changes; if your browser gives no name, or one the server does not know, the offset it had when recorded stays until you record it again.

The site has one script, which it serves itself, only because screen size, colour depth and time zone can't be read without one. It runs no inline script and none from another host. If your browser blocks it, those three are a standard browser's.

The **Browser** section of your page shows what is recorded. **Use the browser I'm in now** replaces it, say after a browser update or a move from computer to phone. Linking again on the site records the browser you are in too. If you linked before the server recorded browsers, Yandex Eats sees a standard one until you press that button; you don't have to link again. The standard one is a desktop Chrome on a Mac, the version built into this release of the server, in the server's time zone (UTC in most containers); there is no setting for it.

The server still connects differently from a browser, so a careful check can tell them apart.

### Device id (optional)

Every order carries a device id, by which Yandex Eats' payment check knows a browser. The server makes one for each Yandex login. Where ordering is on, you can instead give it the one from your own browser: in the developer tools, open the cookies of `wolt.com` and copy the value of `ravelinDeviceId`, which looks like `rjs-00000000-0000-4000-8000-000000000001`. Paste it in the Browser section, under "Optional: paste the `ravelinDeviceId` cookie from a browser where you order on Yandex Eats."

> Paste it only from a browser where you use this same Yandex account. Orders from this server and from that browser then look like one device to Yandex Eats' payment check, so its distrust of one reaches the other.

**Forget device id** goes back to the server's own. Linking Yandex again also forgets yours, as the account may be another one, and makes a new web client id, which Yandex Eats' web app uses to tell one browser from another. Unlinking forgets yours too, while the recorded browser and the client id stay until the account is deleted.

The recorded browser and these ids are kept in your saved account, encrypted like the rest of it. They are never logged, shown to Claude or used for another person.

## Settings

All in `deploy/.env`. If one is wrong, the server stops and the log names it.

| `YANDEX_MCP_…` | Default | |
|---|---|---|
| `SITE_URL` | required | Your public address, such as `https://yandex.example.com` |
| `ACCESS_TEAM` | required | `your-team.cloudflareaccess.com` |
| `ACCESS_AUD_SITE` | required | Audience tag of the `/` application |
| `ACCESS_AUD_MCP` | required | Audience tag of the `/mcp` application |
| `ORDERING` | `off` | `on` lets people [turn on ordering](ordering.md) |
| `QUOTE_SECONDS` | `300` | How long a prepared order stays good, 30 to 900 |
| `LANGUAGE` | `en` | Language to search Yandex Eats in |
| `CLIENT_VERSION` | `1.16.169` | Web app version the server tells Yandex Eats it is. The default ages until you update the server; name a newer one here: up to 40 letters, digits, dots and hyphens |
| `MAX_ACCOUNTS` | `5` | Most people it keeps |
| `IDLE_DAYS` | `30` | Days unused before a Yandex sign-in is left to expire |
| `PURGE_DAYS` | `90` | Days unused before an account is deleted |
| `DATA_DIR` | `/data` | Where the encrypted records are |
| `KEY_FILE` | `/run/secrets/yandex_mcp_key` | The key, outside the data folder |
| `LISTEN` | `:8080` | Site and `/mcp` |
| `HEALTH_LISTEN` | `127.0.0.1:8081` | Health check |

## If the key is lost or changed

| | Do this |
|---|---|
| You still have the old key | Put it back. If anyone ordered in the meantime, check the Yandex Eats order history before ordering again. |
| It is gone for good | Everyone links Yandex again. Nobody can turn ordering on until a day after the old records were last saved, because one may hold an order that went through. After that day, delete the old records, which the log names when the server starts. |

A file named `<id>.json.unreadable` is a damaged record that was set aside. The server deletes it when it starts, 120 days or more after it was last saved.
