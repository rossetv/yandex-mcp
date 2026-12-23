package yandex

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	pathLayout     = "/eats/v1/layout-constructor/v1/layout"
	pathTextSearch = "/eats/v1/full-text-search/v1/search"
	pathShopPage   = "/eats/v1/retail-catalog/v1/shop"

	// A size the picture servers are known to serve, large enough to look at.
	pictureSide = "600"

	seenFor = time.Hour
	seenMax = 4000
)

var errNoWords = errors.New("yandex: there are no words to search for")

// StoreMatch is a store a search found, with the few of its items that Yandex shows with it.
type StoreMatch struct {
	Store
	Items []Item `json:"items,omitempty"`
}

// ShopPage is what a shop's own page says of its fees.
type ShopPage struct {
	Name string `json:"name"`
	// ServiceFee and ServiceFeeNote are Yandex's words, such as "from 99".
	ServiceFee     string      `json:"service_fee,omitempty"`
	ServiceFeeNote string      `json:"service_fee_note,omitempty"`
	Thresholds     []Threshold `json:"delivery_thresholds,omitempty"`
}

// Threshold is what delivery costs for an order of From up to To; a nil To has no upper end.
type Threshold struct {
	From         Money  `json:"from"`
	To           *Money `json:"to,omitempty"`
	DeliveryCost Money  `json:"delivery_cost"`
}

// storeMemory is what the client has learnt of stores: which kind each is, and the shop products that
// answers have listed, since no call gives a product by its id.
type storeMemory struct {
	mu    sync.Mutex
	kinds map[string]Kind
	seen  map[seenKey]seenItem
	// pages is each listed store's page, and orders the store of each order made or found waiting.
	pages, orders map[string]string
}

type seenKey struct{ slug, id string }

type seenItem struct {
	item Item
	at   time.Time
	own  bool // shown by the store's own search
}

// storeZones are the time zones of the countries, by host. None of them moves its clocks.
var storeZones = map[string]*time.Location{
	"eda.yandex.kz":   time.FixedZone("Asia/Almaty", 5*60*60),
	"eda.yandex.ru":   time.FixedZone("Europe/Moscow", 3*60*60),
	"eda.yandex.by":   time.FixedZone("Europe/Minsk", 3*60*60),
	"eda.yandex.kg":   time.FixedZone("Asia/Bishkek", 6*60*60),
	"eda.yandex.uz":   time.FixedZone("Asia/Tashkent", 5*60*60),
	"eats.yandex.com": time.FixedZone("Asia/Yerevan", 4*60*60),
	// The made-up Yandex's, which dates in Almaty's time.
	"eda.yandex.invalid": time.FixedZone("Asia/Almaty", 5*60*60),
}

// StoreZone is the time zone of the stores at host, nil where it is not known.
func StoreZone(host string) *time.Location { return storeZones[host] }

func (c *Client) rememberKind(slug string, k Kind) {
	c.stores.mu.Lock()
	defer c.stores.mu.Unlock()
	if c.stores.kinds == nil {
		c.stores.kinds = map[string]Kind{}
	}
	c.stores.kinds[slug] = k
}

func (c *Client) knownKind(slug string) Kind {
	c.stores.mu.Lock()
	defer c.stores.mu.Unlock()
	return c.stores.kinds[slug]
}

func (c *Client) rememberPage(slug, page string) {
	c.stores.mu.Lock()
	defer c.stores.mu.Unlock()
	if c.stores.pages == nil {
		c.stores.pages = map[string]string{}
	}
	c.stores.pages[slug] = page
}

func (c *Client) rememberOrder(orderNr, slug string) {
	if CheckSlug(slug) != nil {
		return
	}
	c.stores.mu.Lock()
	defer c.stores.mu.Unlock()
	if c.stores.orders == nil || len(c.stores.orders) >= seenMax {
		c.stores.orders = map[string]string{}
	}
	c.stores.orders[orderNr] = slug
}

// page is the path of the page the site would make the call from. It is built of checked ids only.
func (c *Client) page(r request) string {
	c.stores.mu.Lock()
	defer c.stores.mu.Unlock()
	slug := r.Checkout
	if r.Order != "" {
		slug = c.stores.orders[r.Order]
	}
	if slug != "" && CheckSlug(slug) == nil {
		return "/checkout?placeSlug=" + slug
	}
	return cmp.Or(c.stores.pages[r.Store], "/")
}

// RememberShown keeps the shop products that an answer listed, for ItemsByID. own says they are from
// the store's own search, which says more of an item than the one across stores, so only it replaces
// what is kept.
func (c *Client) RememberShown(slug string, items []Item, own bool) {
	c.stores.mu.Lock()
	defer c.stores.mu.Unlock()
	if c.stores.seen == nil {
		c.stores.seen = map[seenKey]seenItem{}
	}
	for _, it := range items {
		k := seenKey{slug, it.ID}
		if old, ok := c.stores.seen[k]; ok && !own && old.own && c.now().Sub(old.at) < seenFor {
			continue
		}
		c.stores.seen[k] = seenItem{it, c.now(), own}
		if len(c.stores.seen) > seenMax {
			c.forgetOldest()
		}
	}
}

// forgetOldest drops the product listed longest ago. The caller holds the lock.
func (c *Client) forgetOldest() {
	var oldest seenKey
	var at time.Time
	for k, s := range c.stores.seen {
		if at.IsZero() || s.at.Before(at) {
			oldest, at = k, s.at
		}
	}
	delete(c.stores.seen, oldest)
}

func (c *Client) seenItem(slug, id string) (Item, bool) {
	c.stores.mu.Lock()
	defer c.stores.mu.Unlock()
	s, ok := c.stores.seen[seenKey{slug, id}]
	return s.item, ok && c.now().Sub(s.at) < seenFor
}

// looseNumber is a number that Yandex writes as a number or as a text. Anything else reads as "",
// so that one odd field does not fail a whole answer.
type looseNumber string

func (n *looseNumber) UnmarshalJSON(b []byte) error {
	s := string(b)
	if len(b) > 0 && b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
	}
	if _, err := strconv.ParseFloat(s, 64); err != nil {
		s = ""
	}
	*n = looseNumber(s)
	return nil
}

// eachOf reads every element that has the shape of T and passes over the others.
func eachOf[T any](raws []json.RawMessage, f func(T)) {
	for _, raw := range raws {
		var v T
		if string(raw) != "null" && json.Unmarshal(raw, &v) == nil {
			f(v)
		}
	}
}

// currencyOf is the currency an answer names, else the one of the country the client's host serves:
// a restaurant's menu names none.
func (c *Client) currencyOf(named string) string {
	if _, ok := CurrencyExponent(named); ok {
		return named
	}
	return StoreCurrency(strings.TrimPrefix(c.site, "https://"))
}

// StoreCurrency is the currency of the stores at host, KZT where it is not known.
func StoreCurrency(host string) string {
	switch host {
	case "eda.yandex.ru":
		return "RUB"
	case "eda.yandex.by":
		return "BYN"
	case "eda.yandex.kg":
		return "KGS"
	case "eda.yandex.uz":
		return "UZS"
	case "eats.yandex.com":
		return "AMD"
	}
	return "KZT"
}

// pictureURL makes the address of a picture out of what an answer holds, or "" for what is not one.
func pictureURL(s string) string {
	templated := strings.Contains(s, "{w}x{h}")
	s = strings.ReplaceAll(s, "{w}x{h}", pictureSide+"x"+pictureSide)
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") {
		if !templated {
			return ""
		}
		s = "https://eda.yandex" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host != "eda.yandex" && u.Host != "avatars.mds.yandex.net" {
		return ""
	}
	// The original can be very large.
	if base, ok := strings.CutSuffix(u.Path, "/orig"); ok && u.Host == "avatars.mds.yandex.net" {
		u.Path, u.RawPath = base+"/"+pictureSide+"x"+pictureSide, ""
	}
	return u.String()
}

func isLavka(slug, business string) bool {
	return business == "store" || strings.HasPrefix(strings.ToLower(slug), "lavka")
}

// checkStore refuses what must not reach a request as a store.
func checkStore(slug string) error {
	if isLavka(slug, "") {
		return ErrInvalidID
	}
	return CheckSlug(slug)
}

// newStore makes a store of what a list says of one, and reports false for one to leave out.
func (c *Client) newStore(slug, name, brand, business string) (Store, bool) {
	k := Kind(business)
	if name == "" || isLavka(slug, business) || CheckSlug(slug) != nil || k != KindShop && k != KindRestaurant {
		return Store{}, false
	}
	s := Store{Slug: slug, Name: name, Kind: k, Brand: brand}
	if CheckSlug(brand) == nil {
		section := "/retail/"
		if k == KindRestaurant {
			section = "/r/"
		}
		page := section + brand + "?placeSlug=" + slug
		s.Link = c.site + page
		c.rememberPage(slug, page)
	}
	c.rememberKind(slug, k)
	return s, true
}

type geo struct {
	Lat float64 `json:"latitude"`
	Lon float64 `json:"longitude"`
}

// NearbyStores lists the stores that deliver to at: those of one kind, or of both when kind is "".
// Shops come from the site's shops list, which is larger than what its front page shows.
func (c *Client) NearbyStores(ctx context.Context, token string, at Point, kind Kind) ([]Store, error) {
	body := map[string]any{"location": geo(at), "order_mode": "default"}
	if kind == KindShop {
		body = map[string]any{"location": geo(at),
			"view": map[string]string{"type": "collection", "slug": "shops"}}
	}
	var out struct {
		Layout []json.RawMessage          `json:"layout"`
		Data   map[string]json.RawMessage `json:"data"`
	}
	r := request{Method: http.MethodPost, Path: pathLayout, Token: token, At: &at, Large: true, Body: body}
	if err := c.operation(ctx)(r, &out); err != nil {
		return nil, err
	}
	if out.Data == nil {
		return nil, &shapeError{}
	}
	type card struct {
		Slug  string `json:"slug"`
		Name  string `json:"name"`
		Brand struct {
			Slug     string `json:"slug"`
			Business string `json:"business"`
		} `json:"brand"`
		Availability struct {
			Open *bool `json:"is_available"`
		} `json:"availability"`
		Data struct {
			Features struct {
				Delivery struct {
					Text string `json:"text"`
				} `json:"delivery"`
			} `json:"features"`
		} `json:"data"`
	}
	var stores []Store
	listed := map[string]int{}
	add := func(p card) {
		s, ok := c.newStore(p.Slug, p.Name, p.Brand.Slug, p.Brand.Business)
		if !ok || kind != "" && s.Kind != kind {
			return
		}
		s.Open, s.DeliveryText = p.Availability.Open, p.Data.Features.Delivery.Text
		// One store is in several of the page's lists, which do not all say as much.
		if i, ok := listed[s.Slug]; ok {
			if stores[i].Open == nil {
				stores[i].Open = s.Open
			}
			return
		}
		listed[s.Slug] = len(stores)
		stores = append(stores, s)
	}
	eachOf(inPageOrder(out.Layout, out.Data), func(w struct {
		Payload struct {
			Places []json.RawMessage `json:"places"`
		} `json:"payload"`
	}) {
		// A place is the element itself or its "item".
		eachOf(w.Payload.Places, func(p struct {
			card
			Item *card `json:"item"`
		}) {
			if p.Item != nil {
				add(*p.Item)
			} else {
				add(p.card)
			}
		})
	})
	return stores, nil
}

// inPageOrder gives a page's widgets as its layout lists them, then any it does not list.
func inPageOrder(layout []json.RawMessage, data map[string]json.RawMessage) []json.RawMessage {
	type ref struct{ kind, id string }
	widgets := map[ref]json.RawMessage{}
	var all []ref
	for _, kind := range slices.Sorted(maps.Keys(data)) {
		var raws []json.RawMessage
		if json.Unmarshal(data[kind], &raws) != nil {
			continue
		}
		for i, raw := range raws {
			var w struct {
				ID json.RawMessage `json:"id"`
			}
			_ = json.Unmarshal(raw, &w)
			k := ref{kind, string(w.ID)}
			// One with no id of its own, or another's, is still listed, after those the layout names.
			if _, taken := widgets[k]; taken || k.id == "" {
				k.id = "#" + strconv.Itoa(i)
			}
			widgets[k] = raw
			all = append(all, k)
		}
	}
	var out []json.RawMessage
	add := func(k ref) {
		if raw, ok := widgets[k]; ok {
			out = append(out, raw)
			delete(widgets, k)
		}
	}
	eachOf(layout, func(l struct {
		ID   json.RawMessage `json:"id"`
		Type string          `json:"type"`
	}) {
		add(ref{l.Type, string(l.ID)})
	})
	for _, k := range all {
		add(k)
	}
	return out
}

// SearchAll asks Yandex's one search across stores for words: stores of one kind, or of both when
// kind is "", by their name or with the items that match. It is what Yandex chose to return.
func (c *Client) SearchAll(ctx context.Context, token, words string, at Point, kind Kind) ([]StoreMatch, error) {
	if strings.TrimSpace(words) == "" {
		return nil, errNoWords
	}
	body := map[string]any{"text": words, "filters": []any{}, "location": geo(at)}
	if kind == KindShop {
		body["view"] = map[string]string{"type": "collection", "slug": "shops"}
	}
	var out struct {
		Blocks []json.RawMessage `json:"blocks"`
		// Read loosely: without it the host's currency serves.
		Currency json.RawMessage `json:"currency"`
	}
	r := request{Method: http.MethodPost, Path: pathTextSearch, Token: token, At: &at, Large: true, Body: body}
	if err := c.operation(ctx)(r, &out); err != nil {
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

	type found struct {
		ID       string      `json:"public_id"`
		DishID   looseNumber `json:"id"`
		Title    string      `json:"title"`
		Price    looseNumber `json:"decimal_price"`
		OldPrice looseNumber `json:"decimal_old_price"`
		Weight   string      `json:"weight"`
		InStock  looseNumber `json:"in_stock"`
		Adult    bool        `json:"adult"`
		Gallery  []struct {
			URL string `json:"url"`
		} `json:"gallery"`
	}
	type place struct {
		Slug  string `json:"slug"`
		Title string `json:"title"`
		Brand struct {
			Slug string `json:"slug"`
		} `json:"brand"`
		Business  string `json:"business"`
		Available *bool  `json:"available"`
		Delivery  struct {
			Text string `json:"text"`
		} `json:"delivery"`
		// Each absent or "" when not given.
		AvailableFrom string            `json:"available_from"`
		AvailableTo   string            `json:"available_to"`
		LowerMeta     []json.RawMessage `json:"lower_meta"`
		Link          struct {
			Web string `json:"web"`
		} `json:"link"`
		Items []json.RawMessage `json:"items"`
	}
	var matches []StoreMatch
	eachOf(out.Blocks, func(b struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}) {
		var places []json.RawMessage
		if b.Type != "places" || json.Unmarshal(b.Payload, &places) != nil {
			return
		}
		eachOf(places, func(p place) {
			s, ok := c.newStore(p.Slug, p.Title, p.Brand.Slug, p.Business)
			if !ok || kind != "" && s.Kind != kind {
				return
			}
			s.Open, s.DeliveryText = p.Available, p.Delivery.Text
			keepToTimes(&s, c.now(), p.AvailableFrom, p.AvailableTo)
			s.Rating = rating(p.LowerMeta)
			if web := p.Link.Web; strings.HasPrefix(web, "/") && !strings.HasPrefix(web, "//") {
				s.Link = c.site + encodeLink(web)
			}
			m := StoreMatch{Store: s}
			eachOf(p.Items, func(f found) {
				id := f.ID
				if s.Kind == KindRestaurant {
					id = string(f.DishID)
				}
				price, err := ParseMoney(f.Price, cur)
				if err != nil || id == "" || f.Title == "" {
					return
				}
				it := Item{ID: id, Name: f.Title, Price: price, Size: f.Weight, Adult: f.Adult, InStock: count(f.InStock)}
				if old, err := ParseMoney(f.OldPrice, cur); err == nil && old.Amount > price.Amount {
					it.OldPrice = &old
				}
				for _, g := range f.Gallery {
					if it.ImageURL = pictureURL(g.URL); it.ImageURL != "" {
						break
					}
				}
				m.Items = append(m.Items, it)
			})
			matches = append(matches, m)
		})
	})
	return matches, nil
}

// keepToTimes: Yandex calls a store available also when it only delivers later, or has just stopped.
func keepToTimes(s *Store, now time.Time, from, to string) {
	opens, errFrom := time.Parse(time.RFC3339, from)
	closes, errTo := time.Parse(time.RFC3339, to)
	later := errFrom == nil && opens.After(now)
	over := errTo == nil && closes.Before(now)
	if later {
		s.OpensAt = from
	}
	if !over {
		s.ClosesAt = to
	}
	if s.Open != nil && (later || over) {
		closed := false
		s.Open = &closed
	}
}

// rating is the line with the star among the facts under a store's name: the others are its delivery time and such.
func rating(meta []json.RawMessage) string {
	found := ""
	eachOf(meta, func(m struct {
		Payload struct {
			Icon struct {
				Icon struct {
					URL string `json:"url"`
				} `json:"icon"`
			} `json:"icon"`
			Text struct {
				Value string `json:"value"`
			} `json:"text"`
		} `json:"payload"`
	}) {
		if m.Payload.Icon.Icon.URL == "asset://rating_star" {
			found = m.Payload.Text.Value
		}
	})
	return found
}

// encodeLink encodes the bytes a link cannot hold, such as Cyrillic, and leaves the rest as Yandex wrote
// it: what is already encoded, and what parts the address, mean the same page.
func encodeLink(s string) string {
	var out strings.Builder
	for _, b := range []byte(s) {
		if b <= ' ' || b >= 0x7f || strings.IndexByte("\"<>\\^`{|}", b) >= 0 {
			fmt.Fprintf(&out, "%%%02X", b)
		} else {
			out.WriteByte(b)
		}
	}
	return out.String()
}

// ShopPage reads the fees a shop's own page names.
func (c *Client) ShopPage(ctx context.Context, token, slug string, at Point) (ShopPage, error) {
	if err := checkStore(slug); err != nil {
		return ShopPage{}, err
	}
	var out struct {
		Found struct {
			Shop *struct {
				Name     string `json:"name"`
				Currency struct {
					Code string `json:"code"`
				} `json:"currency"`
				ServiceFee struct {
					Amount      string `json:"amount"`
					Description string `json:"description"`
				} `json:"service_fee"`
				Thresholds []json.RawMessage `json:"delivery_thresholds"`
			} `json:"shop"`
		} `json:"found_shop"`
	}
	r := request{Method: http.MethodPost, Path: pathShopPage, Token: token, At: &at, Store: slug, Body: map[string]any{
		"slug": slug, "location": map[string]float64{"lat": at.Lat, "lon": at.Lon},
		"shipping_types": []string{"delivery"}, "ecombo_subscribed": false,
	}}
	if err := c.operation(ctx)(r, &out); err != nil {
		return ShopPage{}, err
	}
	shop := out.Found.Shop
	if shop == nil {
		return ShopPage{}, &shapeError{}
	}
	page := ShopPage{Name: shop.Name, ServiceFee: shop.ServiceFee.Amount, ServiceFeeNote: shop.ServiceFee.Description}
	cur := c.currencyOf(shop.Currency.Code)
	eachOf(shop.Thresholds, func(t struct {
		OrderPrice struct {
			Min looseNumber `json:"min"`
			Max looseNumber `json:"max"`
		} `json:"order_price"`
		Cost looseNumber `json:"delivery_cost"`
	}) {
		from, errFrom := ParseMoney(t.OrderPrice.Min, cur)
		cost, errCost := ParseMoney(t.Cost, cur)
		if errFrom != nil || errCost != nil {
			return
		}
		th := Threshold{From: from, DeliveryCost: cost}
		if to, err := ParseMoney(t.OrderPrice.Max, cur); err == nil {
			th.To = &to
		}
		page.Thresholds = append(page.Thresholds, th)
	})
	return page, nil
}
