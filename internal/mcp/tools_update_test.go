//go:build unported

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	updStore = "northside-market"
	updMilk  = "8d3adf81d8bd50a1bfaf646f"
	updRye   = "5e7d0e5b5d71701d3c17a4ee"
	updApple = "975728d07beab410c9a8a69b"
	updHen   = "6b1f0d94c27e83a5f1d9063e"
	updJuice = "38c97565b7f874e87725a726"
	updSalad = "8d1a791cf21e2e59e70053d3"
)

// updAccounts gives a real dev token and one address; err makes every call refuse.
type updAccounts struct {
	accountsFake
	tok   string
	twice bool // run the callback a second time, as a session does after Yandex Eats refuses the token
	retry bool // run it again only when Yandex Eats refused the token
}

func (a *updAccounts) WithSession(ctx context.Context, _ string, fn func(context.Context, string) error) error {
	if a.err != nil {
		return a.err
	}
	if a.twice {
		if err := fn(ctx, a.tok); err != nil {
			return err
		}
	}
	err := fn(ctx, a.tok)
	if a.retry && errors.Is(err, wolt.ErrUnauthorized) {
		err = fn(ctx, a.tok)
	}
	return err
}

func (a *updAccounts) Addresses(context.Context, string) (accounts.AddressChoices, error) {
	if a.err != nil {
		return accounts.AddressChoices{}, a.err
	}
	return accounts.AddressChoices{Addresses: []wolt.Address{{ID: "927c76a4ada7c8ed0fa75d89", Lat: 60.17, Lon: 24.94}}}, nil
}

type realShop struct{ c *wolt.Client }

func (s realShop) Update(ctx context.Context, tok, acct string, v shop.Venue, req []shop.Line) (wolt.Basket, []shop.Outcome, error) {
	return shop.Update(ctx, s.c, tok, acct, v, req)
}

func (s realShop) Quote(ctx context.Context, tok string, b wolt.Basket, a wolt.Address) (shop.Bill, error) {
	return shop.Quote(ctx, s.c, tok, b, a)
}

func updEnv(t *testing.T, acc *updAccounts) *Call {
	t.Helper()
	return updEnvVia(t, acc, devwolt.New(devwolt.Options{}))
}

// updEnvVia is updEnv over a handler of the test's own in place of the stand-in.
func updEnvVia(t *testing.T, acc *updAccounts, h http.Handler) *Call {
	t.Helper()
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	var opts []wolt.Option
	for _, h := range []wolt.Host{wolt.HostRestaurant, wolt.HostConsumer, wolt.HostAuth, wolt.HostPayment} {
		opts = append(opts, wolt.WithBaseURL(h, ts.URL))
	}
	opts = append(opts, wolt.WithLimiter(wolt.NewLimiter(1000, 1000, time.Now)))
	c := wolt.New(opts...)
	tk, err := c.Refresh(t.Context(), devwolt.DevRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	acc.tok = tk.Access
	d := newDeps(t, acc)
	d.Wolt, d.Shop = c, realShop{c}
	return &Call{ID: "acct", d: d}
}

func qty(n int) *int { return &n }

func runUpdate(t *testing.T, c *Call, lines ...UpdateLine) updateOut {
	t.Helper()
	out, said, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: lines})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if said == "" {
		t.Error("no sentence")
	}
	return out.(updateOut)
}

func words(o updateOut) map[string]string {
	m := map[string]string{}
	for _, r := range o.Results {
		m[r.ItemID] = r.Result
	}
	return m
}

func TestUpdateSaysToCheckTheHistoryWhileOrderingIsHeld(t *testing.T) {
	t.Parallel()
	const want = "check the Yandex Eats order history before paying or ordering again."
	c := updEnv(t, &updAccounts{})
	c.d.OrderingHeld = func(string) error {
		return &accounts.HeldError{Until: time.Date(2026, 12, 23, 9, 30, 0, 0, time.UTC)}
	}

	out, said, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(1)}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []string{said, out.(updateOut).Basket.Warning} {
		// No date: this server's setting keeps ordering off, whatever the records say.
		if !strings.Contains(got, want) || strings.Contains(got, "turned on") {
			t.Errorf("held: %q", got)
		}
	}
}

func TestUpdateSaysOneWordForEachLineAndOneBadLineStopsNoOther(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	o := runUpdate(t, c,
		UpdateLine{ItemID: updMilk, Quantity: qty(2)},
		UpdateLine{ItemID: updJuice, Quantity: qty(1)},
		UpdateLine{ItemID: updSalad, Quantity: qty(1)},
		UpdateLine{ItemID: "ffffffffffffffffffffffff", Quantity: qty(1)},
		UpdateLine{ItemID: updRye, Quantity: qty(1), Grams: 100},
		UpdateLine{ItemID: updApple},
	)
	w := words(o)
	want := map[string]string{
		updMilk: "added", updJuice: "unavailable", updSalad: "needs options (add it in the Yandex Eats app)",
		"ffffffffffffffffffffffff": "not found", updRye: "invalid amount", updApple: "invalid amount",
	}
	for id, x := range want {
		if w[id] != x {
			t.Errorf("%s: %q, want %q", id, w[id], x)
		}
	}
	if len(o.Basket.Lines) != 1 || o.Basket.Lines[0].ID != updMilk || o.Basket.Lines[0].Quantity != 2 {
		t.Errorf("basket = %+v, want only the milk", o.Basket.Lines)
	}
}

func TestUpdateSetsUpdatesCapsAndRemovesLines(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	runUpdate(t, c, UpdateLine{ItemID: updMilk, Quantity: qty(2)}, UpdateLine{ItemID: updRye, Quantity: qty(1)})
	o := runUpdate(t, c, UpdateLine{ItemID: updMilk, Quantity: qty(99)}, UpdateLine{ItemID: updRye, Quantity: qty(0)})
	if w := words(o); w[updMilk] != "capped at the maximum" || w[updRye] != "removed" {
		t.Errorf("words = %v", w)
	}
	o = runUpdate(t, c, UpdateLine{ItemID: updMilk, Quantity: qty(3)})
	if w := words(o); w[updMilk] != "updated" {
		t.Errorf("words = %v", w)
	}
}

func TestUpdateRemovingOneLineKeepsTheOthersAndBillsTheRest(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	before := runUpdate(t, c, UpdateLine{ItemID: updMilk, Quantity: qty(2)}, UpdateLine{ItemID: updRye, Quantity: qty(1)})
	after := runUpdate(t, c, UpdateLine{ItemID: updRye, Quantity: qty(0)})
	if len(after.Basket.Lines) != 1 || after.Basket.Lines[0].ID != updMilk || after.Basket.Lines[0].Quantity != 2 {
		t.Fatalf("basket = %+v, want the milk kept", after.Basket.Lines)
	}
	if !after.Basket.Priced || after.Basket.Total == nil || len(after.Basket.Bill) == 0 {
		t.Fatalf("no bill: %+v", after.Basket)
	}
	if before.Basket.Total == nil || before.Basket.Total.Amount == after.Basket.Total.Amount {
		t.Errorf("the bill did not change: %v then %v", before.Basket.Total, after.Basket.Total)
	}
	if after.Basket.Subtotal.Amount != "2.98" {
		t.Errorf("subtotal = %v, want 2.98", after.Basket.Subtotal)
	}
}

func TestUpdateSetsAnItemSoldByWeightInGrams(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	o := runUpdate(t, c, UpdateLine{ItemID: updApple, Grams: 700})
	if words(o)[updApple] != "added" || len(o.Basket.Lines) != 1 || o.Basket.Lines[0].Grams != 700 || o.Basket.Lines[0].Price.Amount != "2.30" {
		t.Errorf("answer = %+v", o)
	}
}

func TestUpdateSetsPiecesOfAnItemPricedByWeightAndShowsTheirWeight(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	o := runUpdate(t, c, UpdateLine{ItemID: updHen, Quantity: qty(2)})
	if words(o)[updHen] != "added" || len(o.Basket.Lines) != 1 || o.Basket.Lines[0].Quantity != 2 || o.Basket.Lines[0].Grams != 1800 || o.Basket.Lines[0].Price.Amount != "12.51" {
		t.Errorf("answer = %+v", o)
	}
}

func TestUpdateSaysTheStepOfAWeightThatIsBetweenTwo(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	o := runUpdate(t, c, UpdateLine{ItemID: updApple, Grams: 250})
	if !strings.Contains(words(o)[updApple], "steps of 100 g") || len(o.Basket.Lines) != 0 {
		t.Errorf("answer = %+v", o)
	}
}

func TestUpdateAnswersALinkRequestWhenTheAccountIsNotLinked(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{accountsFake: accountsFake{err: accounts.ErrNotLinked}})
	_, _, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(1)}}})
	if got := problemText(err, site); !strings.Contains(got, site) {
		t.Errorf("answer %q does not name the site", got)
	}
}

func TestUpdateRefusesAnEmptyOrOversizeRequestBeforeTouchingWolt(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	big := make([]UpdateLine, maxUpdateLines+1)
	for i := range big {
		big[i] = UpdateLine{ItemID: updMilk, Quantity: qty(1)}
	}
	for name, lines := range map[string][]UpdateLine{"none": nil, "too many": big} {
		if _, _, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: lines}); err == nil {
			t.Errorf("%s: no refusal", name)
		}
	}
	if o := runUpdate(t, c, big[:maxUpdateLines]...); len(o.Basket.Lines) != 1 {
		t.Errorf("a request at the limit gave basket %+v", o.Basket.Lines)
	}
}

// refusedQuote is a shop whose quote is refused, as when the token has just expired.
type refusedQuote struct{ realShop }

func (refusedQuote) Quote(context.Context, string, wolt.Basket, wolt.Address) (shop.Bill, error) {
	return shop.Bill{}, wolt.ErrUnauthorized
}

func TestUpdateReturnsARefusedQuoteInsteadOfAFalseCurrencyRefusal(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	c.d.Shop = refusedQuote{c.d.Shop.(realShop)}
	_, _, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(1)}}})
	if !errors.Is(err, wolt.ErrUnauthorized) {
		t.Fatalf("err = %v, want the refused token", err)
	}
}

func TestUpdateRetryStillSaysAddedForALineTheFirstAttemptAdded(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{twice: true})
	o := runUpdate(t, c, UpdateLine{ItemID: updMilk, Quantity: qty(2)})
	if words(o)[updMilk] != "added" || len(o.Basket.Lines) != 1 {
		t.Errorf("words %v lines %d", words(o), len(o.Basket.Lines))
	}
}

func TestUpdateRefusesAQuantityForAnItemSoldByWeightAndAnUnknownStore(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	o := runUpdate(t, c, UpdateLine{ItemID: updApple, Quantity: qty(3)})
	if words(o)[updApple] != "this item is sold by weight; give grams" || len(o.Basket.Lines) != 0 {
		t.Errorf("words %v lines %d", words(o), len(o.Basket.Lines))
	}
	_, _, err := updateBasket(t.Context(), c, UpdateIn{Store: "no-such-store", Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(1)}}})
	if got := problemText(err, site); !strings.Contains(got, "find_stores") {
		t.Errorf("answer %q", got)
	}
}

// failing answers the nth request (counted from 1) whose method and path suffix match with status.
func failing(method, suffix string, nth int32, status int) http.Handler {
	fake := devwolt.New(devwolt.Options{})
	var n atomic.Int32
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == method && strings.HasSuffix(r.URL.Path, suffix) && n.Add(1) == nth {
			w.WriteHeader(status)
			return
		}
		fake.ServeHTTP(w, r)
	})
}

func TestUpdateRetryAfterARefusedReadStillSaysWhatWasAddedAndRemoved(t *testing.T) {
	t.Parallel()
	// Reads of the basket: two for the first change, then before and after the second write.
	c := updEnvVia(t, &updAccounts{retry: true}, failing(http.MethodGet, "/pages/baskets", 4, http.StatusUnauthorized))
	runUpdate(t, c, UpdateLine{ItemID: updRye, Quantity: qty(1)})
	o := runUpdate(t, c, UpdateLine{ItemID: updMilk, Quantity: qty(1)}, UpdateLine{ItemID: updRye, Quantity: qty(0)})
	if w := words(o); w[updMilk] != "added" || w[updRye] != "removed" {
		t.Errorf("words = %v", w)
	}
}

func TestUpdateSaysTheChangeMayBeSavedOnlyWhenItMayBe(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		h     http.Handler
		saved bool
	}{
		"read after the write fails":  {failing(http.MethodGet, "/pages/baskets", 2, 500), true},
		"write gets no clear answer":  {failing(http.MethodPost, "/baskets", 1, 500), true},
		"write is refused":            {failing(http.MethodPost, "/baskets", 1, 400), false},
		"read before the write fails": {failing(http.MethodGet, "/pages/baskets", 1, 500), false},
	} {
		c := updEnvVia(t, &updAccounts{}, tc.h)
		_, _, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(1)}}})
		if got := problemText(err, site); err == nil || strings.Contains(got, "view_baskets") != tc.saved {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestUpdateEmptyingABasketSaysSoAndKeepsTheStoresNameAndLink(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	before := runUpdate(t, c, UpdateLine{ItemID: updMilk, Quantity: qty(1)})
	out, said, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(0)}}})
	if err != nil {
		t.Fatal(err)
	}
	b := out.(updateOut).Basket
	if b.Link != before.Basket.Link || b.Untrusted != before.Basket.Untrusted {
		t.Errorf("link %q name %q", b.Link, b.Untrusted.Name)
	}
	if !strings.Contains(b.Message, "empty") || !strings.Contains(said, b.Message) {
		t.Errorf("message %q said %q", b.Message, said)
	}
}

func TestUpdateLeavesAnItemWithChosenOptionsAloneAndSaysWhatToDo(t *testing.T) {
	t.Parallel()
	c := updEnv(t, &updAccounts{})
	line := wolt.WriteLine{ID: updMilk, Count: 1, Name: "Milk", Price: 149, Options: json.RawMessage(`[{"id":"x"}]`)}
	if err := c.d.Wolt.WriteBasket(t.Context(), c.d.Accounts.(*updAccounts).tok, northsideID, "EUR", []wolt.WriteLine{line}); err != nil {
		t.Fatal(err)
	}
	out, said, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: []UpdateLine{
		{ItemID: updMilk, Quantity: qty(2)}, {ItemID: updRye, Quantity: qty(1)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	o := out.(updateOut)
	w := words(o)
	if !strings.Contains(w[updMilk], "set it to 0") || !strings.Contains(said, w[updMilk]) || w[updRye] != "added" {
		t.Errorf("results %+v said %q", o.Results, said)
	}
	if len(o.Basket.Lines) != 2 || o.Basket.Lines[0].Quantity != 1 {
		t.Errorf("lines = %+v", o.Basket.Lines)
	}
}

// unlisted is the stand-in going on listing the baskets as they were before the first change.
func unlisted() http.Handler {
	fake := devwolt.New(devwolt.Options{})
	var first []byte
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/pages/baskets") {
			fake.ServeHTTP(w, r)
			return
		}
		if first == nil {
			rec := httptest.NewRecorder()
			fake.ServeHTTP(rec, r)
			first = rec.Body.Bytes()
		}
		_, _ = w.Write(first)
	})
}

func TestUpdateDoesNotCallTheBasketEmptyWhenWrittenLinesCannotBeReadBack(t *testing.T) {
	t.Parallel()
	c := updEnvVia(t, &updAccounts{}, unlisted())
	out, said, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(1)}}})
	if err != nil {
		t.Fatal(err)
	}
	o := out.(updateOut)
	if words(o)[updMilk] != "added" || strings.Contains(said, "empty") {
		t.Errorf("words %v said %q", words(o), said)
	}
	if o.Basket.Slug != updStore || o.Basket.Subtotal != (Money{}) {
		t.Errorf("basket %+v", o.Basket)
	}
	if !strings.Contains(o.Basket.Message, "view_baskets") || !strings.Contains(said, o.Basket.Message) {
		t.Errorf("message %q said %q", o.Basket.Message, said)
	}
}

// inCurrency is the stand-in with every answer's currency changed.
func inCurrency(code string) http.Handler {
	fake := devwolt.New(devwolt.Options{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		fake.ServeHTTP(rec, r)
		w.WriteHeader(rec.Code)
		_, _ = w.Write(bytes.ReplaceAll(rec.Body.Bytes(), []byte(`"currency":"EUR"`), []byte(`"currency":"`+code+`"`)))
	})
}

func TestABasketInAnUnknownCurrencyIsShownWithoutAmounts(t *testing.T) {
	t.Parallel()
	c := updEnvVia(t, &updAccounts{}, inCurrency("XXX"))
	o := runUpdate(t, c, UpdateLine{ItemID: updMilk, Quantity: qty(2)})
	if words(o)[updMilk] != "added" {
		t.Errorf("words = %v", words(o))
	}
	out, _, err := viewBaskets(t.Context(), c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	b := out.(viewOut).Baskets[0]
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Lines) != 1 || b.Priced || !strings.Contains(b.Message, "currency") || strings.Contains(string(data), `"amount"`) {
		t.Errorf("basket = %s", data)
	}
}

func TestUpdateAtAStoreThatGivesNoCurrencySaysSo(t *testing.T) {
	t.Parallel()
	fake := inCurrency("")
	var writes atomic.Int32
	c := updEnvVia(t, &updAccounts{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/order-xp/v1/baskets" {
			writes.Add(1)
		}
		fake.ServeHTTP(w, r)
	}))
	_, _, err := updateBasket(t.Context(), c, UpdateIn{Store: "northside-market", Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(1)}}})
	if err == nil {
		t.Fatalf("no error after %d write(s)", writes.Load())
	}
	said := problemText(err, site)
	if !strings.Contains(said, "currency") || !strings.Contains(said, "not changed") || writes.Load() != 0 ||
		causeClass(err) != "the store gave no currency" {
		t.Errorf("said %q, cause %q, %d write(s)", said, causeClass(err), writes.Load())
	}
}

func TestUpdateDoesNotSayUnchangedOnceSomethingWasWritten(t *testing.T) {
	t.Parallel()
	fake := devwolt.New(devwolt.Options{})
	var written, refused atomic.Bool
	c := updEnvVia(t, &updAccounts{retry: true}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		// The token is refused after the write, and the retry finds the store naming no currency.
		case written.Load() && strings.HasSuffix(r.URL.Path, "/pages/baskets") && refused.CompareAndSwap(false, true):
			w.WriteHeader(http.StatusUnauthorized)
		case refused.Load() && strings.HasSuffix(r.URL.Path, "/dynamic/"):
			rec := httptest.NewRecorder()
			fake.ServeHTTP(rec, r)
			_, _ = w.Write(bytes.ReplaceAll(rec.Body.Bytes(), []byte(`"currency":"EUR"`), []byte(`"currency":""`)))
		default:
			if r.Method == http.MethodPost && r.URL.Path == "/order-xp/v1/baskets" {
				written.Store(true)
			}
			fake.ServeHTTP(w, r)
		}
	}))
	_, _, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(1)}}})
	if got := problemText(err, site); err == nil || !strings.Contains(got, "currency") || strings.Contains(got, "not changed") ||
		!strings.Contains(got, "may already be saved") {
		t.Errorf("said %q", got)
	}
}

func TestAWoltRequestThatFailsIsNamedInTheAnswerAndTheLog(t *testing.T) {
	t.Parallel()
	view := func(c *Call) error { _, _, err := viewBaskets(t.Context(), c, viewIn{}); return err }
	clearAll := func(c *Call) error { _, _, err := clearBaskets(t.Context(), c, clearIn{All: true}); return err }
	update := func(c *Call) error {
		_, _, err := updateBasket(t.Context(), c, UpdateIn{Store: updStore, Lines: []UpdateLine{{ItemID: updMilk, Quantity: qty(1)}}})
		return err
	}
	for name, tc := range map[string]struct {
		method, path string
		nth          int32
		status       int
		run          func(*Call) error
		step         string
		refused      bool
		written      string // what says a sent write may have taken
	}{
		"view, the baskets fail":   {http.MethodGet, "/pages/baskets", 1, 503, view, "the baskets", false, ""},
		"clear, the baskets fail":  {http.MethodGet, "/pages/baskets", 1, 429, clearAll, "the baskets", false, ""},
		"update, the items fail":   {http.MethodPost, "/assortment/items", 1, 503, update, "the basket change", false, ""},
		"update, write is refused": {http.MethodPost, "/v1/baskets", 1, 400, update, "the basket change", true, ""},
		"update, write is unclear": {http.MethodPost, "/v1/baskets", 1, 503, update, "the basket change", false, "may already be saved"},
		"clear, delete is refused": {http.MethodPost, "/bulk/delete", 1, 400, clearAll, "the basket removal", true, ""},
		"clear, delete is unclear": {http.MethodPost, "/bulk/delete", 1, 503, clearAll, "the basket removal", false, "may already be removed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := updEnvVia(t, &updAccounts{}, failing(tc.method, tc.path, tc.nth, tc.status))
			if tc.path == "/bulk/delete" {
				runUpdate(t, c, UpdateLine{ItemID: updMilk, Quantity: qty(1)})
			}
			err := tc.run(c)
			if err == nil {
				t.Fatal("no error")
			}
			said := problemText(err, site)
			if !strings.Contains(said, tc.step) || strings.Contains(said, "refused") != tc.refused ||
				!strings.Contains(causeClass(err), tc.step+": ") || !strings.Contains(causeClass(err), strconv.Itoa(tc.status)) {
				t.Errorf("said %q, cause %q", said, causeClass(err))
			}
			if strings.Contains(said, "order_history") || !tc.refused && !strings.Contains(said, "Try again in a minute.") {
				t.Errorf("said %q", said)
			}
			if may := strings.Contains(said, "may already"); may != (tc.written != "") || !strings.Contains(said, tc.written) {
				t.Errorf("said %q", said)
			}
		})
	}
}

func TestUpdateReadsTheStorePageOnce(t *testing.T) {
	t.Parallel()
	wolts := devwolt.New(devwolt.Options{})
	var pages atomic.Int32
	c := updEnvVia(t, &updAccounts{}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/dynamic/") {
			pages.Add(1)
		}
		wolts.ServeHTTP(w, r)
	}))
	out := runUpdate(t, c, UpdateLine{ItemID: milkID, Quantity: qty(1)})
	if n := pages.Load(); n != 1 || !out.Basket.Priced {
		t.Errorf("%d store page reads, priced %v", n, out.Basket.Priced)
	}
}
