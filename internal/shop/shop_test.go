package shop

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	northside = "8103c4446a50ecfeeda48265"
	milkID    = "8d3adf81d8bd50a1bfaf646f"
	ryeID     = "5e7d0e5b5d71701d3c17a4ee"
	appleID   = "975728d07beab410c9a8a69b"
	juiceID   = "38c97565b7f874e87725a726"
	saladID   = "8d1a791cf21e2e59e70053d3"
)

var venue = Venue{ID: northside, Slug: "northside-market", Currency: "EUR"}

type env struct {
	fake *devwolt.Server
	c    *wolt.Client
	tok  string
}

func newEnv(t *testing.T) env {
	t.Helper()
	return newEnvVia(t, nil)
}

// newEnvVia is newEnv with a hook in front of the dev Yandex Eats server.
func newEnvVia(t *testing.T, hook func(http.Handler) http.Handler) env {
	t.Helper()
	fake := devwolt.New(devwolt.Options{})
	var h http.Handler = fake
	if hook != nil {
		h = hook(h)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	var opts []wolt.Option
	for _, h := range []wolt.Host{wolt.HostRestaurant, wolt.HostConsumer, wolt.HostAuth, wolt.HostPayment} {
		opts = append(opts, wolt.WithBaseURL(h, ts.URL))
	}
	opts = append(opts, wolt.WithLimiter(wolt.NewLimiter(1000, 1000, time.Now)))
	c := wolt.New(opts...)
	tk, err := c.Refresh(context.Background(), devwolt.DevRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	return env{fake, c, tk.Access}
}

func (e env) basket(t *testing.T) wolt.Basket {
	t.Helper()
	bs, err := e.c.Baskets(context.Background(), e.tok)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := FindBasket(bs, northside)
	return b
}

func TestUpdateKeepsUntouchedLinesAndReportsOutcomes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, _, err := Update(ctx, e.c, e.tok, "a", venue, []Line{{ItemID: milkID, Quantity: 2}, {ItemID: ryeID, Quantity: 1}}); err != nil {
		t.Fatal(err)
	}
	b, out, err := Update(ctx, e.c, e.tok, "a", venue, []Line{
		{ItemID: appleID, Grams: 700}, {ItemID: juiceID, Quantity: 1}, {ItemID: saladID, Quantity: 1},
		{ItemID: milkID, Quantity: 99}, {ItemID: "ffffffffffffffffffffffff", Quantity: 1}, {ItemID: "bad", Quantity: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := results(out)
	if r[appleID] != Added || r[juiceID] != Unavailable || r[saladID] != NeedsOptions || r[milkID] != Capped ||
		r["ffffffffffffffffffffffff"] != NotFound || r["bad"] != NotFound {
		t.Fatalf("outcomes = %v", r)
	}
	got := map[string]wolt.BasketItem{}
	for _, l := range b.Items {
		got[l.ID] = l
	}
	if len(got) != 3 || got[ryeID].Count != 1 || got[ryeID].Price != 275 || got[milkID].Count != 10 {
		t.Fatalf("basket = %+v", b.Items)
	}
	if a := got[appleID]; a.Count != 1 || a.Price != 230 || a.Weighted == nil || a.Weighted.PurchasedGrams != 700 {
		t.Fatalf("apple line = %+v", a)
	}
}

func TestUpdateRemovingTheLastLineEmptiesTheBasket(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, _, err := Update(ctx, e.c, e.tok, "a", venue, []Line{{ItemID: milkID, Quantity: 1}}); err != nil {
		t.Fatal(err)
	}
	b, out, err := Update(ctx, e.c, e.tok, "a", venue, []Line{{ItemID: milkID}})
	if err != nil || out[0].Result != Removed || len(b.Items) != 0 || b.VenueID != northside {
		t.Fatalf("%v %v %+v", err, out, b)
	}
}

func TestConcurrentUpdatesToOneBasketKeepBothChanges(t *testing.T) {
	e := newEnv(t)
	ids := []string{milkID, ryeID, appleID}
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l := Line{ItemID: id, Quantity: 1}
			if id == appleID {
				l = Line{ItemID: id, Grams: 300}
			}
			if _, _, err := Update(context.Background(), e.c, e.tok, "a", venue, []Line{l}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := len(e.basket(t).Items); n != len(ids) {
		t.Fatalf("basket has %d lines, want %d", n, len(ids))
	}
}

func TestLockTableForgetsIdleLocks(t *testing.T) {
	Lock("x", "s1")()
	Lock("y", "s2")()
	locksMu.Lock()
	defer locksMu.Unlock()
	if len(locks) != 0 {
		t.Fatalf("%d locks kept", len(locks))
	}
}

var home = wolt.Address{ID: "927c76a4ada7c8ed0fa75d89", Lat: 60.1699, Lon: 24.9384}

func TestQuoteGivesWoltsRowsAndTheGapToTheSmallOrderAmount(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, _, err := Update(ctx, e.c, e.tok, "a", venue, []Line{{ItemID: milkID, Quantity: 2}}); err != nil {
		t.Fatal(err)
	}
	bill, err := Quote(ctx, e.c, e.tok, e.basket(t), home)
	if err != nil || !bill.Priced {
		t.Fatalf("%v %+v", err, bill)
	}
	labels := map[string]bool{}
	for _, r := range bill.Checkout.Rows {
		labels[r.Label] = true
	}
	if !labels["Small order fee"] || !labels["Total"] || len(bill.Checkout.Toasts) == 0 {
		t.Fatalf("rows = %+v", bill.Checkout)
	}
	if !bill.SmallOrderKnown || bill.Subtotal.Amount != 298 || bill.Short.Amount != 1000-298 || bill.Short.Currency != "EUR" {
		t.Fatalf("small order: %+v", bill)
	}
}

func TestQuoteOfAWeighedLineHasWhatWoltHoldsForIt(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, _, err := Update(ctx, e.c, e.tok, "a", venue, []Line{{ItemID: appleID, Grams: 700}}); err != nil {
		t.Fatal(err)
	}
	bill, err := Quote(ctx, e.c, e.tok, e.basket(t), home)
	if err != nil || !bill.Priced {
		t.Fatalf("%v %+v", err, bill)
	}
	for _, r := range bill.Checkout.Rows {
		if r.Label == "Reserved for weight-based items" && r.Amount.Amount == 46 {
			return
		}
	}
	t.Fatalf("no hold in %+v", bill.Checkout.Rows)
}

func TestABillIsAskedWithThePriceAndWeightPerPieceOfAnItemPricedByWeight(t *testing.T) {
	it := wolt.Item{ID: appleID, Price: wolt.Money{Amount: 60}, ByWeight: true, WeightInput: "number_of_items", GramsPerStep: 180,
		PricePerKg: &wolt.Money{Amount: 329}}
	got := checkoutItem(wolt.BasketItem{ID: appleID, Count: 1, Price: 178, Weighted: &wolt.WeightedInfo{Count: 3, PurchasedGrams: 540}}, it)
	want := wolt.WeighedLine{Count: 3, PurchasedGrams: 540, InputType: "number_of_items", PricePerKg: 329, GramsPerStep: 180}
	if got.Weighted == nil || *got.Weighted != want || got.BasePrice != 329 || got.Count != 1 || got.EndAmount != 178 {
		t.Fatalf("%+v, weight %+v", got, got.Weighted)
	}
}

func TestQuoteKeepsThePriceOfALineWhoseWeightWoltDoesNotGive(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.c.WriteBasket(ctx, e.tok, northside, "EUR", []wolt.WriteLine{
		{ID: appleID, Name: "Apples", Count: 1, Price: 230, Weighted: &wolt.WeightedInfo{Count: 1}}}); err != nil {
		t.Fatal(err)
	}
	bill, err := Quote(ctx, e.c, e.tok, e.basket(t), home)
	if err != nil || !bill.Priced || bill.Subtotal.Amount != 230 || bill.Basket.Items[0].Price != 230 {
		t.Fatalf("%v %+v", err, bill)
	}
}

func TestQuoteShowsAWeighedLineAtTheStoresPriceAndLeavesTheCallersBasketAlone(t *testing.T) {
	e := newEnv(t)
	b := wolt.Basket{VenueID: northside, Slug: "northside-market", Currency: "EUR", Items: []wolt.BasketItem{
		{ID: appleID, Count: 1, Price: 100, Available: true, Weighted: &wolt.WeightedInfo{Count: 1, PurchasedGrams: 700}}}}
	if err := e.c.WriteBasket(context.Background(), e.tok, northside, "EUR", []wolt.WriteLine{b.Items[0].WriteLine()}); err != nil {
		t.Fatal(err)
	}
	bill, err := Quote(context.Background(), e.c, e.tok, b, home)
	if err != nil || bill.Basket.Items[0].Price != 230 || bill.Subtotal.Amount != 230 || bill.Short.Amount != 1000-230 {
		t.Fatalf("%v %+v", err, bill)
	}
	if b.Items[0].Price != 100 {
		t.Error("the caller's basket was changed")
	}
}

func TestQuoteOfABasketWithoutASmallOrderFeeHasNoGap(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, _, err := Update(ctx, e.c, e.tok, "a", venue, []Line{{ItemID: milkID, Quantity: 8}}); err != nil {
		t.Fatal(err)
	}
	bill, err := Quote(ctx, e.c, e.tok, e.basket(t), home)
	if err != nil || bill.Short.Amount != 0 || !bill.SmallOrderKnown {
		t.Fatalf("%v %+v", err, bill)
	}
}

func TestQuoteWithoutABillKeepsTheBasket(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, _, err := Update(ctx, e.c, e.tok, "a", venue, []Line{{ItemID: milkID, Quantity: 1}}); err != nil {
		t.Fatal(err)
	}
	e.fake.FailNext("/order-xp/web/v2/pages/checkout", 400)
	bill, err := Quote(ctx, e.c, e.tok, e.basket(t), home)
	if err != nil {
		t.Fatal(err)
	}
	if bill.Priced || len(bill.Basket.Items) != 1 || bill.Subtotal.Amount != 149 || !bill.SmallOrderKnown {
		t.Fatalf("%+v", bill)
	}
}

func TestQuoteIgnoresAHandedOnStorePageOfAnotherStore(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, _, err := Update(ctx, e.c, e.tok, "a", venue, []Line{{ItemID: milkID, Quantity: 2}}); err != nil {
		t.Fatal(err)
	}
	other := wolt.VenueInfo{ID: "415423f56be2c870389b5259", Currency: "EUR", SmallOrderBelow: wolt.Money{Amount: 99999, Currency: "EUR"}}
	bill, err := Quote(WithStorePage(ctx, other), e.c, e.tok, e.basket(t), home)
	if err != nil || bill.SmallOrderBelow.Amount != 1000 {
		t.Fatalf("%v %+v", err, bill)
	}
}

// inKazakhstan is the stand-in with its stores in Kazakhstan; it keeps the last checkout request.
func inKazakhstan(asked *string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/pages/checkout") {
				body, _ := io.ReadAll(r.Body)
				*asked, r.Body = string(body), io.NopCloser(bytes.NewReader(body))
			}
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(strings.NewReplacer(`"currency":"EUR"`, `"currency":"KZT"`,
				`"country":"FIN"`, `"country":"KAZ"`).Replace(rec.Body.String())))
		})
	}
}

func TestQuoteTakesTheCurrencyFromTheStoreWhenTheBasketHasNone(t *testing.T) {
	var asked string
	e := newEnvVia(t, inKazakhstan(&asked))
	ctx := context.Background()
	kzt := Venue{ID: northside, Slug: "northside-market", Currency: "KZT"}
	if _, _, err := Update(ctx, e.c, e.tok, "a", kzt, []Line{{ItemID: milkID, Quantity: 2}}); err != nil {
		t.Fatal(err)
	}
	b := e.basket(t)
	if b.Currency != "" || b.Country != "KAZ" {
		t.Fatalf("the baskets page gives the country alone: %+v", b)
	}
	b.Country = ""
	bill, err := Quote(ctx, e.c, e.tok, b, home)
	if err != nil || !bill.Priced || !bill.SmallOrderKnown {
		t.Fatalf("%v %+v", err, bill)
	}
	for _, m := range []wolt.Money{bill.Subtotal, bill.SmallOrderBelow, bill.Short, bill.Checkout.Total} {
		if m.Currency != "KZT" {
			t.Errorf("currency of %+v", m)
		}
	}
	if bill.Basket.Currency != "KZT" || bill.Basket.Country != "KAZ" ||
		!strings.Contains(asked, `"currency":"KZT"`) || !strings.Contains(asked, `"country":"KAZ"`) {
		t.Errorf("basket %+v asked %s", bill.Basket, asked)
	}
}
