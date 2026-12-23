package yandex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

const (
	pathShopSearch = "/api/v1/menu/search"
	menuPrefix     = "/api/v2/menu/retrieve/"

	// A long list of searches of one shop goes at its owner's pace for this many, and after them at a
	// third of it, as nobody at the site searches that fast.
	briskSearches = 10
)

// count reads a stock count, and gives nil for none.
func count(n looseNumber) *int {
	v, err := strconv.Atoi(string(n))
	if err != nil || v < 0 {
		return nil
	}
	return &v
}

// wireItem is a shop's product or a restaurant's dish, which differ in a few names.
type wireItem struct {
	ID          looseNumber `json:"id"`
	PublicID    string      `json:"public_id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Available   *bool       `json:"available"`
	InStock     looseNumber `json:"inStock"`

	Price             looseNumber `json:"price"`
	DecimalPrice      looseNumber `json:"decimalPrice"`
	PromoPrice        looseNumber `json:"promoPrice"`
	DecimalPromoPrice looseNumber `json:"decimalPromoPrice"`

	Picture struct {
		URL string `json:"url"`
		URI string `json:"uri"`
	} `json:"picture"`
	Weight  string `json:"weight"`
	Measure struct {
		Value looseNumber `json:"value"`
		Unit  string      `json:"measure_unit"`
	} `json:"measure"`
	Adult      bool `json:"adult"`
	WeightData *struct {
		PerKg      looseNumber `json:"price_per_kg"`
		PromoPerKg looseNumber `json:"promo_price_per_kg"`
		Step       int         `json:"quantim_value_g"`
	} `json:"weight_data"`
	ProductGroups []json.RawMessage `json:"optionGroups"`
	DishGroups    []json.RawMessage `json:"optionsGroups"`
}

// prices gives what is paid and, when that is less, the ordinary price.
func prices(ordinary, promo looseNumber, cur string) (Money, *Money, error) {
	price, err := ParseMoney(ordinary, cur)
	if err != nil {
		return Money{}, nil, err
	}
	if p, err := ParseMoney(promo, cur); err == nil && p.Amount < price.Amount {
		return p, &price, nil
	}
	return price, nil, nil
}

// item makes an Item of the answer's, and reports false for one that cannot be offered.
func (w wireItem) item(kind Kind, cur string) (Item, bool) {
	id, groups := w.PublicID, w.ProductGroups
	if kind == KindRestaurant {
		id, groups = string(w.ID), w.DishGroups
		if n := count(w.ID); n == nil {
			id = ""
		}
	}
	ordinary, promo := w.DecimalPrice, w.DecimalPromoPrice
	if ordinary == "" {
		ordinary = w.Price
	}
	if promo == "" {
		promo = w.PromoPrice
	}
	price, old, err := prices(ordinary, promo, cur)
	if err != nil || id == "" || w.Name == "" {
		return Item{}, false
	}
	it := Item{ID: id, Name: w.Name, Price: price, OldPrice: old, Size: w.Weight, InStock: count(w.InStock), Adult: w.Adult}
	if it.Size == "" && w.Measure.Value != "" {
		it.Size = strings.TrimSpace(string(w.Measure.Value) + " " + w.Measure.Unit)
	}
	if w.Available != nil && !*w.Available {
		it.InStock = new(int)
	}
	if it.ImageURL = pictureURL(w.Picture.URL); it.ImageURL == "" {
		it.ImageURL = pictureURL(w.Picture.URI)
	}
	if d := w.WeightData; d != nil {
		perKg, _, err := prices(d.PerKg, d.PromoPerKg, cur)
		// Without its step a quantity of weighed goods means nothing.
		if err != nil || d.Step <= 0 {
			return Item{}, false
		}
		it.Weight = &Weight{StepGrams: d.Step, PerKg: perKg}
	}
	if it.Groups, err = readGroups(groups, cur); err != nil {
		return Item{}, false
	}
	return it, true
}

type described struct {
	Item
	description string
	category    string // the first the menu lists it in
}

// MenuSection is one category of a restaurant's menu.
type MenuSection struct {
	Name  string
	Items []Item
}

// Menu gives a restaurant's menu for today, category by category.
func (c *Client) Menu(ctx context.Context, token, slug string, at Point) ([]MenuSection, error) {
	if err := checkStore(slug); err != nil {
		return nil, err
	}
	dishes, err := c.menu(c.operation(ctx), token, slug, at)
	if err != nil {
		return nil, err
	}
	var out []MenuSection
	for _, d := range dishes {
		if n := len(out); n == 0 || out[n-1].Name != d.category {
			out = append(out, MenuSection{Name: d.category})
		}
		last := &out[len(out)-1]
		last.Items = append(last.Items, d.Item)
	}
	return out, nil
}

// menu reads a restaurant's whole menu.
func (c *Client) menu(send sender, token, slug string, at Point) ([]described, error) {
	var out struct {
		Payload struct {
			Categories []json.RawMessage `json:"categories"`
		} `json:"payload"`
	}
	r := request{Method: http.MethodGet, Path: menuPrefix + slug, Store: slug, Token: token, At: &at, Large: true, Query: url.Values{
		"latitude":      {strconv.FormatFloat(at.Lat, 'f', -1, 64)},
		"longitude":     {strconv.FormatFloat(at.Lon, 'f', -1, 64)},
		"autoTranslate": {"false"},
	}}
	if err := send(r, &out); err != nil {
		return nil, err
	}
	if out.Payload.Categories == nil {
		return nil, &shapeError{}
	}
	c.rememberKind(slug, KindRestaurant)
	cur := c.currencyOf("")
	var dishes []described
	// A dish may be listed in more than one category.
	listed := map[string]bool{}
	eachOf(out.Payload.Categories, func(cat struct {
		Name  string            `json:"name"`
		Items []json.RawMessage `json:"items"`
	}) {
		eachOf(cat.Items, func(w wireItem) {
			if it, ok := w.item(KindRestaurant, cur); ok && !listed[it.ID] {
				listed[it.ID] = true
				dishes = append(dishes, described{it, w.Description, cleanWords(cat.Name)})
			}
		})
	})
	return dishes, nil
}

// shopSearch is Yandex's own search inside one shop.
func (c *Client) shopSearch(send sender, token, slug, words string, at Point) ([]Item, error) {
	var out struct {
		Blocks   []json.RawMessage `json:"blocks"`
		Currency json.RawMessage   `json:"currency"`
	}
	r := request{Method: http.MethodPost, Path: pathShopSearch, Store: slug, Token: token, At: &at, Large: true, Body: map[string]any{
		"place_slug": slug, "text": words, "location": map[string]float64{"lat": at.Lat, "lon": at.Lon},
	}}
	if err := send(r, &out); err != nil {
		return nil, err
	}
	if out.Blocks == nil {
		return nil, &shapeError{}
	}
	var named struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(out.Currency, &named)
	cur := c.currencyOf(named.Code)
	var items []Item
	listed := map[string]bool{}
	eachOf(out.Blocks, func(b struct {
		Payload struct {
			Products []json.RawMessage `json:"products"`
		} `json:"payload"`
	}) {
		eachOf(b.Payload.Products, func(w wireItem) {
			if it, ok := w.item(KindShop, cur); ok && !listed[it.ID] {
				listed[it.ID] = true
				items = append(items, it)
			}
		})
	})
	c.rememberKind(slug, KindShop)
	return items, nil
}

func isNoShop(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == http.StatusNotFound && se.Code == "place_not_found"
}

// holds reports whether text has every one of words.
func holds(text string, words []string) bool {
	for _, w := range words {
		if !strings.Contains(text, w) {
			return false
		}
	}
	return true
}

// nameFirst puts the items whose name starts with the words or holds each as a whole word first, then
// those that hold every word somewhere in their name, and otherwise keeps their order.
func nameFirst(items []Item, words []string) []Item {
	phrase := strings.Join(words, " ")
	rank := func(it Item) int {
		name := strings.ToLower(it.Name)
		parts := strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		whole := func(w string) bool { return slices.Contains(parts, w) }
		switch {
		case strings.HasPrefix(name, phrase) || !slices.ContainsFunc(words, func(w string) bool { return !whole(w) }):
			return 0
		case holds(name, words):
			return 1
		}
		return 2
	}
	slices.SortStableFunc(items, func(a, b Item) int { return rank(a) - rank(b) })
	return items
}

// matching gives the dishes that hold every word: those that hold them all in the name, then in the name and
// description, then those where only one of their choices does.
func matching(dishes []described, words []string) []Item {
	var found, inside []Item
	for _, d := range dishes {
		if holds(strings.ToLower(d.Name+" "+d.description), words) {
			found = append(found, d.Item)
		} else if it := d.Item; len(choicesHolding(it, words)) > 0 {
			it.Choices = choicesHolding(it, words)
			inside = append(inside, it)
		}
	}
	return append(nameFirst(found, words), inside...)
}

// choicesHolding names the dish's choices that hold every word, each name once.
func choicesHolding(it Item, words []string) (names []string) {
	for _, g := range it.Groups {
		for _, o := range g.Options {
			if holds(strings.ToLower(o.Name), words) && !slices.Contains(names, o.Name) {
				names = append(names, o.Name)
			}
		}
	}
	return names
}

// SearchStore finds items in one store by words, and says what kind of store it is. It gives every
// match, best first; there can be hundreds.
func (c *Client) SearchStore(ctx context.Context, token, slug, words string, at Point) (Kind, []Item, error) {
	return c.StoreSearch(ctx, token, slug, at)(words)
}

// StoreSearch is SearchStore for several searches of one store: a restaurant's menu is read once for
// all of them, and not kept after. The searches may run at once; a long list of them slows down.
func (c *Client) StoreSearch(ctx context.Context, token, slug string, at Point) func(words string) (Kind, []Item, error) {
	menu := c.menuOnce(token, slug, at)
	slow := newLimiter(c.rate/3, briskSearches, c.now)
	return func(words string) (Kind, []Item, error) {
		send := c.operation(ctx)
		paced := func(r request, out any) error {
			if r.Path == pathShopSearch {
				if err := slow.Wait(ctx); err != nil {
					return notSent{err}
				}
			}
			return send(r, out)
		}
		return c.searchStore(paced, token, slug, words, at, menu)
	}
}

// menuReader reads a menu as part of the operation that send belongs to.
type menuReader func(send sender) ([]described, error)

// menuOnce reads the restaurant's menu when it is first asked for, and gives that reading from then on.
func (c *Client) menuOnce(token, slug string, at Point) menuReader {
	var (
		once   sync.Once
		dishes []described
		err    error
	)
	return func(send sender) ([]described, error) {
		once.Do(func() { dishes, err = c.menu(send, token, slug, at) })
		return dishes, err
	}
}

func (c *Client) searchStore(send sender, token, slug, words string, at Point, menu menuReader) (Kind, []Item, error) {
	if err := checkStore(slug); err != nil {
		return "", nil, err
	}
	split := strings.Fields(strings.ToLower(words))
	if len(split) == 0 {
		return "", nil, errNoWords
	}
	if c.knownKind(slug) != KindRestaurant {
		items, err := c.shopSearch(send, token, slug, words, at)
		if err == nil {
			return KindShop, nameFirst(items, split), nil
		}
		// Shop search knows no restaurant.
		if !isNoShop(err) || c.knownKind(slug) == KindShop {
			return "", nil, err
		}
	}
	dishes, err := menu(send)
	if err != nil {
		return "", nil, err
	}
	return KindRestaurant, matching(dishes, split), nil
}

// StoreKind says whether a store is a shop or a restaurant, asking Yandex only the first time.
func (c *Client) StoreKind(ctx context.Context, token, slug string, at Point) (Kind, error) {
	return c.storeKind(c.operation(ctx), token, slug, at, c.menuOnce(token, slug, at))
}

func (c *Client) storeKind(send sender, token, slug string, at Point, menu menuReader) (Kind, error) {
	if k := c.knownKind(slug); k != "" {
		return k, nil
	}
	k, _, err := c.searchStore(send, token, slug, "a", at, menu)
	return k, err
}

// ItemsByID gives the items with those ids in one store, in the order asked, leaving out those it
// does not find. A restaurant's come from today's menu. Yandex gives no shop product by its id, so a
// shop's are those that an answer has listed within the last hour, as it showed them.
func (c *Client) ItemsByID(ctx context.Context, token, slug string, ids []string, at Point) ([]Item, error) {
	if err := checkStore(slug); err != nil {
		return nil, err
	}
	send, menu := c.operation(ctx), c.menuOnce(token, slug, at)
	kind, err := c.storeKind(send, token, slug, at, menu)
	if err != nil {
		return nil, err
	}
	byID := map[string]Item{}
	if kind == KindRestaurant {
		dishes, err := menu(send)
		if err != nil {
			return nil, err
		}
		for _, d := range dishes {
			byID[d.ID] = d.Item
		}
	} else {
		for _, id := range ids {
			if it, ok := c.seenItem(slug, id); ok {
				byID[id] = it
			}
		}
	}
	var out []Item
	for _, id := range ids {
		if it, ok := byID[id]; ok {
			out = append(out, it)
		}
	}
	return out, nil
}
