# Security

**Report a vulnerability [privately on GitHub](https://github.com/rossetv/yandex-mcp/security/advisories/new)**, never in a public issue or pull request. Say what is wrong, how to reproduce it, and which commit or image you ran.

You should hear back within five working days. Please give us time to ship a fix before you publish.

Only the latest image, `ghcr.io/rossetv/yandex-mcp:latest`, gets fixes.

| In scope | Out of scope |
|---|---|
| Getting past the sign-in, or from the site to `/mcp` | Running it without Cloudflare Access in front |
| Reading another person's account | The operator reading accounts on their own server |
| Ordering without a yes, over the limit, or twice | Yandex Eats changing its API or suspending an account |
| Reading the stored records or the key | A key file that other users can read |
| Making the server send Yandex Eats a request that is not on its list | Flaws in Yandex Eats, Cloudflare or Claude themselves |
| Secrets, sign-in links or emails in logs or pages | |
