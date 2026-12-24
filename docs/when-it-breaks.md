# When it breaks

## Sign-in expired

[Link again](linking.md#link-again); your baskets at Yandex are untouched.

## No cards are listed

Add something to a basket: Yandex Eats lists cards only then. With no usable card, add one there.

They are also hidden while an order waits for its payment. If Claude is still waiting on it, open the bank's link, if Claude gave one, and approve it, or let the 15 minutes pass, and don't open Yandex Eats' checkout meanwhile. If it is unclear, or your own, pay or cancel it in the app.

## Ordering is refused

| Claude or the site says | Do this |
|---|---|
| Ordering is off, or there are no ordering tools | [Turn it on](ordering.md#turn-it-on) |
| No spending limit is set, or the total is over it | Set or raise the limit |
| No card is chosen, or it cannot pay without Plus points | Choose or add a card |
| Ordering cannot be turned on yet, after a damaged record | Check the order history in the Yandex Eats app, and wait until the time it gives |

## An order is unclear

**Do not order again**: that store is on hold until this is settled. Check the app, your bank statement and Yandex's messages, then tell Claude. With no order number, it records "not ordered" only after you have checked. Call an order that might be it "a different order" only if you know it is.

## Yandex Eats asks for a pause

- "Asking for fewer calls": retry in some minutes; the server holds back for up to 15.
- "A robot check", which the server does not pass: try later, or use the app.
- "Refusing this server": try later; if it goes on, link again.

## The key is lost or changed

Hosted:

| | Do this |
|---|---|
| You still have the old key | Put it back. If anyone ordered meanwhile, check the order history before ordering again. |
| It is gone for good | Everyone links Yandex again. Nobody can turn ordering on until a day after the old records' last save, as one may hold an order that went through. Then delete them: the log names them at start. |

On your own computer, put the key file back. If it is gone, move away the account file the error names and run `link`. That forgets any unclear order: check the app first.

## Set-aside record

`<id>.json.unreadable` is a damaged record, set aside. The server deletes it when it starts, 120 days or more after its last save. Until then it holds the sealed cookies, and unlinking does not remove it.
