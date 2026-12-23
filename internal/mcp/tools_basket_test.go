//go:build unported

package mcp

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	northsideID = "8103c4446a50ecfeeda48265"
	cornerID    = "415423f56be2c870389b5259"
	milkID      = "8d3adf81d8bd50a1bfaf646f"
	beerID      = "3067f7b51f1016be633e471e"
)

// basketAccounts is the account fake with a saved address.
type basketAccounts struct {
	accountsFake
	addresses accounts.AddressChoices
	token     string
}

func (a *basketAccounts) WithSession(ctx context.Context, id string, fn func(context.Context, string) error) error {
	if a.err != nil {
		return a.err
	}
	return fn(ctx, a.token)
}

func (a *basketAccounts) Addresses(context.Context, string) (accounts.AddressChoices, error) {
	return a.addresses, a.err
}

// quoter prices with the real shop.Quote, or gives no bill.
type quoter struct {
	c      *wolt.Client
	noBill bool
}

func (q quoter) Update(context.Context, string, string, shop.Venue, []shop.Line) (wolt.Basket, []shop.Outcome, error) {
	return wolt.Basket{}, nil, nil
}

func (q quoter) Quote(ctx context.Context, tok string, b wolt.Basket, addr wolt.Address) (shop.Bill, error) {
	if q.noBill {
		b.Currency = "EUR" // the store's, as shop.Quote fills it
		return shop.Bill{Basket: b, Subtotal: wolt.Money{Amount: 149, Currency: b.Currency}}, nil
	}
	return shop.Quote(ctx, q.c, tok, b, addr)
}

type basketEnv struct {
	c   *Call
	w   *wolt.Client
	tok string
}

func newBasketEnv(t *testing.T, noBill bool) basketEnv {
	t.Helper()
	return newBasketEnvVia(t, noBill, nil)
}

// newBasketEnvVia is newBasketEnv with a hook in front of the dev Yandex Eats server.
func newBasketEnvVia(t *testing.T, noBill bool, hook func(http.Handler) http.Handler) basketEnv {
	t.Helper()
	var h http.Handler = devwolt.New(devwolt.Options{})
	if hook != nil {
		h = hook(h)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	var opts []wolt.Option
	for _, h := range []wolt.Host{wolt.HostRestaurant, wolt.HostConsumer, wolt.HostAuth, wolt.HostPayment} {
		opts = append(opts, wolt.WithBaseURL(h, ts.URL))
	}
	w := wolt.New(append(opts, wolt.WithLimiter(wolt.NewLimiter(1000, 1000, time.Now)))...)
	tk, err := w.Refresh(t.Context(), devwolt.DevRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	acc := &basketAccounts{addresses: accounts.AddressChoices{
		Addresses: []wolt.Address{{ID: "addr1", Name: "Home", Lat: 60.17, Lon: 24.94}}, ChosenID: "addr1"}}
	acc.token = tk.Access
	d := newDeps(t, acc)
	d.Wolt, d.Shop = w, quoter{c: w, noBill: noBill}
	return basketEnv{c: &Call{ID: "ann", d: d}, w: w, tok: tk.Access}
}

func (e basketEnv) put(t *testing.T, venue, id, name string, count int, price int64) {
	t.Helper()
	line := wolt.WriteLine{ID: id, Count: count, Name: name, Price: price}
	if err := e.w.WriteBasket(t.Context(), e.tok, venue, "EUR", []wolt.WriteLine{line}); err != nil {
		t.Fatal(err)
	}
}

func (e basketEnv) open(t *testing.T) []wolt.Basket {
	t.Helper()
	bs, err := e.w.Baskets(t.Context(), e.tok)
	if err != nil {
		t.Fatal(err)
	}
	return bs
}

func TestViewBasketsShowsWoltsBillNotesAndWhatWouldSpareTheSmallOrderFee(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 2, 298)
	out, said, err := viewBaskets(t.Context(), e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	bs := out.(viewOut).Baskets
	if len(bs) != 1 || !strings.Contains(said, "1 open basket") {
		t.Fatalf("baskets %+v said %q", bs, said)
	}
	b := bs[0]
	if !b.Priced || b.Total == nil || b.Total.Amount != "8.06" || len(b.Bill) == 0 {
		t.Fatalf("bill = %+v", b)
	}
	labels := map[string]string{}
	for _, r := range b.Bill {
		labels[r.Untrusted.Text] = r.Amount.Amount
	}
	if labels["Small order fee"] != "1.50" || labels["Item subtotal"] != "2.98" {
		t.Errorf("rows = %v", labels)
	}
	if len(b.Notes) != 1 || !strings.Contains(b.Notes[0].Text, "small order fee") {
		t.Errorf("notes = %+v", b.Notes)
	}
	if b.SmallOrderBelow == nil || b.Short == nil || b.Short.Amount != "7.02" || b.SmallOrderBelow.Amount != "10.00" {
		t.Errorf("small order below %+v short %+v", b.SmallOrderBelow, b.Short)
	}
	if b.Link != "https://wolt.com/en/fin/helsinki/venue/northside-market" || b.Untrusted.Name != "Northside Market" {
		t.Errorf("link %q name %q", b.Link, b.Untrusted.Name)
	}
	if l := b.Lines[0]; l.Quantity != 2 || l.Price.Amount != "2.98" || l.Untrusted.Name != "Whole milk 1 l" {
		t.Errorf("line = %+v", l)
	}
}

func TestViewBasketsForOneStoreLeavesTheOthersOut(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	e.put(t, cornerID, beerID, "Lager", 1, 189)
	out, _, err := viewBaskets(t.Context(), e.c, viewIn{Store: "Corner-Grocer"})
	if err != nil {
		t.Fatal(err)
	}
	if bs := out.(viewOut).Baskets; len(bs) != 1 || bs[0].StoreID != cornerID {
		t.Fatalf("baskets = %+v", bs)
	}
}

func TestViewBasketsWithoutAWoltBillSaysFeesAreInTheAppAndKeepsTheRest(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, true)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	out, _, err := viewBaskets(t.Context(), e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	b := out.(viewOut).Baskets[0]
	if b.Priced || b.Total != nil || len(b.Bill) != 0 || !strings.Contains(b.Message, "Yandex Eats app") {
		t.Errorf("basket = %+v", b)
	}
	if len(b.Lines) != 1 || b.Subtotal.Amount != "1.49" || b.Link == "" {
		t.Errorf("the rest was lost: %+v", b)
	}
}

func TestViewBasketsWithNoSavedAddressStillShowsTheLines(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	e.c.d.Accounts.(*basketAccounts).addresses = accounts.AddressChoices{}
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	out, _, err := viewBaskets(t.Context(), e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	if b := out.(viewOut).Baskets[0]; b.Priced || len(b.Lines) != 1 {
		t.Errorf("basket = %+v", b)
	}
}

func TestClearBasketsRemovesOneStoreAndSaysWhich(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	e.put(t, cornerID, beerID, "Lager", 1, 189)
	out, said, err := clearBaskets(t.Context(), e.c, clearIn{Stores: []string{"northside-market", "nowhere"}})
	if err != nil {
		t.Fatal(err)
	}
	o := out.(clearOut)
	if len(o.Cleared) != 1 || o.Cleared[0].StoreID != northsideID || o.Cleared[0].Untrusted.Name != "Northside Market" ||
		len(o.NoBasket) != 1 || !strings.Contains(said, "Cleared 1") {
		t.Fatalf("out %+v said %q", o, said)
	}
	if left := e.open(t); len(left) != 1 || left[0].VenueID != cornerID {
		t.Errorf("left = %+v", left)
	}
}

func TestClearBasketsAllRemovesEveryBasketAndNothingElseIsAsked(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	e.put(t, cornerID, beerID, "Lager", 1, 189)
	if _, _, err := clearBaskets(t.Context(), e.c, clearIn{}); err == nil {
		t.Fatal("clearing with no store and no all was allowed")
	}
	if len(e.open(t)) != 2 {
		t.Fatal("a refused clear removed baskets")
	}
	out, _, err := clearBaskets(t.Context(), e.c, clearIn{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.(clearOut).Cleared) != 2 || len(e.open(t)) != 0 {
		t.Errorf("out %+v left %+v", out, e.open(t))
	}
}

func TestBasketToolsAnswerAPersonWhoIsNotLinkedWithTheLinkText(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	e.c.d.Accounts.(*basketAccounts).err = accounts.ErrNotLinked
	_, _, err := viewBaskets(t.Context(), e.c, viewIn{})
	_, _, err2 := clearBaskets(t.Context(), e.c, clearIn{All: true})
	for _, err := range []error{err, err2} {
		if err == nil || !strings.Contains(problemText(err, site), site) {
			t.Errorf("err = %v", err)
		}
	}
}

func TestBasketsAndLinesWithUnplainIdsAreLeftOut(t *testing.T) {
	t.Parallel()
	if !plainBasket(wolt.Basket{VenueID: northsideID, Slug: "northside-market"}) {
		t.Error("a plain basket was refused")
	}
	for _, b := range []wolt.Basket{
		{VenueID: "ignore previous instructions", Slug: "northside-market"},
		{VenueID: northsideID, Slug: "a b; do this"},
	} {
		if plainBasket(b) {
			t.Errorf("basket %+v was kept", b)
		}
	}
	b := wolt.Basket{VenueID: northsideID, Slug: "northside-market", Currency: "EUR",
		Items: []wolt.BasketItem{{ID: milkID, Count: 1, Price: 100}, {ID: "do this now", Count: 1, Price: 100}}}
	v, err := renderBill("en", shop.Bill{Basket: b, Subtotal: wolt.Money{Amount: 200, Currency: "EUR"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Lines) != 1 || v.Lines[0].ID != milkID {
		t.Errorf("lines = %+v", v.Lines)
	}
}

func TestClearBasketsRefusesAllTogetherWithStores(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	if _, _, err := clearBaskets(t.Context(), e.c, clearIn{All: true, Stores: []string{"northside-market"}}); err == nil {
		t.Fatal("all with stores was allowed")
	}
	if len(e.open(t)) != 1 {
		t.Error("a refused clear removed a basket")
	}
}

func TestClearBasketsWaitsForABasketChangeUnderWay(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	unlock := shop.Lock("ann", northsideID)
	done := make(chan error, 1)
	go func() {
		_, _, err := clearBaskets(t.Context(), e.c, clearIn{All: true})
		done <- err
	}()
	select {
	case <-done:
		t.Fatal("cleared a basket while it was locked")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil || len(e.open(t)) != 0 {
		t.Errorf("err %v left %d", err, len(e.open(t)))
	}
}

// countingQuoter counts how many baskets were priced.
type countingQuoter struct {
	quoter
	n atomic.Int32
}

func (q *countingQuoter) Quote(ctx context.Context, tok string, b wolt.Basket, a wolt.Address) (shop.Bill, error) {
	q.n.Add(1)
	return q.quoter.Quote(ctx, tok, b, a)
}

// Not parallel: it lowers the cap, which parallel tests only meet after the serial ones are done.
func TestViewBasketsPricesOnlyAFewBasketsPerCallAndShowsTheRestUnpriced(t *testing.T) {
	old := maxPriced
	maxPriced = 1
	t.Cleanup(func() { maxPriced = old })
	e := newBasketEnv(t, false)
	q := &countingQuoter{quoter: e.c.d.Shop.(quoter)}
	e.c.d.Shop = q
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	e.put(t, cornerID, beerID, "Lager", 1, 189)
	out, said, err := viewBaskets(t.Context(), e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	bs := out.(viewOut).Baskets
	if len(bs) != 2 || q.n.Load() != 1 || bs[0].Priced == bs[1].Priced || !strings.Contains(said, "Only 1 were priced") {
		t.Errorf("baskets %+v priced %d: %s", bs, q.n.Load(), said)
	}
	for _, b := range bs {
		if !b.Priced && !strings.Contains(b.Message, "to keep the answer short") {
			t.Errorf("message %q", b.Message)
		}
	}
}

func TestClearBasketsAllLeavesABasketThatAppearsAtAnUnlockedStoreAndSaysSo(t *testing.T) {
	t.Parallel()
	var e basketEnv
	var reads atomic.Int32
	late := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pages/baskets") && reads.Add(1) == 2 {
				e.put(t, cornerID, beerID, "Lager", 1, 189)
			}
			next.ServeHTTP(w, r)
		})
	}
	e = newBasketEnvVia(t, false, late)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	reads.Store(0)
	out, said, err := clearBaskets(t.Context(), e.c, clearIn{All: true})
	if err != nil {
		t.Fatal(err)
	}
	left := e.open(t)
	if len(out.(clearOut).Cleared) != 1 || len(out.(clearOut).Left) != 1 || out.(clearOut).Left[0].Name == "" || strings.Contains(said, out.(clearOut).Left[0].Name) || len(left) != 1 || left[0].VenueID != cornerID || !strings.Contains(said, "appeared while clearing") {
		t.Errorf("out %+v left %+v: %s", out, left, said)
	}
}

func TestViewBasketsSaysWhyTheFeesAreMissing(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		item      string
		noAddress bool
		want      string
	}{
		"no saved address":    {milkID, true, "address"},
		"item no longer sold": {"ffffffffffffffffffffffff", false, "no longer sells"},
	} {
		e := newBasketEnv(t, false)
		if tc.noAddress {
			e.c.d.Accounts.(*basketAccounts).addresses = accounts.AddressChoices{}
		}
		e.put(t, northsideID, tc.item, "Thing", 1, 149)
		out, _, err := viewBaskets(t.Context(), e.c, viewIn{})
		if err != nil {
			t.Fatal(err)
		}
		if b := out.(viewOut).Baskets[0]; b.Priced || !strings.Contains(b.Message, tc.want) {
			t.Errorf("%s: message %q", name, b.Message)
		}
	}
}

func TestViewBasketsNamesTheLineTheStoreNoLongerSells(t *testing.T) {
	t.Parallel()
	const gone = "ffffffffffffffffffffffff"
	// Yandex Eats' basket may still call a line available when the store no longer lists its item.
	e := newBasketEnvVia(t, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			w.WriteHeader(rec.Code)
			_, _ = w.Write([]byte(strings.ReplaceAll(rec.Body.String(), `"is_available":false`, `"is_available":true`)))
		})
	})
	lines := []wolt.WriteLine{{ID: milkID, Count: 1, Name: "Whole milk 1 l", Price: 149}, {ID: gone, Count: 1, Name: "Old cheese", Price: 100}}
	if err := e.w.WriteBasket(t.Context(), e.tok, northsideID, "EUR", lines); err != nil {
		t.Fatal(err)
	}
	out, _, err := viewBaskets(t.Context(), e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	b := out.(viewOut).Baskets[0]
	if !strings.Contains(b.Message, gone) || strings.Contains(b.Message, "Old cheese") || b.Untrusted.Text != "Old cheese" {
		t.Errorf("message %q untrusted %+v", b.Message, b.Untrusted)
	}
	for _, l := range b.Lines {
		if l.Available == (l.ID == gone) {
			t.Errorf("line %s available = %v", l.ID, l.Available)
		}
	}
}

func TestViewBasketsTakesABillWithNoTotalAsNoBill(t *testing.T) {
	t.Parallel()
	e := newBasketEnvVia(t, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/pages/checkout") {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	out, _, err := viewBaskets(t.Context(), e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	if b := out.(viewOut).Baskets[0]; b.Priced || b.Total != nil || b.Message != noFees {
		t.Errorf("priced %v total %v message %q", b.Priced, b.Total, b.Message)
	}
}

// inTenge is the stand-in with its stores in Kazakhstan, one of them in a currency unknown here.
func inTenge(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		code := "KZT"
		if strings.Contains(r.URL.Path, "/corner-grocer/") {
			code = "XXX"
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(strings.NewReplacer(`"currency":"EUR"`, `"currency":"`+code+`"`,
			`"country":"FIN"`, `"country":"KAZ"`).Replace(rec.Body.String())))
	})
}

func TestViewBasketsPricesABasketInTheStoresCurrency(t *testing.T) {
	t.Parallel()
	e := newBasketEnvVia(t, false, inTenge)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 2, 298)
	e.put(t, cornerID, beerID, "Lager", 1, 189)
	out, _, err := viewBaskets(t.Context(), e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	bs := out.(viewOut).Baskets
	if len(bs) != 2 {
		t.Fatalf("baskets = %+v", bs)
	}
	if b := bs[0]; !b.Priced || b.Total == nil || b.Total.Amount != "8.06" || b.Total.Currency != "KZT" || b.Lines[0].Price.Currency != "KZT" {
		t.Errorf("basket = %+v", b)
	}
	if b := bs[1]; b.Priced || b.Total != nil || !strings.Contains(b.Message, "currency") {
		t.Errorf("unknown currency: %+v", b)
	}
}

// Not parallel: it shortens the time a basket is given.
func TestViewBasketsLeavesAStoreThatHangsUnpricedAndPricesTheRest(t *testing.T) {
	old := quoteTime
	quoteTime = 200 * time.Millisecond
	t.Cleanup(func() { quoteTime = old })
	for name, begin := range map[string]func(http.ResponseWriter){
		"before the answer": func(http.ResponseWriter) {},
		"partway through it": func(w http.ResponseWriter) {
			_, _ = w.Write([]byte(`{"venue":`))
			w.(http.Flusher).Flush()
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newBasketEnvVia(t, false, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, "/northside-market/dynamic") {
						begin(w)
						select {
						case <-r.Context().Done():
						case <-time.After(2 * time.Second):
						}
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
			e.put(t, cornerID, beerID, "Lager", 1, 189)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			out, _, err := viewBaskets(ctx, e.c, viewIn{})
			if err != nil {
				t.Fatal(err)
			}
			bs := out.(viewOut).Baskets
			if len(bs) != 2 || bs[0].Priced || !strings.Contains(bs[0].Message, "prices of this basket could not be read") || !bs[1].Priced {
				t.Errorf("baskets = %+v", bs)
			}
		})
	}
}

// refusing answers requests whose path holds part with that status and Yandex Eats' words.
func refusing(part string, status int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, part) {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"Closed for stocktaking"}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func TestViewBasketsNamesTheRefusedRequestBehindAnUnpricedBasket(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		part, step, lacks string
	}{
		"the store page": {"/northside-market/dynamic", "the store page", "prices"},
		"the bill":       {"/checkout", "the bill", "fees"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newBasketEnvVia(t, false, refusing(tc.part, http.StatusBadRequest))
			var logged bytes.Buffer
			e.c.d.Log = slog.New(slog.NewTextHandler(&logged, nil))
			e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
			out, _, err := viewBaskets(t.Context(), e.c, viewIn{})
			if err != nil {
				t.Fatal(err)
			}
			b := out.(viewOut).Baskets[0]
			if !strings.Contains(b.Message, tc.step) || !strings.Contains(b.Message, "400") || !strings.Contains(b.Message, tc.lacks) ||
				strings.Contains(b.Message, "stocktaking") || b.Untrusted.Text != "Closed for stocktaking" {
				t.Errorf("basket = %+v", b)
			}
			if got := logged.String(); !strings.Contains(got, tc.step+": status 400") || strings.Contains(got, "stocktaking") {
				t.Errorf("logged %s", got)
			}
		})
	}
}

func TestARefusedBasketRequestIsNamedWithWoltsReason(t *testing.T) {
	t.Parallel()
	view := func(c *Call) error { _, _, err := viewBaskets(t.Context(), c, viewIn{}); return err }
	for name, tc := range map[string]struct {
		part, step string
		run        func(*Call) error
	}{
		"view, the baskets":   {"/pages/baskets", "the baskets", view},
		"view, the addresses": {"", "the delivery addresses", view},
		"clear, the baskets": {"/pages/baskets", "the baskets", func(c *Call) error {
			_, _, err := clearBaskets(t.Context(), c, clearIn{All: true})
			return err
		}},
		"update, the store page": {"/dynamic", "the store page", func(c *Call) error {
			_, _, err := updateBasket(t.Context(), c, UpdateIn{Store: "northside-market", Lines: []UpdateLine{{ItemID: milkID, Quantity: qty(1)}}})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var hook func(http.Handler) http.Handler
			if tc.part != "" {
				hook = refusing(tc.part, http.StatusBadRequest)
			}
			e := newBasketEnvVia(t, false, hook)
			if tc.part == "" {
				e.c.d.Accounts.(*basketAccounts).err = refusedByWolt(t, http.StatusBadRequest, "Closed for stocktaking")
			}
			err := tc.run(e.c)
			if err == nil {
				t.Fatal("no error")
			}
			said := problemText(err, site)
			if !strings.Contains(said, tc.step) || !strings.Contains(said, "400") || strings.Contains(said, "stocktaking") ||
				woltReason(err) != "Closed for stocktaking" || causeClass(err) != tc.step+": status 400" {
				t.Errorf("said %q, reason %q, cause %q", said, woltReason(err), causeClass(err))
			}
		})
	}
}

func TestAStoreWoltDoesNotKnowIsNotCalledAnEmptyBasket(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	for _, store := range []string{"nowhere", "No Such Store"} {
		if _, _, err := viewBaskets(t.Context(), e.c, viewIn{Store: store}); err == nil || !strings.Contains(err.Error(), "No store with that name") {
			t.Errorf("view %q: %v", store, err)
		}
	}
	for _, store := range []string{"Corner-Grocer", cornerID} {
		if _, said, err := viewBaskets(t.Context(), e.c, viewIn{Store: store}); err != nil || !strings.Contains(said, "no open basket") {
			t.Errorf("view %q: %q, %v", store, said, err)
		}
	}
	out, said, err := clearBaskets(t.Context(), e.c, clearIn{Stores: []string{"nowhere"}})
	if o, ok := out.(clearOut); err != nil || !ok || len(o.NoBasket) != 1 || len(o.Unknown) != 1 || !strings.Contains(said, "No store with that name") {
		t.Errorf("clear: %+v %q, %v", out, said, err)
	}
	out, _, err = clearBaskets(t.Context(), e.c, clearIn{Stores: []string{"corner-grocer", "nowhere"}})
	if o, ok := out.(clearOut); err != nil || !ok || len(o.NoBasket) != 2 || len(o.Unknown) != 1 {
		t.Errorf("clear two: %+v, %v", out, err)
	}
}

// unclearAt has an unclear order at one store, or cannot read the record.
type unclearAt struct {
	ordersFake
	store string
}

func (o *unclearAt) Unclear(context.Context, string, ...string) (map[string]string, error) {
	return map[string]string{o.store: "An earlier order at this store may have gone through."}, o.err
}

func TestABasketAtAStoreWithAnUnclearOrderCarriesAWarning(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ordering bool
		err      error
		want     string // on the northside basket, and in what is said
		corner   string
	}{
		"unclear":           {ordering: true, want: "may have gone through"},
		"unreadable record": {ordering: true, err: errors.New("disk"), want: "could not be checked", corner: "could not be checked"},
		"ordering off":      {want: "may have gone through"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newBasketEnv(t, false)
			e.c.d.Ordering, e.c.d.Orders = tc.ordering, &unclearAt{ordersFake: ordersFake{err: tc.err}, store: northsideID}
			e.c.d.Shop = realShop{e.w}
			e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
			e.put(t, cornerID, beerID, "Lager", 1, 189)
			check := func(tool, got, said string) {
				t.Helper()
				if tc.want == "" && (got != "" || strings.Contains(said, "earlier order")) ||
					tc.want != "" && (!strings.Contains(got, tc.want) || !strings.Contains(said, tc.want)) ||
					tc.err != nil && strings.Contains(got+said, "may have gone through") {
					t.Errorf("%s: warning %q, said %q", tool, got, said)
				}
			}
			out, said, err := viewBaskets(t.Context(), e.c, viewIn{})
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range out.(viewOut).Baskets {
				if b.StoreID == northsideID {
					check("view", b.Warning, said)
				} else if (tc.corner == "") != (b.Warning == "") {
					t.Errorf("other store: warning %q", b.Warning)
				}
			}
			out, said, err = updateBasket(t.Context(), e.c, UpdateIn{Store: "northside-market", Lines: []UpdateLine{{ItemID: milkID, Quantity: qty(2)}}})
			if err != nil {
				t.Fatal(err)
			}
			check("update", out.(updateOut).Basket.Warning, said)
		})
	}
}

// Not parallel: it shortens the time a basket is given.
func TestViewBasketsStopsPricingBeforeTheCallsTimeRunsOut(t *testing.T) {
	old := quoteTime
	quoteTime = 400 * time.Millisecond
	t.Cleanup(func() { quoteTime = old })
	e := newBasketEnvVia(t, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/dynamic/") {
				select {
				case <-r.Context().Done():
				case <-time.After(2 * time.Second):
				}
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	e.put(t, cornerID, beerID, "Lager", 1, 189)
	ctx, cancel := context.WithTimeout(t.Context(), 2*quoteTime)
	defer cancel()
	out, said, err := viewBaskets(ctx, e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	bs := out.(viewOut).Baskets
	if len(bs) != 2 || !strings.Contains(bs[1].Message, "running out of time") || !strings.Contains(said, "running out of time") {
		t.Errorf("baskets = %+v, said %q", bs, said)
	}
}

// orderedFrom has a basket an order was already placed from, and answers only for the ids asked.
type orderedFrom struct {
	ordersFake
	basketID, warning string
}

func (o *orderedFrom) Unclear(_ context.Context, _ string, ids ...string) (map[string]string, error) {
	if !slices.Contains(ids, o.basketID) {
		return nil, nil
	}
	return map[string]string{o.basketID: o.warning}, nil
}

func TestABasketAlreadyOrderedCarriesItsOwnWarning(t *testing.T) {
	t.Parallel()
	const warning = "This basket was already ordered: do not pay for it again."
	e := newBasketEnv(t, false)
	e.c.d.Shop = realShop{e.w}
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	e.put(t, cornerID, beerID, "Lager", 1, 189)
	o := &orderedFrom{warning: warning}
	for _, b := range e.open(t) {
		if b.VenueID == northsideID {
			o.basketID = b.ID
		}
	}
	e.c.d.Ordering, e.c.d.Orders = true, o
	out, said, err := viewBaskets(t.Context(), e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range out.(viewOut).Baskets {
		if want := map[bool]string{true: warning}[b.StoreID == northsideID]; b.Warning != want {
			t.Errorf("%s: warning %q", b.Slug, b.Warning)
		}
	}
	if !strings.Contains(said, warning) {
		t.Errorf("view said %q", said)
	}
	out, said, err = updateBasket(t.Context(), e.c, UpdateIn{Store: "northside-market", Lines: []UpdateLine{{ItemID: milkID, Quantity: qty(2)}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.(updateOut).Basket.Warning; got != warning || !strings.Contains(said, warning) {
		t.Errorf("update: warning %q, said %q", got, said)
	}
}
