# Link your Yandex account

The server signs in with two cookies you copy from your browser.

## Find the two cookies

<p align="center"><img src="linking.svg" alt="In the browser's developer tools, under Application, Cookies, https://eda.yandex.kz, the rows Session_id and sessionid2 are marked; their values are pasted into the linking page." width="830"></p>

On your own computer, `bin/yandex-mcp link` asks for them. Hosted, paste them on your site.

## What they give access to

**Your whole Yandex account**: mail, files, taxi and payments too, not only Yandex Eats. [How they are kept](../SECURITY.md). Link only on a server whose operator you trust.

## What ends them

Signing out of Yandex in that browser, or changing your password, may end them, but this has not been checked. When a sign-in does end, the site says "Sign-in expired", Claude says it has expired, and you link again.

## Link again

Run `link` again, or on your site open **Link again, or link another Yandex account**. This forgets your chosen address and card. On a site it also turns [ordering](ordering.md) off. An order still waiting for your bank becomes [unclear](when-it-breaks.md#an-order-is-unclear) if you link a different account.

## Unlink

On your site, **Unlink Yandex account** deletes this server's copy of the cookies (but not one [set aside](when-it-breaks.md#set-aside-record)). An order still waiting for your bank becomes unclear, and the server no longer cancels it: don't approve it unless you want it. Unlinking does not sign you out at Yandex. On your own computer there is no unlink: [remove the stored files](own-computer.md#remove-it).

If a cookie may have leaked, change your Yandex password and sign out on all devices in Yandex's settings; whether this ends the cookie has not been checked.

## What Yandex Eats sees

- Requests for you carry the headers Yandex Eats' web app sends, and the name and version of the browser you linked from. Linking again records the browser you are in then. A phone's or tablet's browser is never copied: the last computer's is sent, or else a desktop default.
- `link` on your own computer records no browser, so Yandex Eats sees a desktop Chrome on a Mac.
- There is one device id for each Yandex login, kept when you link again, so Yandex Eats does not see a new device each time.
- The server still connects differently from a browser, so a careful check can tell them apart.
