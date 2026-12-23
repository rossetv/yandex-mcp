package devyandex

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

func init() {
	routes["POST /eats/v1/layout-constructor/v1/layout"] = (*Server).layout
	routes["POST /eats/v1/full-text-search/v1/search"] = (*Server).search
	routes["POST /eats/v1/retail-catalog/v1/shop"] = (*Server).shopPage
	routes["POST /api/v1/menu/search"] = (*Server).menuSearch
	routes["GET /api/v2/menu/retrieve/{slug}"] = (*Server).menu
}

// reach is how far, in kilometres, a place delivers.
const reach = 15

type point struct {
	Lat float64 `json:"latitude"`
	Lon float64 `json:"longitude"`
}

func (p point) kmTo(pl *place) float64 {
	return math.Hypot((p.Lat-pl.lat)*111, (p.Lon-pl.lon)*111*math.Cos(p.Lat*math.Pi/180))
}

func (s *Server) near(at point, shopsOnly bool) []*place {
	var out []*place
	for _, p := range s.places {
		if at.kmTo(p) <= reach && (!shopsOnly || p.business != restaurant) {
			out = append(out, p)
		}
	}
	return out
}

func badRequest(field, words string) (int, any) {
	return http.StatusBadRequest, map[string]any{
		"domain": "UserData", "code": 5, "err": "Invalid format", "errors": map[string][]string{field: {words}},
	}
}

func currency() map[string]any { return map[string]any{"code": "KZT", "sign": "₸"} }

const deliveryText = "35 – 45 min"

func (s *Server) layout(c *call) (int, any) {
	var in struct {
		Location *point `json:"location"`
		View     struct {
			Slug string `json:"slug"`
		} `json:"view"`
	}
	if !c.decode(&in) || in.Location == nil {
		return badRequest("location", "required")
	}
	shops := in.View.Slug == "shops"
	cards := []any{}
	for _, p := range s.near(*in.Location, shops) {
		cards = append(cards, map[string]any{"item": map[string]any{
			"slug": p.slug, "name": p.name,
			"brand":        map[string]any{"slug": p.brand, "name": p.name, "business": p.business},
			"availability": map[string]any{"is_available": !p.closed},
			"media":        map[string]any{"photos": []any{map[string]any{"uri": placePicture(p)}}},
			"data":         map[string]any{"features": map[string]any{"delivery": map[string]any{"text": deliveryText}}},
		}})
	}
	kind := "places_v2_lists"
	if shops {
		kind = "places_multiline"
	}
	return http.StatusOK, map[string]any{
		"layout":   []any{map[string]any{"id": "1", "type": kind, "payload": map[string]any{}}},
		"data":     map[string]any{kind: []any{map[string]any{"id": "1", "template_name": kind, "payload": map[string]any{"places": cards}}}},
		"currency": currency(),
	}
}

func matches(text string, names ...string) bool {
	text = strings.ToLower(strings.TrimSpace(text))
	return text != "" && slices.ContainsFunc(names, func(n string) bool { return strings.Contains(strings.ToLower(n), text) })
}

// found is the items of p that text names, in the order of the catalogue.
func found(p *place, text string) []*item {
	var out []*item
	for _, it := range p.items {
		if matches(text, it.name, it.desc) {
			out = append(out, it)
		}
	}
	return out
}

func (p *place) webLink() string {
	if p.business == restaurant {
		return "/r/" + p.brand + "?placeSlug=" + p.slug
	}
	return "/retail/" + p.brand + "?placeSlug=" + p.slug
}

func (s *Server) search(c *call) (int, any) {
	var in struct {
		Text     string `json:"text"`
		Location *point `json:"location"`
		View     struct {
			Slug string `json:"slug"`
		} `json:"view"`
	}
	if !c.decode(&in) || in.Location == nil {
		return badRequest("location", "required")
	}
	places := []any{}
	for _, p := range s.near(*in.Location, in.View.Slug == "shops") {
		items := found(p, in.Text)
		if len(items) == 0 && !matches(in.Text, p.name) {
			continue
		}
		five := []any{}
		for _, it := range items[:min(len(items), 5)] {
			gallery := []any{}
			if it.picture != "" {
				gallery = append(gallery, map[string]any{"url": it.picture})
			}
			shown := map[string]any{
				"id": it.num, "public_id": it.public, "title": it.name, "price": fmt.Sprintf("%d ₸", it.now()),
				"decimal_price": strconv.Itoa(it.now()), "weight": it.size, "adult": it.adult,
				"slug": fmt.Sprintf("item-%d", it.num), "gallery": gallery, "shipping_type": "delivery",
			}
			if it.soldOut {
				shown["in_stock"] = 0
			} else if it.stock >= 0 {
				shown["in_stock"] = it.stock
			}
			five = append(five, shown)
		}
		// The search calls a store that only delivers later available too.
		from, to, delivery := "", s.closing().Format(time.RFC3339), deliveryText
		if p.closed {
			opens := s.opening()
			from, to, delivery = opens.Format(time.RFC3339), "", "Tomorrow 09:00"
		}
		places = append(places, map[string]any{
			"slug": p.slug, "title": p.name, "brand": map[string]any{"slug": p.brand}, "business": p.business, "available": true,
			"picture": map[string]any{"url": placePicture(p)}, "tags": []string{}, "price_category": "₸₸",
			"delivery": map[string]any{"text": delivery}, "available_from": from, "available_to": to,
			"lower_meta": []any{
				metaLine(delivery, ""), metaLine("4.7 (200)", "asset://rating_star"),
			}, "chips": []any{},
			"link":  map[string]any{"app": "eda.yandex://shop/" + p.slug, "web": p.webLink()},
			"items": five,
		})
	}
	return http.StatusOK, map[string]any{
		"header":   map[string]any{"text": fmt.Sprintf("%d results found", len(places))},
		"blocks":   []any{map[string]any{"type": "filters", "payload": []any{}}, map[string]any{"type": "places", "payload": places}},
		"currency": currency(),
	}
}

// metaLine is one of the facts under a found store's name; only the rating has the star.
func metaLine(text, icon string) map[string]any {
	payload := map[string]any{"text": map[string]any{"value": text}}
	if icon != "" {
		payload["icon"] = map[string]any{"icon": map[string]any{"url": icon}}
	}
	return map[string]any{"type": "info", "payload": payload}
}

// closing is the coming 23:00 by the Server's clock, and opening the coming 09:00.
func (s *Server) closing() time.Time { return s.coming(23) }

func (s *Server) opening() time.Time { return s.coming(9) }

func (s *Server) coming(hour int) time.Time {
	now := s.now()
	t := time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, now.Location())
	if !t.After(now) {
		t = t.AddDate(0, 0, 1)
	}
	return t
}

func notFound() (int, any) { return http.StatusNotFound, map[string]any{"code": "place_not_found"} }

func address(p *place) map[string]any {
	return map[string]any{"short": "Invented Row, 1", "city": cityName, "location": point{p.lat, p.lon}}
}

func (s *Server) shopPage(c *call) (int, any) {
	var in struct {
		Slug     string `json:"slug"`
		Location struct {
			Lat float64 `json:"lat"`
			Lon float64 `json:"lon"`
		} `json:"location"`
	}
	if !c.decode(&in) {
		return badRequest("slug", "required")
	}
	p := s.place(in.Slug)
	if p == nil || p.business == restaurant {
		return notFound()
	}
	cur := currency()
	cur["template"], cur["text"] = "$VALUE$ $SIGN$$", "₸"
	thresholds := []any{
		map[string]any{"order_price": map[string]any{"min": 0, "max": freeDeliveryFrom}, "delivery_cost": p.deliveryFee, "name": "Delivery"},
		map[string]any{"order_price": map[string]any{"min": freeDeliveryFrom}, "delivery_cost": 0, "name": "Free delivery"},
	}
	return http.StatusOK, map[string]any{"found_shop": map[string]any{
		"shop": map[string]any{
			"name": p.name, "slug": p.slug, "brand": map[string]any{"name": p.name, "slug": p.brand}, "address": address(p), "currency": cur,
			"service_fee":         map[string]any{"title": "Service fee", "amount": "from " + strconv.Itoa(serviceFee), "description": "Less on a larger order"},
			"delivery_thresholds": thresholds,
			"constraints": map[string]any{"maximum_order_price": map[string]any{"value": 100000},
				"maximum_order_weight": map[string]any{"value": 30000}},
			"rating": map[string]any{"rating": 4.7}, "department": false,
			"distance": math.Round(point{in.Location.Lat, in.Location.Lon}.kmTo(p)*10) / 10,
		},
		"availability": map[string]any{"enabled": !p.closed, "delivery": map[string]any{
			"asap": !p.closed, "preorder": false, "schedule": []any{}, "time_available_to": s.closing().Format(time.RFC3339),
		}},
		"delivery": map[string]any{"text": deliveryText, "courier_type": "pedestrian"},
	}}
}

// optional is a discounted price as the answers carry it: null when there is none.
func optional(it *item) (number, decimal any) {
	if it.promo == 0 {
		return nil, nil
	}
	return it.promo, fmt.Sprintf("%d.00", it.promo)
}

func weightData(it *item) map[string]any {
	return map[string]any{"price_per_kg": strconv.Itoa(it.perKg), "quantim_value_g": it.step}
}

func (s *Server) menuSearch(c *call) (int, any) {
	var in struct {
		Slug string `json:"place_slug"`
		Text string `json:"text"`
	}
	if !c.decode(&in) {
		return badRequest("place_slug", "required")
	}
	p := s.place(in.Slug)
	if p == nil || p.business == restaurant {
		return notFound()
	}
	products, ids, byName := []any{}, map[string][]string{}, []string{}
	for _, it := range found(p, in.Text) {
		promo, decimalPromo := optional(it)
		uid := fmt.Sprintf("uid-%d", it.num)
		product := map[string]any{
			"uid": uid, "public_id": it.public, "name": it.name, "slug": fmt.Sprintf("item-%d", it.num), "description": it.desc,
			"available": it.available(), "inStock": it.stock, "price": it.price, "decimalPrice": fmt.Sprintf("%d.00", it.price),
			"promoPrice": promo, "decimalPromoPrice": decimalPromo, "promoTypes": []any{}, "optionGroups": []any{},
			"weight": it.size, "adult": it.adult, "shippingType": "delivery", "rating": map[string]any{"text": "90% (10)"},
		}
		if it.soldOut {
			product["inStock"] = 0
		}
		if it.picture != "" {
			product["picture"] = map[string]any{"url": it.picture, "scale": "aspect_fit"}
		}
		if it.step != 0 {
			product["weight_data"] = weightData(it)
		}
		products = append(products, product)
		if ids[it.category] == nil {
			byName = append(byName, it.category)
		}
		ids[it.category] = append(ids[it.category], uid)
	}
	categories := []any{}
	for i, name := range byName {
		categories = append(categories, map[string]any{"id": i + 1, "title": name, "products_ids": ids[name]})
	}
	return http.StatusOK, map[string]any{
		"blocks": []any{map[string]any{"type": "categories_products", "payload": map[string]any{
			"products": products, "categories": categories, "filters": []any{},
		}}},
		"currency": currency(), "sorts": []any{},
	}
}

func (s *Server) menu(c *call) (int, any) {
	p := s.place(c.r.PathValue("slug"))
	if p == nil || p.business != restaurant {
		return http.StatusNotFound, []any{}
	}
	var order []string
	byCategory := map[string][]any{}
	for _, it := range p.items {
		promo, decimalPromo := optional(it)
		groups := []any{}
		for _, g := range it.groups {
			options := []any{}
			for _, o := range g.options {
				if !o.soldOut {
					options = append(options, map[string]any{
						"id": o.id, "name": o.name, "price": o.price, "decimalPrice": strconv.Itoa(o.price), "multiplier": o.max,
					})
				}
			}
			group := map[string]any{"id": g.id, "name": g.name, "required": g.required, "options": options}
			if g.min != 0 || g.max != 0 {
				group["minSelected"], group["maxSelected"] = g.min, g.max
			}
			groups = append(groups, group)
		}
		dish := map[string]any{
			"id": it.num, "publicId": it.public, "name": it.name, "description": it.desc, "available": it.available(), "inStock": nil,
			"price": it.price, "decimalPrice": strconv.Itoa(it.price), "promoPrice": promo, "decimalPromoPrice": decimalPromo,
			"optionsGroups": groups, "weight": it.size, "measure": map[string]any{"value": "350", "measure_unit": "g"}, "adult": it.adult,
		}
		if it.picture != "" {
			dish["picture"] = map[string]any{"uri": it.picture}
		}
		if byCategory[it.category] == nil {
			order = append(order, it.category)
		}
		byCategory[it.category] = append(byCategory[it.category], dish)
	}
	categories := []any{}
	for i, name := range order {
		categories = append(categories, map[string]any{"id": i + 1, "name": name, "items": byCategory[name]})
	}
	return http.StatusOK, map[string]any{"payload": map[string]any{"categories": categories}}
}
