# What you can ask

<p align="center"><img src="shopping.svg" alt="You ask who has oat milk. Claude answers with prices from several stores, one of them closed until a time it tells, then fills the basket." width="830"></p>

- **Find stores** that deliver to your address. A closed one is shown as closed, with the time it opens.
- **Shop a list** at one store, or ask a restaurant for its menu.
- **Choose a dish's options.** Claude asks about all of them in one message, with the price of each paid one. A required choice with only one option it takes by itself, and says so.
- **Fill baskets.** Claude gives you a link to the checkout in Yandex Eats, where you review and pay, unless you [let it order](ordering.md).
- **Compare stores.** To compare whole costs, Claude fills a basket at each, and asks first.
- **Follow orders**: your history, and the live status of those on the way.

## What could surprise you

- Stores are found by Yandex Eats' own search: a store's name, or something it sells such as "milk", finds more than "supermarket", which can miss big ones.
- Store and dish names are usually Russian or Kazakh, so Claude searches in those words.
- A search across stores returns what Yandex chooses: not proof that nobody else has it, or has it cheaper.
- Its prices leave out delivery, the service fee and the store's minimum. A basket shows the charges.
- Goods sold by weight are counted in steps, such as 100 g.
- Claude warns of a price that changed since a basket line was first seen. A restart, linking again or changing the line's choices forgets that first price, so a change across any of these goes unsaid.
- Claude asks before it empties a basket.
- The order history can be thin or late: an order missing from it is not proof that nothing was ordered.

## The tools

| To | Tools |
|---|---|
| find | `find_stores`, `search_items`, `search_all_stores`, `item_options`, `get_item_images` |
| fill a basket | `update_basket`, `view_baskets`, `clear_baskets` |
| follow orders | `order_history`, `track_order` |
| order, if [turned on](ordering.md) | `prepare_order`, `place_order`, `check_payment`, `resolve_order`, `set_order_limit` |
