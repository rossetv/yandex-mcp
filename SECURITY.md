# Security

**Report a vulnerability [privately on GitHub](https://github.com/rossetv/yandex-mcp/security/advisories/new)**, never in a public issue or pull request. Say what is wrong, how to reproduce it, and which commit or image you ran. Never send your cookies.

You should hear back within five working days. Please give us time to ship a fix before you publish.

Only the latest image, `ghcr.io/rossetv/yandex-mcp:latest`, gets fixes.

## What is guarded

The server holds two cookies that sign in to a person's whole Yandex account.

<p align="center"><img src="docs/cookies.svg" alt="The pasted cookies go from the page to the server's memory, into an encrypted record, and to Yandex Eats. They never go to Claude, the log, an answer or any other site, and no page shows them again." width="830"></p>

- The record is encrypted with AES-256-GCM, and the server refuses a key file inside its data folder.
- The one Yandex Eats host is taken from a fixed list, and redirects are never followed.
- Only calls on a [list in the code](internal/yandex/allowlist.go) can be sent. The one that places an order is on it only where ordering is on.
- When hosted, the server checks Cloudflare Access' signed proof itself on every request, separately for the site and for `/mcp`.
- Tool-call log lines carry only the method, tool, status, time and a failure's kind; other lines name a person by a short id. No log holds an email or anything a person or Yandex wrote.

## What is not promised

- Whoever runs the server has the key, so they can open the accounts on it. Link only on a server whose operator you trust.
- On a hosted site, the cookies you paste pass through Cloudflare on their way to the server.
- [Unlinking](docs/linking.md#unlink) does not sign you out at Yandex, and on your own computer you [remove the files](docs/own-computer.md#remove-it) yourself.
- Text from stores is marked for Claude as data, not instructions. That lowers the risk of a hostile store name and does not remove it.

| In scope | Out of scope |
|---|---|
| Getting past the sign-in, or from the site to `/mcp` | Running it without Cloudflare Access in front |
| Reading another person's account | The operator reading accounts on their own server |
| Ordering without a yes, over the limit, or twice (Claude can change the limit, so it is only as firm as Claude's keeping to your words) | Yandex changing its calls or suspending an account |
| Reading the stored records or the key | A key file that other users can read |
| Making the server send a call that is not on its list, or a cookie to another host | Flaws in Yandex, Cloudflare or Claude themselves |
| Cookies or emails in logs, or cookies in pages or answers | |
