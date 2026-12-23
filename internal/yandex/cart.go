package yandex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	pathCartLines  = "/api/v1/cart"
	pathMultiCarts = "/eats/v1/cart/v2/multi-carts"
)

var (
	// ErrQuantity means a line was asked for with less than one of the item; removing is its own call.
	ErrQuantity = errors.New("yandex: a line holds at least one")
	// ErrNotEmptied means Yandex accepted the emptying of a basket and the basket still holds something.
	ErrNotEmptied = errors.New("yandex: the basket was not emptied")
)

// CartSummary is one of the person's baskets, of which there is at most one a store.
type CartSummary struct {
	Slug   string `json:"store"`
	Name   string `json:"store_name"`
	Kind   Kind   `json:"kind"`
	CartID string `json:"id"`
	Lines  int    `json:"lines"` // what the person ordered, without what the store adds by itself
	Cost   Money  `json:"cost"`
	// Unread means Yandex refused to show this basket, so Lines is not known.
	Unread bool `json:"unread,omitempty"`
}

// cartText is a value Yandex writes as a string in one place and as a number in another.
type cartText string

func (t *cartText) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, (*string)(t))
	}
	var n json.Number
	err := json.Unmarshal(b, &n)
	*t = cartText(n)
	return err
}

type cartCountry struct {
	Currency struct {
		Code string `json:"code"`
	} `json:"currency"`
}

// cartAmountRE is how a charge is written: a number and then a template for the currency's sign. A comma
// or a point before three digits may mark thousands or decimals, so it is read only when the other mark
// follows and settles it.
var cartAmountRE = regexp.MustCompile(`^(?:` +
	`([0-9]+|[0-9]{1,3}(?:[ \x{a0}\x{202f}][0-9]{3})+)(?:[.,]([0-9]{1,2}))?` +
	`|([0-9]{1,3}(?:,[0-9]{3})+)\.([0-9]{1,2})` +
	`|([0-9]{1,3}(?:\.[0-9]{3})+),([0-9]{1,2})` +
	`)[ \x{a0}\x{202f}]\$SIGN\$\$CURRENCY\$$`)

func cartAmount(text, currency string) (Money, error) {
	m := cartAmountRE.FindStringSubmatch(text)
	if m == nil {
		return Money{}, errBadAmount
	}
	// Only one of the three forms matched, so the others' groups are empty.
	number := strings.NewReplacer(" ", "", "\u00a0", "", "\u202f", "", ",", "", ".", "").Replace(m[1] + m[3] + m[5])
	if frac := m[2] + m[4] + m[6]; frac != "" {
		number += "." + frac
	}
	return ParseMoney(number, currency)
}

type cartWire struct {
	ID       cartText    `json:"id"`
	Revision cartText    `json:"revision"`
	Slug     string      `json:"place_slug"`
	Country  cartCountry `json:"country"`
	Place    struct {
		Name     string `json:"name"`
		Slug     string `json:"slug"`
		Brand    string `json:"brand_slug"`
		Business string `json:"business"`
	} `json:"place"`
	Items         []cartLineWire `json:"items"`
	PricesUpdated bool           `json:"is_prices_updated"`
	// A combo's shape was not recorded.
	Combos  json.RawMessage `json:"combos"`
	Charges []struct {
		Title string `json:"title"`
		Cost  string `json:"cost"`
		Type  string `json:"type"`
	} `json:"charges"`
	// The service fee is nowhere else.
	Holding struct {
		Title  string   `json:"title"`
		Amount cartText `json:"holding_amount"`
	} `json:"expenses_holding"`
	Delivery     cartText `json:"decimal_delivery_fee"`
	Discount     cartText `json:"decimal_discount"`
	Total        cartText `json:"decimal_total"`
	Requirements struct {
		MinOrder   cartText `json:"min_order_cost"`
		ToMinOrder cartText `json:"sum_to_min_order"`
		Violated   []struct {
			Title   string `json:"title"`
			Message string `json:"violation_message"`
		} `json:"violated_constraints"`
	} `json:"requirements"`
}

type cartLineWire struct {
	ID            cartText `json:"id"`
	ItemID        cartText `json:"item_id"`
	PublicID      string   `json:"public_id"`
	Name          string   `json:"name"`
	Quantity      int      `json:"quantity"`
	Price         cartText `json:"decimal_price"`
	PromoPrice    cartText `json:"decimal_promo_price"`
	Subtotal      cartText `json:"subtotal"`
	PromoSubtotal cartText `json:"promo_subtotal"`
	Options       []struct {
		GroupID cartText `json:"group_id"`
		Options []struct {
			ID       cartText `json:"id"`
			Name     string   `json:"name"`
			Quantity int      `json:"quantity"`
		} `json:"group_options"`
	} `json:"item_options"`
	Menu struct {
		Available  *bool    `json:"available"`
		Adult      bool     `json:"adult"`
		Labels     []string `json:"labels"`
		InStock    *int     `json:"in_stock"`
		Left       int      `json:"available_quantity"`
		Short      int      `json:"out_of_stock_quantity"`
		ByWeight   bool     `json:"is_catch_weight"`
		WeightData struct {
			PerKg      cartText `json:"price_per_kg"`
			PromoPerKg cartText `json:"promo_price_per_kg"`
			Step       int      `json:"quantim_value_g"`
		} `json:"weight_data"`
	} `json:"place_menu_item"`
}

// cartCall is a call about the basket at slug, or about all of them when slug is "".
func cartCall(method, path, token string, at Point, slug string, body any) request {
	q := url.Values{
		"latitude":                        {strconv.FormatFloat(at.Lat, 'f', -1, 64)},
		"longitude":                       {strconv.FormatFloat(at.Lon, 'f', -1, 64)},
		"screen":                          {"menu"},
		"shippingType":                    {"delivery"},
		"autoTranslate":                   {"false"},
		"plus_subscription_toggle_state":  {"false"},
		"combo_subscription_toggle_state": {"false"},
	}
	if path != pathMultiCarts && path != pathFullCarts {
		q.Set("soft_multi", "true")
		q.Set("is_delivery_without_address", "false")
	}
	if slug != "" {
		q.Set("placeSlug", slug)
	}
	return request{Method: method, Path: path, Query: q, Token: token, At: &at, Store: slug, Body: body}
}

type cartEntry struct {
	CartID   cartText    `json:"cart_id"`
	Slug     string      `json:"place_slug"`
	Name     string      `json:"place_name"`
	Business string      `json:"place_business"`
	Cost     cartText    `json:"items_cost_decimal"`
	Country  cartCountry `json:"country"`
}

func multiCarts(send sender, token string, at Point) ([]cartEntry, error) {
	var out struct {
		Carts []cartEntry `json:"carts"`
	}
	r := cartCall(http.MethodPost, pathMultiCarts, token, at, "", map[string]bool{"need_items_icons": true})
	err := send(r, &out)
	return out.Carts, err
}

func fullCart(send sender, token string, at Point, slug string) (*cartWire, error) {
	if err := CheckSlug(slug); err != nil {
		return nil, err
	}
	var out struct {
		Cart *cartWire `json:"cart"`
	}
	if err := send(cartCall(http.MethodPost, pathFullCarts, token, at, slug, struct{}{}), &out); err != nil {
		return nil, err
	}
	// An answer with no cart in it must not pass for an empty basket.
	if out.Cart == nil {
		return nil, &shapeError{}
	}
	return out.Cart, nil
}

// Carts lists the person's baskets. Each is read in full as well, since the list counts the bag a store
// adds by itself among a basket's items.
func (c *Client) Carts(ctx context.Context, token string, at Point) ([]CartSummary, error) {
	send := c.operation(ctx)
	entries, err := multiCarts(send, token, at)
	if err != nil {
		return nil, err
	}
	out := make([]CartSummary, 0, len(entries))
	for _, e := range entries {
		// Lavka is a service of its own, which is not offered.
		if e.Business == "store" || strings.HasPrefix(e.Slug, "lavka") {
			continue
		}
		money, err := ParseMoney(e.Cost, e.Country.Currency.Code)
		if err != nil {
			return nil, &shapeError{}
		}
		one := CartSummary{Slug: e.Slug, Name: e.Name, Kind: cartKind(e.Business), CartID: string(e.CartID), Cost: money}
		full, err := fullCart(send, token, at, e.Slug)
		var refusal *StatusError
		switch {
		case err == nil:
			one.Lines = len(full.Items)
		// One store's refusal is not to hide the other baskets.
		case errors.As(err, &refusal):
			one.Unread = true
		default:
			return nil, err
		}
		out = append(out, one)
	}
	return out, nil
}

// Cart reads the basket at one store with its bill. A store with no basket gives one with no lines.
func (c *Client) Cart(ctx context.Context, token string, at Point, slug string) (Cart, error) {
	w, err := fullCart(c.operation(ctx), token, at, slug)
	if err != nil {
		return Cart{}, err
	}
	return readCart(slug, w)
}

func cartKind(business string) Kind {
	switch business {
	case "":
		return ""
	case string(KindRestaurant):
		return KindRestaurant
	}
	return KindShop
}

func (w *cartWire) hasCombos() bool {
	var combos []json.RawMessage
	return json.Unmarshal(w.Combos, &combos) == nil && len(combos) > 0
}

// readCart turns Yandex's basket at slug into a Cart.
func readCart(slug string, w *cartWire) (Cart, error) {
	currency := w.Country.Currency.Code
	out := Cart{ID: string(w.ID), Revision: string(w.Revision), Slug: slug, Kind: cartKind(w.Place.Business),
		Brand: w.Place.Brand, StoreName: w.Place.Name, Currency: currency, Lines: []CartLine{},
		PricesUpdated: w.PricesUpdated, Combos: w.hasCombos()}
	zero := Money{Currency: currency}
	out.Subtotal, out.Delivery, out.Discount, out.Total, out.MinOrder = zero, zero, zero, zero, zero
	if len(w.Items) == 0 && !out.Combos {
		return out, nil
	}
	// Without the kind of store there is no telling which of a line's two ids is the item's.
	if out.Kind == "" {
		return Cart{}, &shapeError{}
	}

	bad := false
	money := func(t cartText) Money {
		m, err := ParseMoney(t, currency)
		bad = bad || err != nil
		return m
	}
	orZero := func(t cartText) Money {
		if t == "" {
			return zero
		}
		return money(t)
	}
	first := func(promo, full cartText) Money {
		if promo != "" {
			return money(promo)
		}
		return money(full)
	}
	out.Total = money(w.Total)
	out.Delivery, out.Discount, out.MinOrder = orZero(w.Delivery), orZero(w.Discount), orZero(w.Requirements.MinOrder)
	short, err := ParseMoney(w.Requirements.ToMinOrder, currency)
	out.UnderMinimum = err == nil && short.Amount > 0
	delivery := -1
	for _, x := range w.Charges {
		// A charge that cannot be read is left to the rest that is not itemised.
		amount, err := cartAmount(x.Cost, currency)
		if err != nil {
			continue
		}
		// A bag is of the delivery type too and comes first: the fee is the last that equals it.
		if x.Type == "delivery" && amount == out.Delivery {
			delivery = len(out.Charges)
		}
		out.Charges = append(out.Charges, Charge{Title: x.Title, Amount: amount, Kind: ChargeOther})
	}
	if delivery >= 0 {
		out.Charges[delivery].Kind = ChargeDelivery
	}
	if fee, err := ParseMoney(w.Holding.Amount, currency); err == nil {
		out.Charges = append(out.Charges, Charge{Title: w.Holding.Title, Amount: fee, Kind: ChargeService})
	}
	for _, v := range w.Requirements.Violated {
		if v.Message == "" {
			v.Message = v.Title
		}
		out.Violations = append(out.Violations, v.Message)
	}

	for _, x := range w.Items {
		menu := x.Menu
		line := CartLine{ID: string(x.ID), ItemID: x.PublicID, Name: x.Name, Quantity: x.Quantity,
			UnitPrice: first(x.PromoPrice, x.Price), Total: first(x.PromoSubtotal, x.Subtotal),
			Available: menu.Available == nil || *menu.Available, Adult: menu.Adult,
			NeedsDocs: slices.Contains(menu.Labels, "need_verification")}
		if out.Kind == KindRestaurant {
			line.ItemID = string(x.ItemID)
		}
		names := map[Pick]string{}
		for _, g := range x.Options {
			for _, o := range g.Options {
				p := Pick{GroupID: string(g.GroupID), OptionID: string(o.ID), Count: max(o.Quantity, 1)}
				line.Picks = append(line.Picks, p)
				names[p] = o.Name
			}
		}
		line.Picks = line.Picks.Canonical()
		for _, p := range line.Picks {
			line.PickNames = append(line.PickNames, names[p])
		}
		if menu.ByWeight && menu.WeightData.Step > 0 {
			line.Weight = &Weight{StepGrams: menu.WeightData.Step, PerKg: first(menu.WeightData.PromoPerKg, menu.WeightData.PerKg)}
		}
		left, short := menu.Left, menu.Short > 0
		if !short && menu.InStock != nil && x.Quantity > *menu.InStock {
			left, short = *menu.InStock, true
		}
		if line.Available && short {
			line.Available = false
			out.Violations = append(out.Violations, fmt.Sprintf("Only %d of %s left", left, x.Name))
		}
		out.Lines = append(out.Lines, line)
		out.Subtotal.Amount += line.Total.Amount
	}
	if bad {
		return Cart{}, &shapeError{}
	}
	rest := out.Total.Amount - out.Subtotal.Amount + out.Discount.Amount
	for _, x := range out.Charges {
		rest -= x.Amount.Amount
	}
	left := "Not itemised by Yandex"
	if out.Combos {
		left = "Includes a combo this server cannot show"
	}
	if rest != 0 || out.Combos {
		out.Charges = append(out.Charges, Charge{Title: left, Amount: Money{rest, currency}, Kind: ChargeOther})
	}
	return out, nil
}

// writtenCart is the basket an answer to a write holds, or nil when it holds none that can be read: the
// write has happened by then, so this is never an error.
func writtenCart(slug string, raw json.RawMessage) *Cart {
	var w cartWire
	if json.Unmarshal(raw, &w) != nil || w.Slug != slug && w.Place.Slug != slug {
		return nil
	}
	out, err := readCart(slug, &w)
	if err != nil {
		return nil
	}
	return &out
}

type cartOptions struct {
	GroupID   json.Number    `json:"group_id"`
	Options   []json.Number  `json:"group_options"`
	Modifiers []cartModifier `json:"modifiers"`
}

type cartModifier struct {
	OptionID json.Number `json:"option_id"`
	Quantity int         `json:"quantity"`
}

// cartNumber is an id that Yandex takes only as a JSON number.
func cartNumber(id string) (json.Number, error) {
	n, err := strconv.ParseUint(id, 10, 63)
	if err != nil || strconv.FormatUint(n, 10) != id {
		return "", ErrInvalidID
	}
	return json.Number(id), nil
}

// itemOptions writes picks as Yandex takes them: it needs both lists.
func itemOptions(picks Picks) ([]cartOptions, error) {
	out := []cartOptions{}
	for _, p := range picks.Canonical() {
		group, errGroup := cartNumber(p.GroupID)
		option, errOption := cartNumber(p.OptionID)
		if err := errors.Join(errGroup, errOption); err != nil {
			return nil, ErrInvalidID
		}
		if n := len(out); n == 0 || out[n-1].GroupID != group {
			out = append(out, cartOptions{GroupID: group})
		}
		g := &out[len(out)-1]
		g.Options = append(g.Options, option)
		g.Modifiers = append(g.Modifiers, cartModifier{OptionID: option, Quantity: p.Count})
	}
	return out, nil
}

// AddLine puts quantity of an item in the basket at slug: a restaurant's dish by its numeric id, a shop's
// product by its public id. It gives the line's id, and the basket when the answer holds it. Adding the
// same item with the same picks again adds to that line.
func (c *Client) AddLine(ctx context.Context, token string, at Point, slug string, kind Kind, itemID string, quantity int, picks Picks) (string, *Cart, error) {
	if err := CheckSlug(slug); err != nil {
		return "", nil, err
	}
	if quantity < 1 {
		return "", nil, ErrQuantity
	}
	options, err := itemOptions(picks)
	if err != nil {
		return "", nil, err
	}
	body := struct {
		ItemID   any           `json:"item_id"`
		Quantity int           `json:"quantity"`
		Slug     string        `json:"place_slug"`
		Business Kind          `json:"place_business"`
		Options  []cartOptions `json:"item_options,omitempty"`
	}{ItemID: itemID, Quantity: quantity, Slug: slug, Business: kind, Options: options}
	switch {
	case kind == KindRestaurant:
		if body.ItemID, err = cartNumber(itemID); err != nil {
			return "", nil, err
		}
	case kind != KindShop || itemID == "":
		return "", nil, ErrInvalidID
	}
	var out struct {
		ID   cartText        `json:"id"`
		Cart json.RawMessage `json:"cart"`
	}
	r := cartCall(http.MethodPost, pathCartLines, token, at, "", body)
	r.Store = slug // the query names no store when a line is added
	if err := c.operation(ctx)(r, &out); err != nil {
		return "", nil, err
	}
	if CheckLineID(string(out.ID)) != nil {
		return "", nil, &shapeError{}
	}
	return string(out.ID), writtenCart(slug, out.Cart), nil
}

// lineCall is a call about one line of the basket at slug.
func lineCall(method, token string, at Point, slug, lineID string, body any) (request, error) {
	if err := errors.Join(CheckSlug(slug), CheckLineID(lineID)); err != nil {
		return request{}, ErrInvalidID
	}
	return cartCall(method, pathCartLines+"/"+lineID, token, at, slug, body), nil
}

// ChangeLine sets a line's quantity and picks. The picks are the whole of what the line is to have:
// Yandex drops those left out. It gives the basket when the answer holds it.
func (c *Client) ChangeLine(ctx context.Context, token string, at Point, slug, lineID string, quantity int, picks Picks) (*Cart, error) {
	if quantity < 1 {
		return nil, ErrQuantity
	}
	options, err := itemOptions(picks)
	if err != nil {
		return nil, err
	}
	r, err := lineCall(http.MethodPut, token, at, slug, lineID, map[string]any{"quantity": quantity, "item_options": options})
	if err != nil {
		return nil, err
	}
	var out struct {
		Cart json.RawMessage `json:"cart"`
	}
	r.EmptyOK = true
	if err := c.operation(ctx)(r, &out); err != nil {
		return nil, err
	}
	return writtenCart(slug, out.Cart), nil
}

// RemoveLine takes one line out of the basket at slug.
func (c *Client) RemoveLine(ctx context.Context, token string, at Point, slug, lineID string) error {
	r, err := lineCall(http.MethodDelete, token, at, slug, lineID, nil)
	if err != nil {
		return err
	}
	return c.operation(ctx)(r, nil)
}

// EmptyCart empties the basket at one store, and reads it back to see that it is empty.
func (c *Client) EmptyCart(ctx context.Context, token string, at Point, slug string) error {
	if err := CheckSlug(slug); err != nil {
		return err
	}
	send := c.operation(ctx)
	if err := send(cartCall(http.MethodDelete, pathCarts, token, at, slug, nil), nil); err != nil {
		return err
	}
	left, err := fullCart(send, token, at, slug)
	if err != nil {
		return sentAlready(err)
	}
	if len(left.Items) > 0 || left.hasCombos() {
		return ErrNotEmptied
	}
	return nil
}
