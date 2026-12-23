# When it breaks

## Sign-in expired

[Link again](linking.md#link-again); your baskets at Yandex are untouched.

## No cards are listed

Add something to a basket: Yandex Eats lists cards only then. They are also hidden while an order waits for its payment, so pay or cancel it in the app. With no usable card, add one there.

## Ordering is refused

| Claude or the site says | Do this |
|---|---|
| Ordering is off, or there are no ordering tools | [Turn it on](ordering.md#turn-it-on) |
| No spending limit is set, or the total is over it | Set or raise the limit |
| No card is chosen, or it cannot pay without Plus points | Choose or add a card |
| Ordering cannot be turned on yet, after a damaged record | Check the order history in the Yandex Eats app, and wait until the time it gives |

## An order is unclear

**Do not order again**: that store is on hold until this is settled. Check the Yandex Eats app, your bank statement and Yandex's messages, and tell Claude what you found. With no order number, it records "not ordered" only after you have checked. Call an order that might be it "a different order" only if you know it is.

## Yandex Eats asks for a pause

- "Asking for fewer calls": try again in some minutes; the server holds back for up to 15.
- "A robot check", which the server does not pass: try again later, or use the app.
- "Refusing this server": try later; if it goes on, link again.

## The key is lost or changed

Hosted:

| | Do this |
|---|---|
| You still have the old key | Put it back. If anyone ordered in the meantime, check the Yandex Eats order history before ordering again. |
| It is gone for good | Everyone links Yandex again. Nobody can turn ordering on until a day after the old records were last saved, because one may hold an order that went through. After that day, delete the old records, which the log names when the server starts. |

On your own computer, put the key file back. If it is gone, move the account file the error names away, then run `link`. That forgets any unclear order, so check the Yandex Eats app first.

## Set-aside record

A file named `<id>.json.unreadable` is a damaged record that was set aside. The server deletes it when it starts, 120 days or more after it was last saved. Until then it still holds the sealed cookies, and unlinking does not remove it.
