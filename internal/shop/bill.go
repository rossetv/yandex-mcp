package shop

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// Choice is one pick of a line, by id and by name. Adds is what it adds to the price of one of the
// item, nil when the menu does not say.
type Choice struct {
	Group     string        `json:"group"`
	Option    string        `json:"option"`
	Count     int           `json:"count"`
	GroupName string        `json:"group_name,omitempty"`
	Name      string        `json:"name,omitempty"`
	Adds      *yandex.Money `json:"adds,omitempty"`
}

// Check is one basket line held against today's menu.
type Check struct {
	Line    string   `json:"line"`
	Choices []Choice `json:"options,omitempty"`
	// Unavailable means the line cannot be had as it is.
	Unavailable bool     `json:"unavailable,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
}

// Saving is how much more goods, Spend, would bring the delivery price down to DeliveryCost.
type Saving struct {
	Spend        yandex.Money `json:"spend"`
	DeliveryCost yandex.Money `json:"delivery_cost"`
}

// Bill is a basket with Yandex's own bill for it, and what today's menu and the shop's page say of it.
type Bill struct {
	yandex.Cart
	Checks []Check `json:"checks,omitempty"` // one a line, in the lines' order
	// Unchecked says why the lines could not be held against the menu, "" when they were.
	Unchecked string `json:"unchecked,omitempty"`
	// ServiceFee and ServiceFeeNote are the shop page's words on what the service fee depends on.
	ServiceFee     string  `json:"service_fee_words,omitempty"`
	ServiceFeeNote string  `json:"service_fee_note,omitempty"`
	CheaperWith    *Saving `json:"cheaper_delivery,omitempty"`
}

// Quote adds to a basket, as read, what the menu says of its lines and, for a shop, what would lower
// its fees. A failure to read either is not an error; a refused sign-in or a stopped context is.
func Quote(ctx context.Context, c *yandex.Client, token string, at yandex.Point, cart yandex.Cart) (Bill, error) {
	bill := Bill{Cart: cart}
	if len(cart.Lines) == 0 {
		return bill, nil
	}
	ids := make([]string, len(cart.Lines))
	for i, l := range cart.Lines {
		ids[i] = l.ItemID
	}
	m, err := readMenu(ctx, c, token, at, cart.Slug, ids)
	if err != nil {
		if refused(err) || ctx.Err() != nil {
			return bill, err
		}
		bill.Unchecked = "the menu could not be read, so the lines were not checked against it"
	}
	// With no menu a line can still be told of a changed price.
	for _, l := range cart.Lines {
		bill.Checks = append(bill.Checks, m.check(l, firstSeen(c, token, cart, l)))
	}
	if cart.PricesUpdated {
		// Said on a line, as that is what is read out before an order.
		bill.Checks[0].Warnings = append(bill.Checks[0].Warnings, "Yandex reports updated prices in this basket")
	}
	if err != nil && yandex.HeldBack(err) {
		return bill, nil
	}
	if cart.Kind != yandex.KindShop {
		return bill, nil
	}
	page, err := c.ShopPage(ctx, token, cart.Slug, at)
	if err != nil {
		if refused(err) || ctx.Err() != nil {
			return bill, err
		}
		return bill, nil
	}
	if slices.ContainsFunc(cart.Charges, func(x yandex.Charge) bool { return x.Kind == yandex.ChargeService }) {
		bill.ServiceFee, bill.ServiceFeeNote = page.ServiceFee, page.ServiceFeeNote
	}
	bill.CheaperWith = cheaper(cart, page.Thresholds)
	return bill, nil
}

// BelowMinimum says how far the goods are under the store's minimum order, or "" where they are not or the
// minimum is not known. The charges do not count towards it.
func (b Bill) BelowMinimum() string {
	goods := yandex.Money{Currency: b.MinOrder.Currency}
	for _, l := range b.Lines {
		goods.Amount += l.Total.Amount
	}
	short := yandex.Money{Amount: b.MinOrder.Amount - goods.Amount, Currency: goods.Currency}
	// A combo's cost is not among the lines, so what the goods come to is not known.
	if len(b.Lines) == 0 || b.Combos || short.Amount <= 0 {
		return ""
	}
	// What Yandex counts towards the minimum may be more than the goods.
	needed := "may be needed"
	if b.UnderMinimum {
		needed = "is needed"
	}
	return fmt.Sprintf("the goods come to %s, this store's minimum is %s, so %s more %s",
		moneyText(goods), moneyText(b.MinOrder), moneyText(short), needed)
}

// cheaper is the nearest threshold above the goods at which delivery costs less than on this bill.
func cheaper(cart yandex.Cart, thresholds []yandex.Threshold) *Saving {
	if cart.Combos {
		return nil
	}
	var out *Saving
	var from int64
	for _, t := range thresholds {
		if t.From.Currency != cart.Currency || t.From.Amount <= cart.Subtotal.Amount || t.DeliveryCost.Amount >= cart.Delivery.Amount {
			continue
		}
		if out == nil || t.From.Amount < from {
			from = t.From.Amount
			out = &Saving{Spend: yandex.Money{Amount: from - cart.Subtotal.Amount, Currency: cart.Currency}, DeliveryCost: t.DeliveryCost}
		}
	}
	return out
}

// menu is what a store offers today of the items asked for.
type menu struct {
	kind  yandex.Kind
	items map[string]yandex.Item
}

func readMenu(ctx context.Context, c *yandex.Client, token string, at yandex.Point, slug string, ids []string) (menu, error) {
	kind, err := c.StoreKind(ctx, token, slug, at)
	if err != nil {
		return menu{}, err
	}
	items, err := c.ItemsByID(ctx, token, slug, ids, at)
	if err != nil {
		return menu{}, err
	}
	m := menu{kind: kind, items: map[string]yandex.Item{}}
	for _, it := range items {
		m.items[it.ID] = it
	}
	return m, nil
}

// lookup finds an item. gone is only ever true of a dish: Yandex gives no shop product by its id, so
// one that is missing may well be on sale.
func (m menu) lookup(id string) (item *yandex.Item, gone bool) {
	if it, ok := m.items[id]; ok {
		return &it, false
	}
	return nil, m.kind == yandex.KindRestaurant
}

// check holds a line against the menu and against first, its price when first seen.
func (m menu) check(l yandex.CartLine, first yandex.Money) Check {
	it, gone := m.lookup(l.ItemID)
	out := Check{Line: l.ID, Choices: choices(it, l.Picks, l.PickNames)}
	warn := func(format string, args ...any) {
		out.Unavailable = true
		out.Warnings = append(out.Warnings, fmt.Sprintf(format, args...))
	}
	if said := repriced(l, first); said != "" {
		out.Warnings = append(out.Warnings, said)
	}
	switch {
	case gone:
		warn("this dish is no longer on the menu")
	case it != nil && soldOut(*it):
		warn("it is sold out")
	case !l.Available:
		warn("it is sold out, or short of the quantity asked")
	}
	if it == nil || out.Unavailable {
		return out
	}
	price := it.Price.Amount
	for _, ch := range out.Choices {
		if ch.Adds == nil {
			warn("the choice %q is sold out or no longer offered", ch.Name)
			continue
		}
		price += ch.Adds.Amount
	}
	if out.Unavailable {
		return out
	}
	was, now := l.UnitPrice, yandex.Money{Amount: price, Currency: it.Price.Currency}
	if l.Weight != nil && it.Weight != nil {
		was, now = l.Weight.PerKg, it.Weight.PerKg
	}
	switch {
	case was == now:
	case m.kind != yandex.KindShop:
		out.Warnings = append(out.Warnings,
			fmt.Sprintf("the price differs: %s in the basket, %s on the menu now", moneyText(was), moneyText(now)))
	// A shop's price here is the one a search saw, so the basket's is the newer. A change from that very
	// price since the line was first seen is told above.
	case first == was || first != now:
		out.Warnings = append(out.Warnings,
			fmt.Sprintf("it cost %s when it was searched and costs %s in the basket now", moneyText(now), moneyText(was)))
	}
	return out
}

// repriced says that a line no longer costs what it did when first seen, or "".
func repriced(l yandex.CartLine, first yandex.Money) string {
	now := linePrice(l)
	if now == first {
		return ""
	}
	return fmt.Sprintf("its price has changed since it was first seen in this basket: it was %s and is %s now",
		moneyText(first), moneyText(now))
}

func soldOut(it yandex.Item) bool { return it.InStock != nil && *it.InStock == 0 }

// choices names the picks from the item; names are what the basket calls them, in the picks' order.
func choices(it *yandex.Item, picks yandex.Picks, names []string) []Choice {
	var out []Choice
	for i, p := range picks {
		ch := Choice{Group: p.GroupID, Option: p.OptionID, Count: p.Count}
		if i < len(names) {
			ch.Name = names[i]
		}
		if it != nil {
			if g := slices.IndexFunc(it.Groups, func(g yandex.OptionGroup) bool { return g.ID == p.GroupID }); g >= 0 {
				group := it.Groups[g]
				ch.GroupName = group.Name
				if o := slices.IndexFunc(group.Options, func(o yandex.Option) bool { return o.ID == p.OptionID }); o >= 0 {
					option := group.Options[o]
					ch.Name = option.Name
					ch.Adds = &yandex.Money{Amount: option.Price.Amount * int64(p.Count), Currency: option.Price.Currency}
				}
			}
		}
		out = append(out, ch)
	}
	return out
}

func moneyText(m yandex.Money) string {
	exp, ok := yandex.CurrencyExponent(m.Currency)
	if !ok || exp == 0 || m.Amount < 0 {
		return m.Currency + " " + strconv.FormatInt(m.Amount, 10)
	}
	s := fmt.Sprintf("%0*d", exp+1, m.Amount)
	return m.Currency + " " + s[:len(s)-exp] + "." + s[len(s)-exp:]
}
