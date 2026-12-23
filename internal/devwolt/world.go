package devwolt

import (
	"fmt"
	"strings"
)

// The made-up Helsinki world the server answers from. Nothing here exists.
const (
	userID    = "2c1432543ea69e3d9e17e790"
	addressID = "927c76a4ada7c8ed0fa75d89"
	cardID    = "b540271217ffaf7e498eea3899c144bc"

	orderMinimum = 1000 // minor units; a basket below it pays the small order fee
	deliveryFee  = 249
	serviceFee   = 99
	smallFee     = 150
	bagFee       = 10
)

type store struct {
	id, slug, name string
	items          []item
}

type item struct {
	id, name    string
	price       int64
	original    int64 // 0 when not on offer
	unitInfo    string
	stock       int // 0 means out of stock
	maxQty      int
	permille    int
	ageLimit    int
	perKg       int64 // price per kg when sold by weight
	gramsStep   int
	byPiece     bool // bought by the piece, each of gramsStep
	options     []any
	categoryID  string
	description string
}

var stores = []store{
	{id: "8103c4446a50ecfeeda48265", slug: "northside-market", name: "Northside Market", items: []item{
		{id: "975728d07beab410c9a8a69b", name: "Red apples, kg", price: 329, original: 369, stock: 17000, perKg: 329, gramsStep: 100, categoryID: "c8e0a7e12618797ede44eb40"},
		{id: "6b1f0d94c27e83a5f1d9063e", name: "Whole chicken, kg", price: 695, stock: 40, perKg: 695, gramsStep: 900, byPiece: true, categoryID: "d17c5e90a3b8426f9e01c4d2"},
		{id: "38c97565b7f874e87725a726", name: "Apple juice 1 l", price: 249, stock: 0, categoryID: "9365647afa7ab1d9680a9965"},
		{id: "8d3adf81d8bd50a1bfaf646f", name: "Whole milk 1 l", price: 149, original: 169, stock: 120, maxQty: 10, categoryID: "be2d98d442f85c9fb2b4a7f5"},
		{id: "5e7d0e5b5d71701d3c17a4ee", name: "Ruisleipä, 400 g", price: 275, stock: 35, unitInfo: "400 g", categoryID: "44b7680fb359175c3e9fdb24", description: "Tumma ruisleipä."},
		{id: "8d1a791cf21e2e59e70053d3", name: "Build-your-own salad bowl", price: 790, stock: 12, categoryID: "f43fd7be002e16939d4aa280", options: saladOptions()},
	}},
	{id: "415423f56be2c870389b5259", slug: "corner-grocer", name: "Corner Grocer", items: []item{
		{id: "3067f7b51f1016be633e471e", name: "Lager beer 0.5 l can", price: 189, stock: 240, maxQty: 24, permille: 47, ageLimit: 18, categoryID: "9365647afa7ab1d9680a9965"},
		{id: "0f6c1e2b9a8d47c3b5e1a2d4", name: "Sparkling water 0.5 l", price: 99, stock: 300, categoryID: "9365647afa7ab1d9680a9965"},
	}},
}

func saladOptions() []any {
	val := func(id, name string, price int, on, def bool) map[string]any {
		return map[string]any{"id": id, "name": name, "price": price, "enabled": on, "default": def}
	}
	group := func(id, name string, min, max int, vals ...any) map[string]any {
		return map[string]any{"id": id, "name": name, "type": "choice", "values": vals,
			"multi_choice_config": map[string]any{"total_range": map[string]any{"min": min, "max": max}, "relative_range": nil, "collapsed_by_default": false}}
	}
	return []any{
		group("c107a6a8aa2ef309a6548f1e", "Base", 1, 1,
			val("f55218d49072df6c6ccbfb02", "Mixed greens", 0, true, true), val("7c544d067e580a156b71fdfa", "Quinoa", 100, true, false)),
		group("30168b23c6c0d7edf672bad2", "Toppings", 0, 3,
			val("730531f8cf5dc4722acf2c51", "Cherry tomatoes", 50, true, false), val("88c0a6ea5faa3d99797dc521", "Feta", 80, true, false),
			val("adf65d9f888c7c62a338fb3a", "Olives", 60, false, false)),
	}
}

func storeBySlug(slug string) *store {
	for i := range stores {
		if stores[i].slug == slug {
			return &stores[i]
		}
	}
	return nil
}

func storeByID(id string) *store {
	for i := range stores {
		if stores[i].id == id {
			return &stores[i]
		}
	}
	return nil
}

func (s *store) item(id string) *item {
	for i := range s.items {
		if s.items[i].id == id {
			return &s.items[i]
		}
	}
	return nil
}

// matches reports whether every word of q is in the name, ignoring case.
func matches(name, q string) bool {
	name = strings.ToLower(name)
	for _, w := range strings.Fields(strings.ToLower(q)) {
		if !strings.Contains(name, w) {
			return false
		}
	}
	return true
}

func euro(cents int64) string { return fmt.Sprintf("€%d.%02d", cents/100, cents%100) }

func amount(cents int64) map[string]any {
	return map[string]any{"amount": cents, "formatted_amount": euro(cents), "reason": nil}
}

func (s *store) venueJSON() map[string]any {
	return map[string]any{
		"id": s.id, "slug": s.slug, "name": s.name, "address": "Esimerkkikatu 5", "city": "Helsinki",
		"country": "FIN", "currency": "EUR", "delivers": true, "online": true, "product_line": "grocery",
		"estimate": 35, "estimate_range": "30-40", "location": []float64{24.9384, 60.1699},
		"short_description": "Everyday groceries and fresh produce", "price_range": 2,
		"rating": map[string]any{"rating": 4, "score": 8.9, "volume": 0},
		"badges": []any{}, "promotions": []any{}, "tags": []any{},
	}
}

func (i *item) inputType() string {
	if i.byPiece {
		return "number_of_items"
	}
	return "grams"
}

// pieces is the count that a weight of the item carries.
func (i *item) pieces(grams int) int {
	if i.byPiece {
		return grams / i.gramsStep
	}
	return 1
}

func (i *item) json() map[string]any {
	restrictions := []any{}
	if i.ageLimit > 0 {
		restrictions = append(restrictions,
			map[string]any{"type": "delivery_handshake", "age_limit": nil},
			map[string]any{"type": "alcohol", "age_limit": i.ageLimit})
	}
	var disabled any
	if i.stock == 0 {
		disabled = map[string]any{"disabled_reason": "out_of_stock", "text": "Out of stock"}
	}
	var original, unitInfo, weight, maxQty any
	var unitPrice any
	if i.original > 0 {
		original = i.original
	}
	if i.unitInfo != "" {
		unitInfo = i.unitInfo
	}
	if i.maxQty > 0 {
		maxQty = i.maxQty
	}
	if i.perKg > 0 {
		weight = map[string]any{"grams_per_step": i.gramsStep, "input_type": i.inputType(), "price_per_kg": i.perKg, "net_price_per_kg": nil}
		unitPrice = map[string]any{"base": 1, "unit": "kilogram", "price": i.perKg, "original_price": original, "net_price": nil, "original_net_price": nil}
	}
	opts := i.options
	if opts == nil {
		opts = []any{}
	}
	return map[string]any{
		"id": i.id, "name": i.name, "description": i.description, "price": i.price, "original_price": original,
		"alcohol_permille": i.permille, "restrictions": restrictions, "disabled_info": disabled,
		"options": opts, "purchasable_balance": i.stock, "max_quantity_per_purchase": maxQty,
		"min_quantity_per_purchase": nil, "unit_info": unitInfo, "sell_by_weight_config": weight, "unit_price": unitPrice,
		"images":            []any{map[string]any{"url": "https://images.example/items/" + i.id + ".jpeg", "blurhash": "LEHV6nWB2yk8pyo0adR*.7kCMdnj"}},
		"vat_category_code": "standard", "checksum": "ck-" + i.id, "vat_percentage": 14, "vat_percentage_decimal": "14.0", "is_wolt_plus_only": false,
		"product_hierarchy_tags": []string{"PERISHABLE"}, "dietary_preferences": []any{},
		"has_extra_info": false, "net_price": nil, "variant": nil, "tags": []any{},
	}
}

// catalogue is the answer for a set of items: the items and the categories that hold them.
func catalogue(items []*item) map[string]any {
	var cats []any
	byCat := map[string][]string{}
	var order []string
	out := []any{}
	for _, it := range items {
		out = append(out, it.json())
		if _, ok := byCat[it.categoryID]; !ok {
			order = append(order, it.categoryID)
		}
		byCat[it.categoryID] = append(byCat[it.categoryID], it.id)
	}
	for _, c := range order {
		cats = append(cats, map[string]any{"id": c, "item_ids": byCat[c]})
	}
	if cats == nil {
		cats = []any{}
	}
	return map[string]any{"selected_language": "en", "items": out, "categories": cats, "options": []any{}, "variant_groups": []any{}}
}
