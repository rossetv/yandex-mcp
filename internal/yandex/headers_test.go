package yandex

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/devyandex"
)

func TestACallNamesThePageAndThePointTheSiteWould(t *testing.T) {
	t.Parallel()
	const nr, waiting = madeUpOrderNr, "000000-00000002"
	fake := devyandex.New()
	var last http.Header
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		last = r.Header.Clone()
		switch r.URL.Path {
		case "/eats/v1/layout-constructor/v1/layout":
			fake.ServeHTTP(w, r)
		case "/api/v1/orders":
			_, _ = io.WriteString(w, `{"order_nr":"`+nr+`"}`)
		case "/api/v1/orders/awaiting-payment":
			_, _ = io.WriteString(w, `{"order_nr":"`+waiting+`","cart":{"place_slug":"blue_door"}}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}, WithOrdering())
	ctx, token := as("a"), "Session_id="+devyandex.SessionA
	at := Point{Lat: 51.1283, Lon: 71.4305}
	const site, coords = "https://" + testHost, "latitude=51.1283,longitude=71.4305"
	sent := func(what, page, point string) {
		t.Helper()
		if last == nil {
			t.Fatalf("%s: nothing was sent", what)
		}
		if got := last.Get("X-Retpath-Y"); got != site+page {
			t.Errorf("%s: page %q, want %q", what, got, site+page)
		}
		if got := last.Get("X-Ya-Coordinates"); got != point {
			t.Errorf("%s: point %q, want %q", what, got, point)
		}
		if got := last.Get("Referer"); got != site+"/" {
			t.Errorf("%s: referer %q", what, got)
		}
		last = nil
	}

	_, _ = c.Addresses(ctx, token)
	sent("addresses, before a point is known", "/", "")
	if _, err := c.NearbyStores(ctx, token, at, ""); err != nil {
		t.Fatal(err)
	}
	sent("the store list", "/", coords)
	_, _, _ = c.SearchStore(ctx, token, "green_crate", "milk", at)
	sent("a shop's search", "/retail/greencrate?placeSlug=green_crate", coords)
	_, _, _ = c.AddLine(ctx, token, at, "green_crate", KindShop, "made-up-item", 1, nil)
	sent("adding to a shop's basket", "/retail/greencrate?placeSlug=green_crate", coords)
	_, _ = c.Cart(ctx, token, at, "paper_lantern_north")
	sent("a restaurant's basket", "/r/paperlantern?placeSlug=paper_lantern_north", coords)
	_ = c.RemoveLine(ctx, token, at, "made_up_shop", "1")
	sent("a store never listed", "/", coords)
	_, _ = c.Checkout(ctx, token, "green_crate", madeUpAddress)
	sent("go-checkout", "/checkout?placeSlug=green_crate", coords)
	if _, err := c.PlaceOrder(ctx, token, "green_crate", madeUpAddress, madeUpOffer()); err != nil {
		t.Fatal(err)
	}
	sent("the order", "/checkout?placeSlug=green_crate", coords)
	_, _, _ = c.PaymentStatus(ctx, token, nr)
	sent("its payment", "/checkout?placeSlug=green_crate", coords)
	_ = c.CancelUnpaid(WithGiveUp(context.WithoutCancel(ctx), nr), token, nr)
	sent("its cancel", "/checkout?placeSlug=green_crate", coords)
	_, _, _ = c.PaymentStatus(ctx, token, waiting)
	sent("an order not known", "/", coords)
	if _, err := c.AwaitingPayment(ctx, token, "KZT"); err != nil {
		t.Fatal(err)
	}
	sent("awaiting payment", "/", coords)
	_, _, _ = c.PaymentStatus(ctx, token, waiting)
	sent("the order found waiting", "/checkout?placeSlug=blue_door", coords)
	_, _, _ = c.History(ctx, token, "")
	sent("the history", "/", coords)
	_, _ = c.Addresses(as("b"), token)
	sent("another person", "/", "")
	c.Forget("a")
	_, _ = c.Addresses(ctx, token)
	sent("after Forget", "/", "")
}
