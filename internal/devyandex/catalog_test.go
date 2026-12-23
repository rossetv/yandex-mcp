package devyandex

import (
	"bytes"
	"encoding/json"
	"image/png"
	"net/http"
	"regexp"
	"slices"
	"strings"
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

func TestSearchGivesStockAsANumber(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	var out struct {
		Blocks []struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		} `json:"blocks"`
	}
	v.call("POST", "/eats/v1/full-text-search/v1/search",
		`{"text":"eggs",`+nearCity+`}`, &out)
	var places []struct {
		Items []struct {
			Stock int `json:"in_stock"`
		} `json:"items"`
	}
	if err := json.Unmarshal(out.Blocks[1].Payload, &places); err != nil {
		t.Fatal(err)
	}
	if len(places) != 1 || places[0].Items[0].Stock != 3 {
		t.Errorf("places %+v", places)
	}
}

func TestARestaurantPictureIsASizedPathServedHere(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	var out struct {
		Payload struct {
			Categories []struct {
				Items []struct {
					Picture struct {
						URI string `json:"uri"`
					} `json:"picture"`
				} `json:"items"`
			} `json:"categories"`
		} `json:"payload"`
	}
	v.call("GET", "/api/v2/menu/retrieve/"+north, "", &out)
	path := out.Payload.Categories[0].Items[0].Picture.URI
	if !regexp.MustCompile(`^/images/\d+/[0-9a-f]+-\{w\}x\{h\}\.jpeg$`).MatchString(path) {
		t.Fatalf("path %q", path)
	}
	status, body, _ := v.send("GET", strings.Replace(path, "{w}x{h}", "600x600", 1), "", "")
	if _, err := png.Decode(bytes.NewReader(body)); status != 200 || err != nil {
		t.Errorf("picture = %d, %v", status, err)
	}
	if status, _, _ := v.send("GET", strings.Replace(path, "{w}x{h}", "1024x1024", 1), "", ""); status != 404 {
		t.Errorf("a size Yandex has not = %d", status)
	}
}

func TestAShopPictureIsServedAtItsHostsPath(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	status, body, _ := v.send("GET", "/get-dev/5001/600x600", "", "")
	if _, err := png.Decode(bytes.NewReader(body)); status != 200 || err != nil {
		t.Errorf("picture = %d, %v", status, err)
	}
	if status, _, _ := v.send("GET", "/get-dev/5001/1024x1024", "", ""); status != 404 {
		t.Errorf("a size Yandex has not = %d", status)
	}
}

// The real menu has no sold-out choice to show, so none is offered at a price only to be refused.
func TestNoChoiceOnTheMenuIsOneACartRefuses(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	var m menuAnswer
	v.call("GET", "/api/v2/menu/retrieve/paper_lantern_north", "", &m)
	for _, c := range m.Payload.Categories {
		for _, d := range c.Items {
			for _, g := range d.Groups {
				for _, o := range g.Options {
					if d.ID == 1003 && o.ID == 1323 {
						t.Error("the sold-out cashews are on the menu")
					}
				}
			}
		}
	}
}
