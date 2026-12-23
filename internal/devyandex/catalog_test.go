package devyandex

import (
	"net/http"
	"slices"
	"testing"
)

const nearCity = `"location":{"latitude":51.1283,"longitude":71.4305}`

func TestShopSearchAnswersNotFoundForARestaurant(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	var out struct {
		Code string `json:"code"`
	}
	got := v.call("POST", "/api/v1/menu/search", `{"place_slug":"paper_lantern_north","text":"tea"}`, &out)
	if got != http.StatusNotFound || out.Code != "place_not_found" {
		t.Errorf("answer %d %q", got, out.Code)
	}
}

func TestASearchAcrossShopsPricesTheSameGoodsAndLeavesOutRestaurantsAndFarPlaces(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	var out struct {
		Blocks []struct {
			Type    string `json:"type"`
			Payload []struct {
				Slug  string `json:"slug"`
				Items []struct {
					Price string `json:"decimal_price"`
				} `json:"items"`
			} `json:"payload"`
		} `json:"blocks"`
	}
	slugs := func(body string) (found []string) {
		if got := v.call("POST", "/eats/v1/full-text-search/v1/search", body, &out); got != 200 {
			t.Fatalf("search = %d", got)
		}
		for _, p := range out.Blocks[1].Payload {
			found = append(found, p.Slug)
		}
		return found
	}
	milk := slugs(`{"text":"milk","view":{"type":"collection","slug":"shops"},` + nearCity + `}`)
	if !slices.Equal(milk, []string{"green_crate", "blue_door", "lavka_dev"}) {
		t.Errorf("milk at %v", milk)
	}
	if a, b := out.Blocks[1].Payload[0].Items[0].Price, out.Blocks[1].Payload[1].Items[0].Price; a == b {
		t.Errorf("same price %q", a)
	}
	// Restaurants have tea too.
	tea := slugs(`{"text":"tea","view":{"type":"collection","slug":"shops"},` + nearCity + `}`)
	if !slices.Equal(tea, []string{"green_crate"}) {
		t.Errorf("tea in shops at %v", tea)
	}
	if lamb := slugs(`{"text":"lamb skewer",` + nearCity + `}`); len(lamb) != 0 {
		t.Errorf("a far place was found: %v", lamb)
	}
}

func TestShopSearchReturnsEveryMatch(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	var out struct {
		Blocks []struct {
			Payload struct {
				Products []struct{} `json:"products"`
			} `json:"payload"`
		} `json:"blocks"`
	}
	v.call("POST", "/api/v1/menu/search", `{"place_slug":"green_crate","text":"tea"}`, &out)
	if n := len(out.Blocks[0].Payload.Products); n <= 500 {
		t.Errorf("%d products", n)
	}
}

func TestTheLargeMenuIsOverAMegabyte(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	status, out, _ := v.send("GET", "/api/v2/menu/retrieve/endless_table", "", "")
	if status != 200 || len(out) <= 1<<20 {
		t.Errorf("answer %d of %d bytes", status, len(out))
	}
}

type menuAnswer struct {
	Payload struct {
		Categories []struct {
			Items []struct {
				ID     int64 `json:"id"`
				Groups []struct {
					Options []struct {
						ID int64 `json:"id"`
					} `json:"options"`
				} `json:"optionsGroups"`
			} `json:"items"`
		} `json:"categories"`
	} `json:"payload"`
}

func TestASoldOutOptionLeavesTheMenu(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	has := func() (found bool) {
		var m menuAnswer
		v.call("GET", "/api/v2/menu/retrieve/paper_lantern_north", "", &m)
		for _, c := range m.Payload.Categories {
			for _, d := range c.Items {
				for _, g := range d.Groups {
					for _, o := range g.Options {
						found = found || d.ID == 1002 && o.ID == 1212
					}
				}
			}
		}
		return found
	}
	before := has()
	s.SellOutOption("paper_lantern_north", "1002", 1212)
	if !before || has() {
		t.Errorf("on the menu before = %v, after = %v", before, has())
	}
}
