package wolt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"testing"
)

func TestBasketsReadsFixtureAndResendsLinesUnchanged(t *testing.T) {
	raw, err := os.ReadFile("testdata/baskets.json")
	if err != nil {
		t.Fatal(err)
	}
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/order-xp/web/v1/pages/baskets" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write(raw)
	})
	bs, err := c.Baskets(context.Background(), "tok")
	if err != nil || len(bs) != 2 {
		t.Fatalf("err=%v baskets=%d", err, len(bs))
	}
	b := bs[0]
	if b.ID != "fe7c7f2ff9b581bf08ae20e2" || b.VenueID != "8103c4446a50ecfeeda48265" || b.Slug != "northside-market" || len(b.Items) != 3 {
		t.Fatalf("basket = %+v", b)
	}
	if b.Items[2].Available {
		t.Error("third line should be unavailable")
	}
	w := b.Items[1]
	if w.Count != 1 || w.Price != 230 || w.Weighted == nil || w.Weighted.PurchasedGrams != 700 {
		t.Fatalf("weighted line = %+v", w)
	}

	var sent string
	c2 := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = string(body)
	})
	lines := []WriteLine{b.Items[0].WriteLine(), w.WriteLine()}
	if err := c2.WriteBasket(context.Background(), "tok", b.VenueID, "EUR", lines); err != nil {
		t.Fatal(err)
	}
	want := `{"venue_id":"8103c4446a50ecfeeda48265","currency":"EUR","items":[` +
		`{"id":"8d3adf81d8bd50a1bfaf646f","count":2,"name":"Whole milk 1 l","price":298,"options":null,"substitution_settings":{"is_allowed":true,"comment":null}},` +
		`{"id":"975728d07beab410c9a8a69b","count":1,"name":"Red apples, kg","price":230,"options":null,"substitution_settings":{"is_allowed":true,"comment":null},"weighted_item_info":{"count":1,"purchased_weight_in_grams":700}}]}`
	if sent != want {
		t.Fatalf("body\n got %s\nwant %s", sent, want)
	}
}

func TestWriteBasketEmptyListIsSentAsEmptyArray(t *testing.T) {
	var sent string
	c := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent = string(body)
	})
	if err := c.WriteBasket(context.Background(), "tok", "8103c4446a50ecfeeda48265", "EUR", nil); err != nil {
		t.Fatal(err)
	}
	if want := `{"venue_id":"8103c4446a50ecfeeda48265","currency":"EUR","items":[]}`; sent != want {
		t.Fatalf("got %s", sent)
	}
}

func TestDeleteBasketsBody(t *testing.T) {
	var sent, path string
	c := testClient(t, func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sent, path = string(body), r.URL.Path
	})
	if err := c.DeleteBaskets(context.Background(), "tok", []string{"fe7c7f2ff9b581bf08ae20e2"}); err != nil {
		t.Fatal(err)
	}
	if path != "/order-xp/v1/baskets/bulk/delete" || sent != `{"ids":["fe7c7f2ff9b581bf08ae20e2"]}` {
		t.Fatalf("path=%s body=%s", path, sent)
	}
}

func TestBasketCallsRejectBadIDsBeforeSending(t *testing.T) {
	c := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("request sent") })
	ctx := context.Background()
	good := "8103c4446a50ecfeeda48265"
	if err := c.DeleteBaskets(ctx, "t", []string{good, "../x"}); !errors.Is(err, ErrInvalidID) {
		t.Errorf("delete: %v", err)
	}
	if err := c.WriteBasket(ctx, "t", "bad", "EUR", nil); !errors.Is(err, ErrInvalidID) {
		t.Errorf("venue: %v", err)
	}
	if err := c.WriteBasket(ctx, "t", good, "EUR", []WriteLine{{ID: "nope", Count: 1}}); !errors.Is(err, ErrInvalidID) {
		t.Errorf("line: %v", err)
	}
}

func TestWeightedPriceRoundsHalfUp(t *testing.T) {
	for _, c := range []struct {
		perKg int64
		g     int
		want  int64
	}{{329, 700, 230}, {329, 800, 263}, {100, 5, 1}, {100, 4, 0}, {250, 1000, 250}} {
		if got := WeightedPrice(c.perKg, c.g); got != c.want {
			t.Errorf("%d/kg %dg = %d, want %d", c.perKg, c.g, got, c.want)
		}
	}
}

func TestWriteBasketRefusesBadInputBeforeSending(t *testing.T) {
	c := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("request sent") })
	v, id := "8103c4446a50ecfeeda48265", "975728d07beab410c9a8a69b"
	for name, tc := range map[string]struct {
		cur   string
		lines []WriteLine
	}{
		"no currency": {"", nil},
		"zero count":  {"EUR", []WriteLine{{ID: id, Count: 0, Price: 5}}},
		"neg price":   {"EUR", []WriteLine{{ID: id, Count: 1, Price: -1}}},
	} {
		if err := c.WriteBasket(context.Background(), "t", v, tc.cur, tc.lines); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestDeleteBasketsWithNoIDsSendsNothing(t *testing.T) {
	c := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("request sent") })
	for _, ids := range [][]string{nil, {}} {
		if err := c.DeleteBaskets(context.Background(), "t", ids); err != nil {
			t.Fatal(err)
		}
	}
}
