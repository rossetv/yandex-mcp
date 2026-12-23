package devyandex

import (
	"fmt"
	"strconv"
	"strings"
)

// The made-up city the server answers from. Nothing here exists. Money is whole tenge.
const (
	cityName         = "Samplegrad"
	cityLat, cityLon = 51.1283, 71.4305
)

type person struct {
	uid, name string
	addresses []map[string]any
}

func newPeople() map[string]*person {
	address := func(id, uid, kind, street, house string, lat, lon float64) map[string]any {
		full := cityName + ", " + street + ", " + house
		return map[string]any{
			"id": id, "user_id": uid, "type": map[string]any{"id": kind, "name": kind}, "country": "Kazakhstan", "city": cityName,
			"street": street, "house": house, "entrance": "1", "floor": "3", "office": "12", "comment": "",
			"location": map[string]any{"latitude": lat, "longitude": lon}, "reliable": true,
			"full_text": full, "short_text": street + ", " + house, "uri": "ymapsbm1://geo?dev=" + id,
			"version": "1", "updated_at": "2026-01-01T00:00:00Z", "title": kind,
		}
	}
	return map[string]*person{
		SessionA: {uid: UserA, name: "Ada Example", addresses: []map[string]any{
			address("101", UserA, "home", "Paper Kite Street", "4", cityLat, cityLon),
			address("102", UserA, "work", "Copper Spoon Avenue", "17", 51.1411, 71.4202),
		}},
		SessionB: {uid: UserB, name: "Bo Placeholder", addresses: []map[string]any{
			address("201", UserB, "home", "Glass Marble Lane", "9", 51.1190, 71.4488),
		}},
	}
}

// The kinds of place, as brand.business carries them. A store is Lavka, a separate service.
const (
	restaurant = "restaurant"
	shop       = "shop"
	lavka      = "store"
)

type place struct {
	slug, name, brand, business string
	lat, lon                    float64
	closed                      bool
	deliveryFee, minOrder       int
	items                       []*item
}

type item struct {
	num                    int64 // a restaurant dish is added to a cart by this
	public                 string
	name, desc, category   string
	price, promo           int    // promo is 0 when not discounted
	stock                  int    // -1 when not counted
	soldOut, adult, papers bool   // papers: the buyer's document is checked
	size, picture          string // picture is empty when there is none
	step, perKg            int    // grams of one step and price of a kilogram, for goods sold by weight
	groups                 []*group
}

type group struct {
	id       int64
	name     string
	required bool
	min, max int // both 0 when the menu gives no limits
	options  []*option
}

type option struct {
	id            int64
	name          string
	price         int
	max           int  // how many of this one option a person may take
	soldOut, gone bool // sold out: listed but refused; gone: not on the menu either
}

func (g *group) option(id int64) *option {
	for _, o := range g.options {
		if o.id == id {
			return o
		}
	}
	return nil
}

// id is what the item goes by in a cart at p: a dish's number, a product's public_id.
func (it *item) id(p *place) string {
	if p.business == restaurant {
		return strconv.FormatInt(it.num, 10)
	}
	return it.public
}

func (it *item) available() bool { return !it.soldOut && it.stock != 0 }

// now is what one of it costs today.
func (it *item) now() int {
	if it.promo != 0 {
		return it.promo
	}
	return it.price
}

func publicID(num int64) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", num) }

func dish(num int64, category, name string, price int, groups ...*group) *item {
	return &item{num: num, public: publicID(num), category: category, name: name, price: price, stock: -1, size: "350 g",
		desc: name + " from a made-up kitchen.", picture: fmt.Sprintf("/images/dev/%d.png", num), groups: groups}
}

func product(num int64, category, name, size string, price int) *item {
	return &item{num: num, public: publicID(num), category: category, name: name, size: size, price: price, stock: 40,
		desc: name + ", " + size + ".", picture: fmt.Sprintf("https://avatars.mds.yandex.net/get-dev/%d/orig", num)}
}

func choose(id int64, name string, required bool, min, max int, options ...*option) *group {
	return &group{id: id, name: name, required: required, min: min, max: max, options: options}
}

func opt(id int64, name string, price int) *option {
	return &option{id: id, name: name, price: price, max: 1}
}

func noodleDishes(base int64) []*item {
	egg := opt(base+321, "Soft egg", 200)
	egg.max = 2
	cashews := opt(base+323, "Cashews", 300)
	cashews.soldOut = true
	chilli := opt(base+411, "Chilli sauce", 0)
	chilli.max = 2

	soup := dish(base+2, "Sets", "Lunch set", 3200,
		choose(base+21, "Soup", true, 1, 1, opt(base+211, "Miso soup", 0), opt(base+212, "Tom yum", 200), opt(base+213, "Pumpkin soup", 0)),
		choose(base+22, "Main", true, 1, 1, opt(base+221, "Chicken noodles", 0), opt(base+222, "Tofu rice", 0), opt(base+223, "Beef noodles", 400)),
		choose(base+23, "Drink", true, 1, 1, opt(base+231, "Green tea", 0), opt(base+232, "Berry lemonade", 0)))
	bowl := dish(base+3, "Bowls", "Build your bowl", 2500,
		choose(base+31, "Sauce", true, 1, 1, opt(base+311, "Soy", 0), opt(base+312, "Peanut", 0)),
		choose(base+32, "Extras", false, 0, 3, egg, opt(base+322, "Nori", 150), cashews),
		choose(base+33, "Sauce", false, 0, 2, opt(base+331, "Extra soy", 100), opt(base+332, "Extra peanut", 100)))
	dumplings := dish(base+4, "Dumplings", "Dumplings with two sauces", 1900,
		choose(base+41, "Choose two sauces", true, 2, 2, chilli))
	ramen := dish(base+5, "Bowls", "Ramen", 2800,
		choose(base+51, "Noodles", true, 1, 1, opt(base+511, "Wheat noodles", 0)),
		choose(base+52, "Cutlery", false, 0, 0, opt(base+521, "Chopsticks", 0), opt(base+522, "Fork", 0)))
	soldOut := dish(base+6, "Dumplings", "Prawn dumplings", 2100)
	soldOut.soldOut = true
	wine := dish(base+7, "Drinks", "Plum wine", 1800)
	wine.adult = true
	return []*item{dish(base+1, "Drinks", "Jasmine tea", 600), soup, bowl, dumplings, ramen, soldOut, wine}
}

// endlessMenu is a menu over 1 MB.
func endlessMenu() []*item {
	filler := strings.Repeat("Slowly simmered, then served with herbs and flatbread. ", 12)
	items := make([]*item, 1500)
	for i := range items {
		it := dish(int64(10000+i), fmt.Sprintf("Page %d", i/100+1), fmt.Sprintf("House dish %d", i+1), 1000+i)
		it.desc = filler
		items[i] = it
	}
	return items
}

func greenCrate() []*item {
	apples := product(5002, "Fruit", "Red apples", "500 g", 450)
	apples.step, apples.perKg, apples.stock = 500, 900, 12
	biscuits := product(5004, "Bakery", "Oat biscuits", "200 g", 890)
	biscuits.promo = 690
	eggs := product(5005, "Dairy", "Eggs", "10 pcs", 1100)
	eggs.stock = 3
	bread := product(5003, "Bakery", "Rye bread", "400 g", 320)
	bread.picture = ""
	crispbread := product(5006, "Bakery", "Rye crispbread", "250 g", 540)
	crispbread.stock = 0
	beer := product(5007, "Drinks", "Lager beer", "0.5 l", 650)
	beer.adult = true
	energy := product(5008, "Drinks", "Energy drink", "0.25 l", 700)
	energy.adult, energy.papers = true, true
	items := []*item{product(5001, "Dairy", "Whole milk", "1 l", 560), apples, bread, biscuits, eggs, crispbread, beer, energy}
	for i := range 620 {
		items = append(items, product(int64(6000+i), "Tea", fmt.Sprintf("Tea blend %d", i+1), "100 g", 700+i))
	}
	return items
}

func newWorld() []*place {
	return []*place{
		{slug: "paper_lantern_north", name: "Paper Lantern Noodles, Kite Street", brand: "paperlantern", business: restaurant,
			lat: 51.1350, lon: 71.4280, deliveryFee: 500, minOrder: 2000, items: noodleDishes(1000)},
		{slug: "paper_lantern_south", name: "Paper Lantern Noodles, Marble Lane", brand: "paperlantern", business: restaurant,
			lat: 51.1150, lon: 71.4400, deliveryFee: 700, minOrder: 2000, items: noodleDishes(2000)},
		{slug: "tin_kettle", name: "Tin Kettle Diner", brand: "tinkettle", business: restaurant, closed: true,
			lat: 51.1300, lon: 71.4350, deliveryFee: 500, items: []*item{dish(3001, "Breakfast", "Porridge", 900)}},
		{slug: "faraway_grill", name: "Faraway Grill", brand: "farawaygrill", business: restaurant,
			lat: 52.3000, lon: 76.9500, deliveryFee: 900, items: []*item{dish(4001, "Grill", "Lamb skewer", 2400)}},
		{slug: "endless_table", name: "Endless Table", brand: "endlesstable", business: restaurant,
			lat: 51.1240, lon: 71.4210, deliveryFee: 600, items: endlessMenu()},
		{slug: "green_crate", name: "Green Crate Market", brand: "greencrate", business: shop,
			lat: 51.1310, lon: 71.4260, deliveryFee: 600, minOrder: 1500, items: greenCrate()},
		{slug: "blue_door", name: "Blue Door Grocery", brand: "bluedoor", business: shop,
			lat: 51.1220, lon: 71.4390, deliveryFee: 450, minOrder: 1000, items: []*item{
				product(7001, "Dairy", "Whole milk", "1 l", 520), product(7002, "Bakery", "Rye bread", "400 g", 360),
				product(7003, "Fruit", "Green apples", "1 kg", 980),
			}},
		{slug: "lavka_dev", name: "Yandex Lavka", brand: "lavka", business: lavka,
			lat: cityLat, lon: cityLon, deliveryFee: 0, items: []*item{product(8001, "Dairy", "Whole milk", "1 l", 480)}},
	}
}
