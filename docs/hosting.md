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

Fill in the first four [settings](settings.md) in `deploy/.env`. Keep a copy of the key, but never beside a backup of the data.

**3. Start it,** and point your tunnel or proxy at `127.0.0.1:8080`.

```sh
docker compose -f deploy/docker-compose.example.yml up -d
```

**4. Each person [links Yandex](linking.md).** Open your site and follow its three steps, then add `https://yandex.example.com/mcp`, with your own host, in Claude under Settings → Connectors → Add custom connector.

## Update

```sh
git pull
docker compose -f deploy/docker-compose.example.yml pull
docker compose -f deploy/docker-compose.example.yml up -d
```

If it does not start, the log names the setting that is wrong. Other trouble: [When it breaks](when-it-breaks.md).
