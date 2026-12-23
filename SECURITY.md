# Security

**Report a vulnerability [privately on GitHub](https://github.com/rossetv/yandex-mcp/security/advisories/new)**, never in a public issue or pull request. Say what is wrong, how to reproduce it, and which commit or image you ran. Never send your cookies.

You should hear back within five working days. Please give us time to ship a fix before you publish.

Only the latest image, `ghcr.io/rossetv/yandex-mcp:latest`, gets fixes.

## What is guarded

The server holds two cookies that sign in to a person's whole Yandex account.

- They are kept encrypted (AES-256-GCM), and the server refuses a key file inside its data folder. The site never shows them back, and Claude never gets them.
- They go to one Yandex Eats host, taken from a fixed list. Picture hosts never get them, and redirects are never followed.
- Only calls on a [list in the code](internal/yandex/allowlist.go) can be sent. The one that places an order is on it only where ordering is on.
- When hosted, the server checks Cloudflare Access' signed proof itself on every request, separately for the site and for `/mcp`.
- Logs carry a short id for a person: no email, no cookie, and nothing a person or Yandex wrote.

## What is not promised

- Whoever runs the server has the key, so they can open the accounts on it. Link only on a server whose operator you trust.
- On a hosted site, the cookies you paste pass through Cloudflare on their way to the server.
- Unlinking deletes the server's copy (but [not one set aside](docs/hosting.md#if-the-key-is-lost-or-changed) as unreadable) and does not sign you out at Yandex. If a cookie may have leaked, change your Yandex password and sign out on all devices in Yandex's settings; whether this ends the cookie has not been checked.
- On your own computer there is no unlink. To remove the stored cookies, delete the `yandex-mcp` folder in your config folder (`~/Library/Application Support` on macOS, `~/.config` on Linux), or the folder `YANDEX_MCP_DATA_DIR` names. That also forgets any order whose outcome is unclear, so check Yandex Eats first.
- Text from stores is marked for Claude as data, not instructions. That lowers the risk of a hostile store name and does not remove it.

| In scope | Out of scope |
|---|---|
| Getting past the sign-in, or from the site to `/mcp` | Running it without Cloudflare Access in front |
| Reading another person's account | The operator reading accounts on their own server |
| Ordering without a yes, over the limit, or twice (Claude can change the limit, so it is only as firm as Claude's keeping to your words) | Yandex changing its calls or suspending an account |
| Reading the stored records or the key | A key file that other users can read |
| Making the server send a call that is not on its list, or a cookie to another host | Flaws in Yandex, Cloudflare or Claude themselves |
| Cookies or emails in logs, or cookies in pages or answers | |
