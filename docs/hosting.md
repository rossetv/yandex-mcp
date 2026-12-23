# Host it

For claude.ai, your phone, or several people. You need a machine with Docker, and a domain on Cloudflare.

<p align="center"><img src="hosting.svg" alt="Your browser and Claude both pass Cloudflare Access to reach yandex-mcp on your host: the browser at / to paste two Yandex cookies, which are kept encrypted, and Claude at /mcp to shop." width="830"></p>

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

**4. Each person links Yandex.** Open your site and follow its three steps, then add `https://yandex.example.com/mcp`, with your own host, in Claude under Settings → Connectors → Add custom connector.

The steps ask for two cookies, `Session_id` and `sessionid2`, from a browser signed in to Yandex Eats. **They sign in to the whole Yandex account**: mail, files, taxi and payments too. The server keeps them encrypted and sends them to the Yandex Eats site and nowhere else. Unlinking on the site deletes this server's copy. Signing out of Yandex in that browser, or changing the password, may end the cookies, but this has not been checked. When a sign-in does end, the site says "Sign-in expired" and asks for new ones. [More on what is guarded](../SECURITY.md).

## What Yandex Eats sees

Requests for you carry the headers Yandex Eats' web app sends, and the name and version of the browser you linked from. Linking again records the browser you are in then. `link` on your own computer records none, so Yandex Eats sees a desktop Chrome on a Mac.

The server makes one device id for each Yandex login and keeps it when you link again, so Yandex Eats sees one device and not a new one each time.

The site's one script, which it serves itself, also reads your screen size, colour depth and time zone. They are kept encrypted with your account and not sent to Yandex.

The server still connects differently from a browser, so a careful check can tell them apart.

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
| `HOST` | `eda.yandex.kz` | The Yandex Eats site: `eda.yandex.kz`, `.ru`, `.by`, `.kg`, `.uz`, or `eats.yandex.com`. Only Kazakhstan's has been tried |
| `LANGUAGE` | `en` | Language to ask Yandex Eats for: `en`, `ru` or `kk` |
| `APP_VERSION` | built in | Web app version the server tells Yandex Eats it is, such as `26.54.3`. The built-in one ages until you update the server |
| `MAX_ACCOUNTS` | `5` | Most people it keeps |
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
