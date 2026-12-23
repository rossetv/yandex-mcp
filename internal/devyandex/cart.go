package devyandex

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"
)

func init() {
	routes["POST /api/v1/cart"] = (*Server).addToCart
	routes["PUT /api/v1/cart/{line}"] = (*Server).changeLine
	routes["DELETE /api/v1/cart/{line}"] = (*Server).removeLine
	routes["DELETE /api/v2/cart"] = (*Server).emptyCarts
	routes["POST /eats/v1/cart/v2/multi-carts"] = (*Server).multiCarts
	routes["POST /eats/v1/cart/v2/full-carts"] = (*Server).fullCart
}

const (
	bagFee           = 40
	serviceFee       = 99   // a restaurant's, and what a shop page advertises
	smallServiceFee  = 1000 // a shop's on a small order
	largeServiceFee  = 500
	serviceFeeDrop   = 4000
	freeDeliveryFrom = 8000
)

type cart struct {
	id, slug string
	revision int
	updated  time.Time
	lines    []*line
}

type line struct {
	id, quantity int
	item         *item
	picks        []pick // in the menu's order, so equal choices compare equal
	seenPrice    int
}

type pick struct {
	group   *group
	options []chosen
}

type chosen struct {
	option   *option
	quantity int
}

func samePicks(a, b []pick) bool {
	return slices.EqualFunc(a, b, func(x, y pick) bool { return x.group == y.group && slices.Equal(x.options, y.options) })
}

// unit is the price of one of the line, its extras inside, and what the discount takes off it.
func (l *line) unit() (price, off int) {
	price = l.item.price
	for _, p := range l.picks {
		for _, c := range p.options {
			price += c.option.price * c.quantity
		}
	}
	return price, l.item.price - l.item.now()
}

type picksBody []struct {
	GroupID int64   `json:"group_id"`
	Options []int64 `json:"group_options"`
	Extra   []struct {
		OptionID int64 `json:"option_id"`
		Quantity int   `json:"quantity"`
	} `json:"modifiers"`
}

// picks checks the choices sent for a dish against its menu, as Yandex does.
func picks(it *item, in picksBody) ([]pick, map[string][]string) {
	wrong := func(field, format string, args ...any) ([]pick, map[string][]string) {
		return nil, map[string][]string{field: {fmt.Sprintf(format, args...)}}
	}
	sent := map[int64]map[int64]int{}
	for _, g := range in {
		i := slices.IndexFunc(it.groups, func(m *group) bool { return m.id == g.GroupID })
		if i < 0 || sent[g.GroupID] != nil {
			return wrong("group_id", "Unknown or repeated group %d", g.GroupID)
		}
		counts := map[int64]int{}
		for _, id := range g.Options {
			if o := it.groups[i].option(id); o == nil || o.soldOut || counts[id] != 0 {
				return wrong("item_options", "Option %d is not available", id)
			}
			counts[id] = 1
		}
		for _, m := range g.Extra {
			if counts[m.OptionID] == 0 || m.Quantity < 1 || m.Quantity > it.groups[i].option(m.OptionID).max {
				return wrong("modifiers", "Wrong quantity of option %d", m.OptionID)
			}
			counts[m.OptionID] = m.Quantity
		}
		sent[g.GroupID] = counts
	}
	var out []pick
	var missing []string
	for _, g := range it.groups {
		p, total := pick{group: g}, 0
		for _, o := range g.options {
			if n := sent[g.id][o.id]; n > 0 {
				p.options = append(p.options, chosen{o, n})
				total += n
			}
		}
		switch {
		case total == 0 && g.required:
			missing = append(missing, "You have to choose an option for "+g.name)
		case total > 0 && (total < g.min || g.max > 0 && total > g.max):
			return wrong("group_id", "The selected number of options in group %d must be between %d and %d", g.id, g.min, g.max)
		case total > 0:
			out = append(out, p)
		}
	}
	if missing != nil {
		return nil, map[string][]string{"item_options": missing}
	}
	return out, nil
}

func refused(errs map[string][]string) (int, any) {
	return http.StatusBadRequest, map[string]any{"domain": "UserData", "code": 5, "err": "Invalid format", "errors": errs}
}

// overStock says whether quantity of it, beside what other lines of the cart already hold, is more than there is.
func overStock(k *cart, it *item, quantity int, but *line) bool {
	if it.stock < 0 {
		return false
	}
	if k != nil {
		for _, l := range k.lines {
			if l.item == it && l != but {
				quantity += l.quantity
			}
		}
	}
	return quantity > it.stock
}

func tooMany() (int, any) {
	return http.StatusBadRequest, map[string]any{"domain": "UserData", "code": 116, "err": "Достигнуто максимальное число одного айтема в корзине"}
}

func (s *Server) addToCart(c *call) (int, any) {
	var in struct {
		ItemID   json.RawMessage `json:"item_id"`
		Quantity int             `json:"quantity"`
		Slug     string          `json:"place_slug"`
		Business string          `json:"place_business"`
		Options  picksBody       `json:"item_options"`
	}
	if !c.decode(&in) {
		return badRequest("body", "Invalid JSON")
	}
	p := s.place(in.Slug)
	if p == nil {
		return notFound()
	}
	if (p.business == restaurant) != (in.Business == restaurant) {
		return badRequest("place_business", "Wrong kind of place")
	}
	if p.closed {
		return badRequest("place_slug", "The place is closed")
	}
	// A dish goes by its number and a product by its public_id string; neither is taken for the other.
	var id string
	if p.business == restaurant {
		var n int64
		if json.Unmarshal(in.ItemID, &n) == nil {
			id = strconv.FormatInt(n, 10)
		}
	} else {
		_ = json.Unmarshal(in.ItemID, &id)
	}
	i := slices.IndexFunc(p.items, func(it *item) bool { return it.id(p) == id })
	if i < 0 {
		return badRequest("item_id", fmt.Sprintf("menu item %s doesn't exist", in.ItemID))
	}
	it := p.items[i]
	if !it.available() {
		return badRequest("item_id", "The item is not available")
	}
	if in.Quantity < 1 {
		return badRequest("quantity", "Must be at least 1")
	}
	chose, errs := picks(it, in.Options)
	if errs != nil {
		return refused(errs)
	}
	k := s.carts[c.owner][p.slug]
	if overStock(k, it, in.Quantity, nil) {
		return tooMany()
	}
	if k == nil {
		if s.carts[c.owner] == nil {
			s.carts[c.owner] = map[string]*cart{}
		}
		s.seq++
		k = &cart{id: publicID(int64(900000 + s.seq)), slug: p.slug}
		s.carts[c.owner][p.slug] = k
	}
	var l *line
	if j := slices.IndexFunc(k.lines, func(l *line) bool { return l.item == it && samePicks(l.picks, chose) }); j >= 0 {
		l = k.lines[j]
		l.quantity += in.Quantity
	} else {
		s.seq++
		l = &line{id: firstLineID + s.seq, quantity: in.Quantity, item: it, picks: chose}
		l.seenPrice, _ = l.unit()
		k.lines = append(k.lines, l)
	}
	s.touch(k)
	return http.StatusOK, map[string]any{"item_id": in.ItemID, "id": l.id, "cart": s.cartJSON(p, k)}
}

func (s *Server) touch(k *cart) {
	k.revision++
	k.updated = s.now()
}

// ownLine finds the line the path names among the visitor's own carts.
func (s *Server) ownLine(c *call) (*cart, int) {
	id, err := strconv.Atoi(c.r.PathValue("line"))
	if err != nil {
		return nil, -1
	}
	for _, k := range s.carts[c.owner] {
		if i := slices.IndexFunc(k.lines, func(l *line) bool { return l.id == id }); i >= 0 {
			return k, i
		}
	}
	return nil, -1
}

func noLine() (int, any) {
	return http.StatusNotFound, map[string]any{"err": "Cart item not found"}
}

// changeLine sets a line's quantity and choices in place. A line made equal to another stays its own.
func (s *Server) changeLine(c *call) (int, any) {
	k, i := s.ownLine(c)
	if k == nil {
		return noLine()
	}
	var in struct {
		Quantity int       `json:"quantity"`
		Options  picksBody `json:"item_options"`
	}
	if !c.decode(&in) || in.Quantity < 1 {
		return badRequest("quantity", "Must be at least 1")
	}
	l := k.lines[i]
	chose, errs := picks(l.item, in.Options)
	if errs != nil {
		return refused(errs)
	}
	if overStock(k, l.item, in.Quantity, l) {
		return tooMany()
	}
	l.quantity, l.picks = in.Quantity, chose
	l.seenPrice, _ = l.unit()
	s.touch(k)
	return http.StatusOK, map[string]any{"id": l.id, "cart": s.cartJSON(s.place(k.slug), k)}
}

func (s *Server) removeLine(c *call) (int, any) {
	k, i := s.ownLine(c)
	if k == nil {
		return noLine()
	}
	k.lines = slices.Delete(k.lines, i, i+1)
	s.touch(k)
	if len(k.lines) == 0 {
		delete(s.carts[c.owner], k.slug)
	}
	return http.StatusOK, map[string]any{"cart": s.cartJSON(s.place(k.slug), k)}
}

// emptyCarts empties one place's cart, or every cart when the query names none. Without soft_multi it
// answers the same and removes nothing, as Yandex does.
func (s *Server) emptyCarts(c *call) (int, any) {
	if c.r.URL.Query().Get("soft_multi") != "true" {
		return http.StatusNoContent, nil
	}
	if slug := c.r.URL.Query().Get("placeSlug"); slug != "" {
		delete(s.carts[c.owner], slug)
	} else {
		delete(s.carts, c.owner)
	}
	return http.StatusNoContent, nil
}

type bill struct {
	subtotal, discount, delivery, service, bag, total int
}

func billOf(p *place, k *cart) bill {
	var b bill
	if len(k.lines) == 0 {
		return b
	}
	for _, l := range k.lines {
		price, off := l.unit()
		b.subtotal += price * l.quantity
		b.discount += off * l.quantity
	}
	goods := b.subtotal - b.discount
	b.delivery, b.service = p.deliveryFee, serviceFee
	if p.business != restaurant {
		b.bag, b.service = bagFee, smallServiceFee
		if goods >= serviceFeeDrop {
			b.service = largeServiceFee
		}
		if goods >= freeDeliveryFrom {
			b.delivery = 0
		}
	}
	b.total = goods + b.delivery + b.service + b.bag
	return b
}

func lineJSON(k *cart, l *line, restaurantDish bool) map[string]any {
	price, off := l.unit()
	options := []any{}
	for _, p := range l.picks {
		group := []any{}
		for _, c := range p.options {
			group = append(group, map[string]any{"id": c.option.id, "name": c.option.name, "quantity": c.quantity})
		}
		options = append(options, map[string]any{"group_id": p.group.id, "group_name": p.group.name, "group_options": group})
	}
	it := l.item
	menu := map[string]any{"available": it.available(), "adult": it.adult, "is_catch_weight": it.step != 0, "labels": []string{}}
	if it.papers {
		menu["labels"] = []string{"need_verification"}
	}
	if it.stock >= 0 {
		menu["in_stock"] = it.stock
		// Stock that fell after the line was made shows here; the line itself is left as it was.
		if overStock(k, it, 0, nil) {
			menu["available_quantity"], menu["out_of_stock_quantity"] = it.stock, l.quantity-min(l.quantity, it.stock)
		}
	}
	if it.step != 0 {
		menu["weight_kilograms"] = strconv.FormatFloat(float64(l.quantity*it.step)/1000, 'f', -1, 64)
		menu["weight_data"] = weightData(it)
	}
	out := map[string]any{
		"id": l.id, "item_id": itemID(it, restaurantDish), "item_uid": fmt.Sprintf("uid-%d", it.num), "public_id": it.public, "name": it.name, "quantity": l.quantity,
		"price": price, "decimal_price": strconv.Itoa(price), "subtotal": strconv.Itoa(price * l.quantity), "weight": it.size,
		"promo_price": nil, "decimal_promo_price": nil, "promo_subtotal": nil,
		"item_options": options, "place_menu_item": menu,
	}
	if off != 0 {
		out["promo_price"], out["decimal_promo_price"] = price-off, strconv.Itoa(price-off)
		out["promo_subtotal"] = strconv.Itoa((price - off) * l.quantity)
	}
	return out
}

// A shop product's line has no number: Yandex sends 0.
func itemID(it *item, restaurantDish bool) int64 {
	if restaurantDish {
		return it.num
	}
	return 0
}

// sum is an amount as the bill writes it: a template, its thousands parted by a no-break space.
func sum(tenge int) string {
	n := strconv.Itoa(tenge)
	if len(n) > 3 {
		n = n[:len(n)-3] + "\u00a0" + n[len(n)-3:]
	}
	return n + " $SIGN$$CURRENCY$"
}

func country() map[string]any {
	cur := currency()
	cur["template"], cur["text"] = "$VALUE$ $SIGN$$CURRENCY$", "tenge"
	return map[string]any{"code": "KZ", "currency": cur, "id": 5}
}

const bagName = "Bag"

// cartJSON is one place's cart with its bill; k is nil when there is none.
func (s *Server) cartJSON(p *place, k *cart) map[string]any {
	if k == nil {
		k = &cart{}
		if p != nil {
			k.slug = p.slug
		}
	}
	b := bill{}
	items, updated, changed := []any{}, "", false
	if len(k.lines) > 0 {
		b, updated = billOf(p, k), k.updated.Format(time.RFC3339)
		for _, l := range k.lines {
			items = append(items, lineJSON(k, l, p.business == restaurant))
			price, _ := l.unit()
			changed = changed || price != l.seenPrice
		}
	}
	out := map[string]any{
		"id": k.id, "revision": k.revision, "place_slug": k.slug, "items": items, "charges": []any{}, "additional_payments": []any{},
		// Not the goods: the old prices and the bag. What a discount takes off shows on the lines alone.
		"decimal_subtotal": strconv.Itoa(b.subtotal + b.bag), "decimal_delivery_fee": strconv.Itoa(b.delivery),
		"decimal_discount": "0", "decimal_total": strconv.Itoa(b.total), "cart_screen_total": sum(b.subtotal - b.discount + b.bag),
		"country":       country(),
		"shipping_type": "delivery", "is_prices_updated": changed, "updated_at": updated,
		"delivery_time": map[string]any{"min": 35, "max": 45, "unit": "minutes"},
	}
	requirements := map[string]any{"violated_constraints": []any{}}
	out["requirements"] = requirements
	if p == nil {
		return out
	}
	out["place"] = map[string]any{
		"name": p.name, "slug": p.slug, "brand_slug": p.brand, "business": p.business, "address": address(p), "available": !p.closed,
	}
	requirements["min_order_cost"], requirements["decimal_min_order_cost"] = p.minOrder, strconv.Itoa(p.minOrder)
	if len(items) == 0 {
		return out
	}
	charge := func(title string, tenge int) map[string]any {
		return map[string]any{"title": title, "cost": sum(tenge), "type": "delivery"}
	}
	charges := []any{charge("Delivery", b.delivery)}
	if b.bag != 0 {
		charges = append([]any{charge(bagName, b.bag)}, charges...)
		// The bag once more, in another shape.
		out["additional_payments"] = []any{map[string]any{
			"amount": map[string]any{"amount": sum(b.bag)}, "title": map[string]any{"text": bagName}, "type": "delivery_fee",
		}}
	}
	out["charges"] = charges
	// The service fee is nowhere else.
	out["expenses_holding"] = map[string]any{"title": "Service fee", "holding_amount": b.service, "description": "Less on a larger order"}
	var violated []any
	if short := p.minOrder - (b.subtotal - b.discount); short > 0 {
		requirements["sum_to_min_order"] = short
		violated = append(violated, map[string]any{"type": "min_order_cost", "title": "Minimum order",
			"violation_message": fmt.Sprintf("Add %d ₸ more", short)})
	}
	if p.closed {
		violated = append(violated, map[string]any{"type": "place_unavailable", "title": "Closed",
			"violation_message": "The place is closed"})
	}
	if violated != nil {
		requirements["violated_constraints"] = violated
	}
	return out
}

func (s *Server) fullCart(c *call) (int, any) {
	slug := c.r.URL.Query().Get("placeSlug")
	return http.StatusOK, map[string]any{"cart": s.cartJSON(s.place(slug), s.carts[c.owner][slug])}
}

func (s *Server) multiCarts(c *call) (int, any) {
	var own []*cart
	for _, k := range s.carts[c.owner] {
		own = append(own, k)
	}
	slices.SortFunc(own, func(a, b *cart) int { return cmp.Compare(a.slug, b.slug) })
	carts := []any{}
	for _, k := range own {
		p := s.place(k.slug)
		b := billOf(p, k)
		items := []any{}
		for _, l := range k.lines {
			var id any = l.item.public
			if p.business == restaurant {
				id = l.item.num
			}
			items = append(items, map[string]any{"id": l.id, "item_id": id, "public_id": l.item.public,
				"quantity": l.quantity, "item_picture_uri": l.item.picture})
		}
		// The bag looks like any product here.
		if b.bag != 0 {
			items = append(items, map[string]any{"id": firstLineID + 900000 + len(carts), "item_id": publicID(1), "public_id": publicID(1),
				"quantity": 1, "item_picture_uri": "https://avatars.mds.yandex.net/get-dev/1/orig"})
		}
		goods := b.subtotal - b.discount + b.bag
		carts = append(carts, map[string]any{
			"cart_id": k.id, "place_slug": p.slug, "place_name": p.name, "place_business": p.business, "items": items,
			"items_cost_decimal": strconv.Itoa(b.total), "items_cost_template": sum(b.total),
			"promo_subtotal_decimal": strconv.Itoa(goods), "promo_subtotal_template": sum(goods),
			"delivery_time": map[string]any{"min": 35, "max": 45}, "country": country(),
		})
	}
	return http.StatusOK, map[string]any{"carts": carts, "title": "Your carts", "subtitle": ""}
}
