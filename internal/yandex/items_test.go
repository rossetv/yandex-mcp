package yandex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const storeCrate = "green_crate"

func TestStoreSearchTellsAShopFromARestaurant(t *testing.T) {
	t.Parallel()
	c, fake := storeFake(t)
	for range 2 {
		for slug, want := range map[string]Kind{storeCrate: KindShop, "paper_lantern_north": KindRestaurant} {
			kind, items, err := c.SearchStore(context.Background(), storeToken, slug, "tea", storeAt)
			if err != nil || kind != want || len(items) == 0 {
				t.Fatalf("%s: %s %d %v", slug, kind, len(items), err)
			}
		}
	}
	// Two of the shop, and one to find out that the other is no shop.
	if n := fake.Count("POST", pathShopSearch); n != 3 {
		t.Errorf("%d shop searches", n)
	}
	if _, _, err := c.SearchStore(context.Background(), storeToken, "no_such_place", "tea", storeAt); err == nil {
		t.Error("an unknown store was searched")
	}
	for _, slug := range []string{"lavka_dev", "../x"} {
		if _, _, err := c.SearchStore(context.Background(), storeToken, slug, "milk", storeAt); !errors.Is(err, ErrInvalidID) {
			t.Errorf("%s: %v", slug, err)
		}
	}
}

func TestStoreSearchGivesEveryMatchInAShop(t *testing.T) {
	t.Parallel()
	c, _ := storeFake(t)
	_, items, err := c.SearchStore(context.Background(), storeToken, storeCrate, "tea blend", storeAt)
	if err != nil || len(items) != 620 {
		t.Fatal(len(items), err)
	}
}

func TestStoreSearchPutsAShopsNameMatchesFirstAndDropsNone(t *testing.T) {
	t.Parallel()
	c := storeAnswers(t, map[string]string{pathShopSearch: `{"blocks":[{"payload":{"products":[
		{"public_id":"a","name":"Porridge","description":"with oat milk","price":1},
		{"public_id":"b","name":"Milk, oat","price":1},
		{"public_id":"c","name":"Kefir","price":1},
		{"public_id":"d","name":"Oat MILK","price":1}]}}]}`})
	_, items, err := c.SearchStore(context.Background(), storeToken, storeCrate, "oat milk", storeAt)
	var ids []string
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	if got := strings.Join(ids, " "); err != nil || got != "b d a c" {
		t.Errorf("%q %v", got, err)
	}
}

func TestStoreItemsOfAShopHaveExactPricesStockAndWeight(t *testing.T) {
	t.Parallel()
	c, _ := storeFake(t)
	item := func(words string) Item {
		t.Helper()
		_, items, err := c.SearchStore(context.Background(), storeToken, storeCrate, words, storeAt)
		if err != nil || len(items) != 1 {
			t.Fatal(words, items, err)
		}
		return items[0]
	}
	oat := item("oat biscuits")
	if oat.Price != (Money{69000, "KZT"}) || oat.OldPrice == nil || *oat.OldPrice != (Money{89000, "KZT"}) || oat.Size != "200 g" ||
		!strings.HasPrefix(oat.ImageURL, "https://avatars.mds.yandex.net/") {
		t.Errorf("%+v", oat)
	}
	apples := item("red apples")
	if apples.OldPrice != nil || apples.Weight == nil || *apples.Weight != (Weight{500, Money{90000, "KZT"}}) || *apples.InStock != 12 {
		t.Errorf("%+v", apples)
	}
	if got := item("crispbread"); got.InStock == nil || *got.InStock != 0 {
		t.Errorf("sold out: %+v", got)
	}
	if !item("lager").Adult || item("oat biscuits").Adult {
		t.Error("adult")
	}
}

func TestStoreMenuIsMatchedInTheNameFirstAndSkipsWhatItCannotRead(t *testing.T) {
	t.Parallel()
	c := storeAnswers(t, map[string]string{menuPrefix + "cafe": `{"payload":{"categories":[null,{"items":[
		{"id":1,"name":"Broth","description":"with RICE noodles","price":100},
		{"id":2,"name":"Noodles","description":"no more","price":100},
		{"id":3,"name":"Rice Noodles","decimalPrice":"250","decimalPromoPrice":"200","inStock":null,"available":false,
		 "weight":"","measure":{"value":"350","measure_unit":"g"},"picture":{"uri":"/images/1/c-{w}x{h}.jpeg"}},
		{"id":4,"name":"Rice noodles, no price"},
		{"id":null,"name":"Rice noodles, no id","price":1},
		{"id":5,"name":null,"description":"rice noodles","price":1},
		{"id":6,"name":"Rice noodles, odd","price":1,"adult":"yes"},
		{"id":7,"name":"Rice noodles, odd choice","price":1,"optionsGroups":[{"id":null,"required":true}]},
		null]},
		{"items":[{"id":2,"name":"Noodles","price":100}]}]}}`})
	kind, items, err := c.SearchStore(context.Background(), storeToken, "cafe", "Noodles  rice", storeAt)
	if err != nil || kind != KindRestaurant || len(items) != 2 || items[0].ID != "3" || items[1].ID != "1" {
		t.Fatalf("%s %+v %v", kind, items, err)
	}
	if got := items[0]; got.Price != (Money{20000, "KZT"}) || got.OldPrice == nil || got.OldPrice.Amount != 25000 ||
		*got.InStock != 0 || got.Size != "350 g" || got.ImageURL != "https://eda.yandex/images/1/c-600x600.jpeg" {
		t.Errorf("%+v", got)
	}
	if _, items, _ := c.SearchStore(context.Background(), storeToken, "cafe", "noodles", storeAt); len(items) != 3 {
		t.Errorf("a dish listed twice: %+v", items)
	}
}

func TestStoreItemsByIDOfARestaurantComeFromItsMenu(t *testing.T) {
	t.Parallel()
	c, fake := storeFake(t)
	got, err := c.ItemsByID(context.Background(), storeToken, "paper_lantern_north", []string{"1003", "9", "1001"}, storeAt)
	if err != nil || len(got) != 2 || got[0].ID != "1003" || got[1].ID != "1001" || len(got[0].Groups) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	// The menu is today's: a price changed since is read.
	fake.SetPrice("paper_lantern_north", "1001", 777)
	got, err = c.ItemsByID(context.Background(), storeToken, "paper_lantern_north", []string{"1001"}, storeAt)
	if err != nil || got[0].Price.Amount != 77700 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestALongListOfSearchesSlowsDownAfterTheTenth(t *testing.T) {
	t.Parallel()
	var sent atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == pathShopSearch:
			sent.Add(1)
			_, _ = io.WriteString(w, `{"blocks":[],"currency":{"code":"KZT"}}`)
		case strings.HasPrefix(r.URL.Path, menuPrefix):
			_, _ = io.WriteString(w, `{"payload":{"categories":[]}}`)
		}
		// The eleventh search is then a thousand seconds off.
	}, WithPace(0.003, 1000), WithClock(func() time.Time { return time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC) }))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	// A restaurant's searches read the menu once and send nothing more, so they are not slowed.
	c.rememberKind("cafe", KindRestaurant)
	menu := c.StoreSearch(ctx, storeToken, "cafe", storeAt)
	for range 25 {
		if _, _, err := menu("tea"); err != nil {
			t.Fatal(err)
		}
	}
	search := c.StoreSearch(ctx, storeToken, "shop", storeAt)
	for i := range 10 {
		if _, _, err := search("tea"); err != nil {
			t.Fatalf("search %d: %v", i+1, err)
		}
	}
	_, _, err := search("tea")
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrNotSent) || sent.Load() != 10 {
		t.Errorf("the eleventh: %v, %d sent", err, sent.Load())
	}
}

func TestNamesThatStartWithOrHoldTheWordsWholeComeFirst(t *testing.T) {
	t.Parallel()
	named := func(names ...string) (items []Item) {
		for _, n := range names {
			items = append(items, Item{Name: n})
		}
		return items
	}
	got := nameFirst(named("Шоколад с молоком", "Крем", "Коктейль Молоко, 1 л", "Молокосодержащий напиток", "Печенье на молоке"), []string{"молоко"})
	want := named("Коктейль Молоко, 1 л", "Молокосодержащий напиток", "Шоколад с молоком", "Крем", "Печенье на молоке")
	if !reflect.DeepEqual(got, want) {
		for _, it := range got {
			t.Log(it.Name)
		}
		t.Error("wrong order")
	}
}
