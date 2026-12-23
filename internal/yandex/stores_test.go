package yandex

import (
	"context"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/devyandex"
)

var (
	storeAt    = Point{Lat: 51.1283, Lon: 71.4305}
	storeToken = "Session_id=" + devyandex.SessionA
)

func storeFake(t *testing.T) (*Client, *devyandex.Server) {
	t.Helper()
	fake := devyandex.New()
	return testClient(t, fake.ServeHTTP), fake
}

// storeAnswers is a client of a Yandex that answers each path with a fixed body, and 404 elsewhere.
func storeAnswers(t *testing.T, answers map[string]string, opts ...ClientOption) *Client {
	t.Helper()
	return testClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			body = `{"code":"place_not_found"}`
		}
		_, _ = io.WriteString(w, body)
	}, opts...)
}

func slugs(stores []Store) []string {
	var out []string
	for _, s := range stores {
		out = append(out, s.Slug)
	}
	slices.Sort(out)
	return out
}

func TestNearbyStoresLeaveOutLavkaAndTheFarAway(t *testing.T) {
	t.Parallel()
	c, _ := storeFake(t)
	for kind, want := range map[Kind]string{
		"":             "blue_door endless_table green_crate paper_lantern_north paper_lantern_south tin_kettle",
		KindShop:       "blue_door green_crate",
		KindRestaurant: "endless_table paper_lantern_north paper_lantern_south tin_kettle",
	} {
		stores, err := c.NearbyStores(context.Background(), storeToken, storeAt, kind)
		if err != nil || strings.Join(slugs(stores), " ") != want {
			t.Errorf("kind %q: %v %v", kind, slugs(stores), err)
		}
		for _, s := range stores {
			link := "https://" + testHost + map[Kind]string{KindShop: "/retail/", KindRestaurant: "/r/"}[s.Kind]
			if s.Open == nil || *s.Open != (s.Slug != "tin_kettle") || s.DeliveryText == "" || !strings.HasPrefix(s.Link, link) {
				t.Errorf("%+v", s)
			}
		}
	}
}

func TestStoreShopsListIsAskedForWithNoFixedRegion(t *testing.T) {
	t.Parallel()
	c, fake := storeFake(t)
	if _, err := c.NearbyStores(context.Background(), storeToken, storeAt, KindShop); err != nil {
		t.Fatal(err)
	}
	calls := fake.Calls()
	if body := string(calls[len(calls)-1].Body); !strings.Contains(body, `"shops"`) || strings.Contains(body, "region") {
		t.Errorf("sent %s", body)
	}
}

func TestStoreSearchAcrossStoresGivesThemWithTheirItems(t *testing.T) {
	t.Parallel()
	c, fake := storeFake(t)
	got, err := c.SearchAll(context.Background(), storeToken, "milk", storeAt, "")
	if err != nil || len(got) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	for _, m := range got {
		if m.Kind != KindShop || m.Open == nil || m.ClosesAt == "" || m.Rating != "4.7 (200)" || m.Link == "" ||
			len(m.Items) != 1 || m.Items[0].Price.Amount == 0 || m.Items[0].Price.Currency != "KZT" || m.Items[0].InStock == nil {
			t.Errorf("%+v", m)
		}
	}
	// The kind a search told is not asked for again.
	if k, err := c.StoreKind(context.Background(), storeToken, "green_crate", storeAt); err != nil || k != KindShop {
		t.Fatal(k, err)
	}
	if n := fake.Count("POST", "/api/v1/menu/search"); n != 0 {
		t.Errorf("asked the shop %d times", n)
	}
	for kind, want := range map[Kind]int{KindShop: 0, KindRestaurant: 2, "": 2} {
		got, err := c.SearchAll(context.Background(), storeToken, "paper lantern", storeAt, kind)
		if err != nil || len(got) != want {
			t.Errorf("kind %q: %d stores, %v", kind, len(got), err)
		}
	}
}

func TestStoreSearchReadsExactPricesAndSkipsWhatItCannotRead(t *testing.T) {
	t.Parallel()
	c := storeAnswers(t, map[string]string{pathTextSearch: `{"currency":{"code":"KZT"},"blocks":[{"type":"filters","payload":{}},{"type":"places","payload":[
		null, {"slug":"odd","title":7,"business":"shop"},
		{"slug":"lavka_x","title":"L","business":"shop"}, {"slug":"dark","title":"D","business":"store"},
		{"slug":"corner","title":"Corner","brand":{"slug":"corner"},"business":"shop","link":{"web":"//elsewhere.example.com/x"},
		"lower_meta":[null,"odd",{"type":"info","payload":{"text":{"value":"35 – 45 min"}}}],"items":[
			{"public_id":"p1","title":"Tea","price":"500 ₸","decimal_price":"500.50","decimal_old_price":"600","in_stock":100,
			 "gallery":[{"url":"asset://star"},{"url":"/images/1/ab-{w}x{h}.jpeg"}]},
			{"public_id":"p2","title":"No price","decimal_price":null},
			{"public_id":"p3","title":["odd"],"decimal_price":"1"},
			{"title":"No id","decimal_price":"1"}]}]}]}`})
	got, err := c.SearchAll(context.Background(), storeToken, "tea", storeAt, "")
	if err != nil || len(got) != 1 || len(got[0].Items) != 1 {
		t.Fatalf("%+v %v", got, err)
	}
	if got[0].Rating != "" {
		t.Errorf("rating %q, though no line has the star", got[0].Rating)
	}
	it := got[0].Items[0]
	if it.ID != "p1" || it.Price != (Money{50050, "KZT"}) || it.OldPrice == nil || *it.OldPrice != (Money{60000, "KZT"}) ||
		*it.InStock != 100 || it.ImageURL != "https://eda.yandex/images/1/ab-600x600.jpeg" {
		t.Errorf("%+v", it)
	}
	if got[0].Link != "https://"+testHost+"/retail/corner?placeSlug=corner" {
		t.Errorf("link %q", got[0].Link)
	}
}

func TestStoreSearchGivesALinkWithItsWordsEncoded(t *testing.T) {
	t.Parallel()
	c := storeAnswers(t, map[string]string{pathTextSearch: `{"blocks":[{"type":"places","payload":[
		{"slug":"corner","title":"C","business":"shop","link":{"web":"/retail/corner?placeSlug=corner&q=чай лист&r=%20x"}}]}]}`})
	got, err := c.SearchAll(context.Background(), storeToken, "tea", storeAt, "")
	want := "https://" + testHost + "/retail/corner?placeSlug=corner&q=%D1%87%D0%B0%D0%B9%20%D0%BB%D0%B8%D1%81%D1%82&r=%20x"
	if err != nil || len(got) != 1 || got[0].Link != want {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestStorePictureAddressesAreOnlyThoseThatServeAPicture(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"/images/1/a-{w}x{h}.jpg":                             "https://eda.yandex/images/1/a-600x600.jpg",
		"https://eda.yandex/images/1/a-{w}x{h}.jpeg":          "https://eda.yandex/images/1/a-600x600.jpeg",
		"https://avatars.mds.yandex.net/get-x/1/orig":         "https://avatars.mds.yandex.net/get-x/1/600x600",
		"https://avatars.mds.yandex.net/get-eda/1/ab/{w}x{h}": "https://avatars.mds.yandex.net/get-eda/1/ab/600x600",
		"https://eda.yandex/images/1/orig":                    "https://eda.yandex/images/1/orig",
		"/images/1/a.png":                                     "",
		"//elsewhere.example.com/a-{w}x{h}.jpg":               "",
		"http://eda.yandex/images/1/a.jpg":                    "",
		"https://eda.yandex.example.com/a.jpg":                "",
		"https://eda.yandex@elsewhere.example.com/a":          "",
		"https://eda.yandex:8443/a.jpg":                       "",
		"asset://rating_star":                                 "",
		"images/1/a-{w}x{h}.jpg":                              "",
	} {
		if got := pictureURL(in); got != want {
			t.Errorf("%q gave %q", in, got)
		}
	}
}

func TestStorePageGivesTheFeeThresholds(t *testing.T) {
	t.Parallel()
	c, _ := storeFake(t)
	page, err := c.ShopPage(context.Background(), storeToken, "green_crate", storeAt)
	if err != nil || page.Name == "" || page.ServiceFee == "" || len(page.Thresholds) != 2 {
		t.Fatalf("%+v %v", page, err)
	}
	low, high := page.Thresholds[0], page.Thresholds[1]
	if low.DeliveryCost != (Money{60000, "KZT"}) || low.To == nil || *low.To != high.From || high.To != nil || high.DeliveryCost.Amount != 0 {
		t.Errorf("%+v", page.Thresholds)
	}
}

func TestStoreAnswersWithNoCurrencyAreReadInTheHostsOwn(t *testing.T) {
	t.Parallel()
	for host, want := range map[string]string{"eda.yandex.kz": "KZT", "eda.yandex.ru": "RUB", "eats.yandex.com": "AMD"} {
		if got := New(host).currencyOf(""); got != want {
			t.Errorf("%s: %s", host, got)
		}
	}
}

func TestStoreItemsListedLongestAgoAreForgottenFirst(t *testing.T) {
	t.Parallel()
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	c := New(testHost, WithClock(func() time.Time { return now }))
	c.RememberShown(storeCrate, []Item{{ID: "first"}}, true)
	now = now.Add(time.Second)
	c.RememberShown(storeCrate, []Item{{ID: "second"}}, true)
	now = now.Add(time.Second)
	rest := make([]Item, seenMax-1)
	for i := range rest {
		rest[i].ID = strconv.Itoa(i)
	}
	c.RememberShown(storeCrate, rest, true)
	for id, want := range map[string]bool{"first": false, "second": true, "0": true} {
		if _, ok := c.seenItem(storeCrate, id); ok != want {
			t.Errorf("%s kept: %v", id, ok)
		}
	}
}

func TestNearbyStoresComeInThePagesOrder(t *testing.T) {
	t.Parallel()
	widget := func(id, slug string) string {
		return `{"id":"` + id + `","payload":{"places":[{"slug":"` + slug + `","name":"n","brand":{"business":"shop"}}]}}`
	}
	c := storeAnswers(t, map[string]string{pathLayout: `{
		"layout":[{"id":"2","type":"z_list"},{"id":"1","type":"a_list"},{"id":"1","type":"z_list"}],
		"data":{"a_list":[` + widget("1", "second") + `],"z_list":[` + widget("1", "third") + `,` + widget("2", "first") + `,` + widget("3", "unlisted") + `]}}`})
	stores, err := c.NearbyStores(context.Background(), storeToken, storeAt, "")
	var got []string
	for _, s := range stores {
		got = append(got, s.Slug)
	}
	if err != nil || strings.Join(got, " ") != "first second third unlisted" {
		t.Errorf("%v %v", got, err)
	}
}

func TestStoreItemsSeenAreForgottenAfterAnHour(t *testing.T) {
	t.Parallel()
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	fake := devyandex.New()
	c := testClient(t, fake.ServeHTTP, WithClock(func() time.Time { return now }))
	_, items, err := c.SearchStore(context.Background(), storeToken, "green_crate", "apples", storeAt)
	if err != nil || len(items) != 1 {
		t.Fatal(items, err)
	}
	c.RememberShown("green_crate", items, true)
	ids := []string{items[0].ID, "00000000-0000-4000-8000-000000009999"}
	// The search across stores says less of an item, and does not replace what the shop's own said.
	across, err := c.SearchAll(context.Background(), storeToken, "apples", storeAt, KindShop)
	if err != nil {
		t.Fatal(err)
	}
	c.RememberShown("green_crate", across[0].Items, false)
	got, err := c.ItemsByID(context.Background(), storeToken, "green_crate", ids, storeAt)
	if err != nil || len(got) != 1 || got[0].Weight == nil {
		t.Fatalf("%+v %v", got, err)
	}
	now = now.Add(time.Hour)
	if got, err := c.ItemsByID(context.Background(), storeToken, "green_crate", ids, storeAt); err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

// A search by words calls a store available also when it only delivers later, or has just stopped.
func TestStoreSearchCallsAStoreOpenOnlyWithinItsTimes(t *testing.T) {
	t.Parallel()
	c := storeAnswers(t, map[string]string{pathTextSearch: `{"blocks":[{"type":"places","payload":[
		{"slug":"now","title":"N","business":"shop","available":true,"available_from":"","available_to":"2026-01-01T23:00:00+05:00"},
		{"slug":"began","title":"B","business":"shop","available":true,"available_from":"2026-01-01T09:00:00+05:00"},
		{"slug":"later","title":"L","business":"shop","available":true,"available_from":"2026-01-02T09:00:00+05:00"},
		{"slug":"over","title":"O","business":"shop","available":true,"available_to":"2026-01-01T11:50:00+05:00"},
		{"slug":"shut","title":"S","business":"shop","available":false},
		{"slug":"mute","title":"M","business":"shop","available_to":"2026-01-01T11:50:00+05:00"}]}]}`},
		WithClock(func() time.Time { return time.Date(2026, 1, 1, 7, 0, 0, 0, time.UTC) }))
	got, err := c.SearchAll(context.Background(), storeToken, "tea", storeAt, "")
	if err != nil {
		t.Fatal(err)
	}
	said := map[string]string{}
	for _, m := range got {
		open := "unknown"
		if m.Open != nil {
			open = strconv.FormatBool(*m.Open)
		}
		said[m.Slug] = open + " opens " + m.OpensAt + " closes " + m.ClosesAt
	}
	want := map[string]string{
		"now":   "true opens  closes 2026-01-01T23:00:00+05:00",
		"began": "true opens  closes ",
		"later": "false opens 2026-01-02T09:00:00+05:00 closes ",
		"over":  "false opens  closes ",
		"shut":  "false opens  closes ",
		"mute":  "unknown opens  closes ",
	}
	if !maps.Equal(said, want) {
		t.Errorf("%q", said)
	}
}
