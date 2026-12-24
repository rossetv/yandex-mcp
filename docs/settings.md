# Settings

Hosted, set these in `deploy/.env`; on [your own computer](own-computer.md), in the environment, where the site, Access, listening, account count and purge settings do not apply. A wrong one stops the server, and the log names it.

| `YANDEX_MCP_…` | Default | |
|---|---|---|
| `SITE_URL` | required | Your public address, such as `https://yandex.example.com` |
| `ACCESS_TEAM` | required | `your-team.cloudflareaccess.com` |
| `ACCESS_AUD_SITE` | required | Audience tag of the `/` Access application |
| `ACCESS_AUD_MCP` | required | Audience tag of the `/mcp` Access application |
| `ORDERING` | `off` | `on` lets people [turn on ordering](ordering.md) |
| `QUOTE_SECONDS` | `300` | How long a prepared order stays good, 30 to 900 |
| `HOST` | `eda.yandex.kz` | The Yandex Eats site: `eda.yandex.kz`, `eda.yandex.ru`, `eda.yandex.by`, `eda.yandex.kg`, `eda.yandex.uz` or `eats.yandex.com`. Only Kazakhstan's has been tried |
| `LANGUAGE` | `en` | Language to ask Yandex Eats for: `en`, `ru` or `kk` |
| `APP_VERSION` | built in | Web app version the server tells Yandex Eats it is, such as `26.54.3`. The built-in one ages until you update the server |
| `MAX_ACCOUNTS` | `5` | Most people it keeps |
| `PURGE_DAYS` | `90` | Days unused before an account is deleted |
| `DATA_DIR` | `/data`; on your own computer, `yandex-mcp` in your config folder | Where the encrypted records are |
| `KEY_FILE` | `/run/secrets/yandex_mcp_key`; on your own computer, `yandex-mcp-key/key` in your config folder | The key, outside the data folder |
| `LISTEN` | `:8080` | Site and `/mcp` |
| `HEALTH_LISTEN` | `127.0.0.1:8081` | Health check |
