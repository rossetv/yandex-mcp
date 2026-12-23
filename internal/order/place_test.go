//go:build unported

package order

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const (
	northside = "8103c4446a50ecfeeda48265"
	milk      = "8d3adf81d8bd50a1bfaf646f"
	rye       = "5e7d0e5b5d71701d3c17a4ee"
	cornerID  = "415423f56be2c870389b5259"
	beer      = "3067f7b51f1016be633e471e"
	apples    = "975728d07beab410c9a8a69b"
	chicken   = "6b1f0d94c27e83a5f1d9063e"
)

// memAccounts is the account store and the session, in memory.
type memAccounts struct {
	mu  sync.Mutex
	rec accounts.Record
	tok string
}

func (m *memAccounts) WithSession(ctx context.Context, _ string, fn func(context.Context, string) error) error {
	return fn(ctx, m.tok)
}
func (m *memAccounts) Settings(context.Context, string) (accounts.Settings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rec.Settings, nil
}
func (m *memAccounts) Get(string) (accounts.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.rec
	r.Attempts = append([]accounts.Attempt(nil), r.Attempts...)
	return r, nil
}
func (m *memAccounts) Update(_ string, fn func(*accounts.Record) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fn(&m.rec)
}

func (m *memAccounts) attempts() []accounts.Attempt { r, _ := m.Get(""); return r.Attempts }

type pricer struct{ c *wolt.Client }

func (p pricer) Quote(ctx context.Context, tok string, b wolt.Basket, a wolt.Address) (shop.Bill, error) {
	return shop.Quote(ctx, p.c, tok, b, a)
}

type world struct {
	fake *devwolt.Server
	c    *wolt.Client
	acc  *memAccounts
	p    *Placer
	now  time.Time
	// beforeSend runs inside Purchase, just before the request is made.
	beforeSend func()
	// answer, when set, replaces Yandex Eats' answer to the order request (after the request is sent).
	answer *wolt.Outcome
	// lose makes an order request that went through answer unknown, keeping the order id.
	lose bool
	// deleteFails makes every basket removal fail; deleteRefused is what Yandex Eats refuses it with.
	deleteFails   bool
	deleteRefused error
	// lookupFails makes every look-up of an order's details fail.
	lookupFails bool
	// undated holds the stores and orders whose details give no payment time.
	undated map[string]bool
	// lookupErr is what the look-up of one order's details fails with.
	lookupErr map[string]error
	// storeless holds the orders the history lists without their store, nowhere those whose details
	// lack it too.
	storeless, nowhere map[string]bool
	// listedAs is the date the history writes for an order, in place of its own.
	listedAs map[string]string
}

func (w *world) Purchase(ctx context.Context, tok string, r wolt.PurchaseRequest) wolt.Outcome {
	if w.beforeSend != nil {
		w.beforeSend()
	}
	out := w.c.Purchase(ctx, tok, r)
	if w.answer != nil {
		return *w.answer
	}
	if w.lose {
		return wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: out.OrderID, Reason: "the answer was lost"}
	}
	return out
}
func (w *world) OrderByID(ctx context.Context, tok, id string) (*wolt.Tracking, error) {
	if w.lookupFails {
		return nil, &wolt.TransientError{Reason: "status 503"}
	}
	if err := w.lookupErr[id]; err != nil {
		return nil, err
	}
	t, err := w.c.OrderByID(ctx, tok, id)
	if err == nil && (w.undated[t.StoreID] || w.undated[id]) {
		t.PlacedAt = time.Time{}
	}
	if err == nil && w.nowhere[id] {
		t.StoreID = ""
	}
	return t, err
}
func (w *world) HistoryPage(ctx context.Context, tok string, limit int) ([]wolt.Order, bool, error) {
	hist, more, err := w.c.HistoryPage(ctx, tok, limit)
	for i := range hist {
		if w.storeless[hist[i].ID] {
			hist[i].StoreID = ""
		}
		if at, ok := w.listedAs[hist[i].ID]; ok {
			hist[i].Placed = at
		}
	}
	return hist, more, err
}
func (w *world) FailedOrders(ctx context.Context, tok string, since time.Time, limit int) ([]wolt.FailedOrder, error) {
	if w.lookupFails {
		return nil, &wolt.TransientError{Reason: "status 503"}
	}
	return w.c.FailedOrders(ctx, tok, since, limit)
}
func (w *world) DeleteBaskets(ctx context.Context, tok string, ids []string) error {
	if w.deleteRefused != nil {
		return w.deleteRefused
	}
	if w.deleteFails {
		return &wolt.TransientError{Reason: "status 503"}
	}
	return w.c.DeleteBaskets(ctx, tok, ids)
}

func newWorld(t *testing.T) *world {
	t.Helper()
	return newWorldVia(t, func(h http.Handler) http.Handler { return h })
}

// newWorldVia is newWorld with a hook in front of the dev Yandex Eats server.
func newWorldVia(t *testing.T, hook func(http.Handler) http.Handler) *world {
	t.Helper()
	fake := devwolt.New(devwolt.Options{})
	ts := httptest.NewServer(hook(fake))
	t.Cleanup(ts.Close)
	var opts []wolt.Option
	for _, h := range []wolt.Host{wolt.HostRestaurant, wolt.HostConsumer, wolt.HostAuth, wolt.HostPayment} {
		opts = append(opts, wolt.WithBaseURL(h, ts.URL))
	}
	opts = append(opts, wolt.WithOrdering(), wolt.WithLimiter(wolt.NewLimiter(1000, 1000, time.Now)))
	c := wolt.New(opts...)
	ctx := context.Background()
	tk, err := c.Refresh(ctx, devwolt.DevRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	addrs, err := c.DeliveryInfo(ctx, tk.Access)
	if err != nil || len(addrs) == 0 {
		t.Fatal(err)
	}
	limit := wolt.Money{Amount: 100000, Currency: "EUR"}
	acc := &memAccounts{tok: tk.Access, rec: accounts.Record{Settings: accounts.Settings{Ordering: true, Limit: &limit, AddressID: addrs[0].ID}}}
	w := &world{fake: fake, c: c, acc: acc, now: noon}
	qs := &Quotes{Now: func() time.Time { return w.now }, TTL: 2 * time.Hour}
	w.p = &Placer{
		Preparer: &Preparer{Accounts: acc, Wolt: c, Shop: pricer{c}, Quotes: qs},
		Wolt:     w, Attempts: acc, Now: func() time.Time { return w.now }, SendTimeout: 300 * time.Millisecond,
	}
	return w
}

func (w *world) fill(t *testing.T, store string, lines ...shop.Line) {
	t.Helper()
	slug := map[string]string{northside: "northside-market", cornerID: "corner-grocer"}[store]
	_, _, err := shop.Update(context.Background(), w.c, w.acc.tok, "acct", shop.Venue{ID: store, Slug: slug, Currency: "EUR"}, lines)
	if err != nil {
		t.Fatal(err)
	}
	// The basket was filled well before anything a test does next.
	w.fake.SetBasketTime(store, w.now.Add(-time.Hour))
}

// addRye is the person adding an item in the Yandex Eats app, now.
func (w *world) addRye(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	bs, err := w.c.Baskets(ctx, w.acc.tok)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := shop.FindBasket(bs, northside)
	lines := []wolt.WriteLine{{ID: rye, Name: "Rye bread", Count: 1, Price: 275}}
	for _, l := range b.Items {
		lines = append(lines, l.WriteLine())
	}
	if err := w.c.WriteBasket(ctx, w.acc.tok, northside, "EUR", lines); err != nil {
		t.Fatal(err)
	}
	w.fake.SetBasketTime(northside, w.now)
}

// clear is the person removing the basket at the store.
func (w *world) clear(t *testing.T, store string) {
	t.Helper()
	bs, err := w.c.Baskets(context.Background(), w.acc.tok)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := shop.FindBasket(bs, store)
	if err := w.c.DeleteBaskets(context.Background(), w.acc.tok, []string{b.ID}); err != nil {
		t.Fatal(err)
	}
}

func (w *world) prepare(t *testing.T, store string) Quote {
	t.Helper()
	q, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: store})
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func (w *world) basketLeft(t *testing.T, store string) bool {
	t.Helper()
	bs, err := w.c.Baskets(context.Background(), w.acc.tok)
	if err != nil {
		t.Fatal(err)
	}
	_, ok := shop.FindBasket(bs, store)
	return ok
}

// milkOrder fills a basket big enough to pay no small-order fee and prepares it.
func (w *world) milkOrder(t *testing.T) Quote {
	t.Helper()
	w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
	return w.prepare(t, northside)
}

func (w *world) place(q Quote) (Result, error) {
	return w.p.Place(context.Background(), "acct", q.Code, q.StoreID, q.Total)
}

func TestPlaceOrdersOnceAndRemovesTheBasket(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	res, err := w.place(q)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusPlaced || res.OrderID == "" || res.Charged != q.Total || res.Tracking == "" || len(res.Notes) == 0 {
		t.Fatalf("result = %+v", res)
	}
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}
	if w.basketLeft(t, northside) {
		t.Fatal("the basket is still there after the order")
	}
	if a := w.acc.attempts(); len(a) != 1 || a[0].State != accounts.AttemptPlaced || a[0].OrderID != res.OrderID {
		t.Fatalf("attempts = %+v", a)
	}
}

func TestABasketUnderTheSmallOrderAmountIsOrderedWithItsFee(t *testing.T) {
	w := newWorld(t)
	w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 1})
	q := w.prepare(t, northside)
	if q.Bill.Short.Amount == 0 {
		t.Fatalf("the basket is not a small order: %+v", q.Bill)
	}
	var fee, sum int64
	for _, r := range q.Bill.Checkout.Rows {
		if r.Label == "Small order fee" {
			fee = r.Amount.Amount
		}
		if r.Label != "Total" {
			sum += r.Amount.Amount
		}
	}
	if fee == 0 || sum != q.Total.Amount {
		t.Fatalf("fee %d, rows add up to %d, total %+v", fee, sum, q.Total)
	}
	res, err := w.place(q)
	if err != nil || res.Status != StatusPlaced || res.Charged != q.Total {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}
}

func TestUsingTheCodeAgainReturnsTheFirstResultAndSendsNothing(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	first, err := w.place(q)
	if err != nil {
		t.Fatal(err)
	}
	again, err := w.place(q)
	if err != nil || again.OrderID != first.OrderID || again.Status != StatusPlaced || !again.Reused || first.Reused {
		t.Fatalf("again = %+v, %v", again, err)
	}
	if _, err := w.p.Place(context.Background(), "acct", q.Code, cornerID, q.Total); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a used code asked for at another store: %v", err)
	}
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}
}

func TestTwoPlacesWithOneCodeAtOnceSendOneOrder(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = w.place(q)
		}()
	}
	wg.Wait()
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}
}

func TestAnAttemptIsOnRecordAsSendingBeforeTheRequestGoes(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	var during []accounts.Attempt
	w.beforeSend = func() { during = w.acc.attempts() }
	if _, err := w.place(q); err != nil {
		t.Fatal(err)
	}
	if len(during) != 1 || during[0].State != accounts.AttemptSending {
		t.Fatalf("attempts while sending = %+v", during)
	}
}

func TestACancelledCallerDoesNotCutTheOrderShort(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	ctx, cancel := context.WithCancel(context.Background())
	w.beforeSend = cancel
	res, err := w.p.Place(ctx, "acct", q.Code, q.StoreID, q.Total)
	if err != nil || res.Status != StatusPlaced {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if a := w.acc.attempts(); len(a) != 1 || a[0].State != accounts.AttemptPlaced {
		t.Fatalf("attempts = %+v", a)
	}
	if w.basketLeft(t, northside) {
		t.Fatal("the basket was not removed")
	}
}

func TestACardConfirmationIsLeftToTheAppAndNotRetried(t *testing.T) {
	want := map[devwolt.PurchaseMode]string{devwolt.PurchaseCardConfirmation: StatusUnknown, devwolt.PurchaseRefused: StatusNeedsApp}
	for mode, status := range want {
		w := newWorld(t)
		w.fake.SetPurchaseMode(mode)
		q := w.milkOrder(t)
		res, err := w.place(q)
		if err != nil || res.Status != status || res.Reason == "" {
			t.Fatalf("mode %d: %+v, %v", mode, res, err)
		}
		if mode == devwolt.PurchaseCardConfirmation && !strings.Contains(strings.Join(res.Notes, " "), "check the Yandex Eats app") {
			t.Fatalf("an unknown order does not send the person to the Yandex Eats app: %v", res.Notes)
		}
		if again, _ := w.place(q); again.Status != status {
			t.Fatalf("mode %d: again = %+v", mode, again)
		}
		if n := len(w.fake.Purchases()); n != 1 {
			t.Fatalf("mode %d: %d purchases", mode, n)
		}
		if !w.basketLeft(t, northside) {
			t.Fatalf("mode %d: the basket went", mode)
		}
	}
}

func TestAFailedPaymentSaysWhyAndWhichOrderAndKeepsTheBasket(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseUnpaid)
	res, err := w.place(w.milkOrder(t))
	notes := strings.Join(res.Notes, " ")
	if err != nil || res.Status != StatusNeedsApp || res.OrderID != "" || res.Reason != "failed to process card: Payment authorization failed" ||
		!strings.Contains(notes, "number 512") || !strings.Contains(notes, "devpay") || !strings.Contains(notes, "do not simply try again") {
		t.Fatalf("%+v, %v", res, err)
	}
	if a := w.acc.attempts(); len(a) != 1 || a[0].State != accounts.AttemptFailed || !w.basketLeft(t, northside) {
		t.Fatalf("attempts = %+v", a)
	}
}

// Another order's failed payment, or one that cannot be looked up, says nothing of this one.
func TestAFailedOrderIsExplainedOnlyByItsOwnPayment(t *testing.T) {
	for name, set := range map[string]func(*world){
		"another store": func(w *world) { w.fake.AddOrder(cornerID, map[string]int{beer: 6}, devwolt.StatusUnpaid, time.Now()) },
		"another total": func(w *world) { w.fake.AddOrder(northside, map[string]int{milk: 7}, devwolt.StatusUnpaid, time.Now()) },
		"an earlier order": func(w *world) {
			w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusUnpaid, noon.Add(-time.Hour))
		},
		"no look-up": func(w *world) {
			w.fake.SetPurchaseMode(devwolt.PurchaseUnpaid)
			w.lookupFails = true
		},
	} {
		w := newWorld(t)
		w.fake.SetPurchaseMode(devwolt.PurchaseRefused)
		q := w.milkOrder(t)
		set(w)
		res, err := w.place(q)
		if err != nil || res.Status != StatusNeedsApp || strings.Contains(strings.Join(res.Notes, " "), "512") {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
}

func TestEveryOrderOfALoginIsSentFromTheSameDevice(t *testing.T) {
	l := newTwoLogins(t)
	device := func(from *devwolt.Server) string {
		t.Helper()
		if res, err := l.place(l.milkOrder(t)); err != nil || res.Status != StatusPlaced {
			t.Fatalf("%+v, %v", res, err)
		}
		var body struct {
			Device string `json:"ravelin_device_id"`
		}
		sent := from.Purchases()
		if err := json.Unmarshal(sent[len(sent)-1], &body); err != nil || !strings.HasPrefix(body.Device, "rjs-") {
			t.Fatalf("device %q, %v", body.Device, err)
		}
		l.now = l.now.Add(48 * time.Hour)
		return body.Device
	}
	first := device(l.fake)
	if again := device(l.fake); again != first {
		t.Errorf("the second order came from %s, the first from %s", again, first)
	}
	l.link(l.two)
	if other := device(l.other); other == first {
		t.Error("two logins share a device")
	}
	l.link(l.anotherOne)
	if back := device(l.fake); back != first {
		t.Errorf("after linking the first login again the device is %s, not %s", back, first)
	}
}

func TestAChangedBasketIsNotOrdered(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	w.fill(t, northside, shop.Line{ItemID: rye, Quantity: 1})
	if _, err := w.place(q); !errors.Is(err, ErrChanged) {
		t.Fatalf("err = %v", err)
	}
	if n := len(w.fake.Purchases()); n != 0 {
		t.Fatalf("%d purchases", n)
	}
	if _, err := w.place(q); err == nil || len(w.fake.Purchases()) != 0 {
		t.Fatal("the spent code placed an order")
	}
}

func TestAnOrderAboveTheLimitOrWithTheWrongTotalIsNotOrdered(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	wrong := q.Total
	wrong.Amount--
	if _, err := w.p.Place(context.Background(), "acct", q.Code, q.StoreID, wrong); !errors.Is(err, ErrMismatch) {
		t.Fatalf("err = %v", err)
	}
	if _, err := w.p.Place(context.Background(), "acct", q.Code, cornerID, q.Total); err == nil {
		t.Fatal("ordered at another store")
	}
	low := wolt.Money{Amount: 500, Currency: "EUR"}
	w.acc.rec.Settings.Limit = &low
	if _, err := w.place(q); err == nil {
		t.Fatal("ordered above the limit")
	} else if _, ok := IsRefusal(err); !ok {
		t.Fatalf("err = %v", err)
	}
	if n := len(w.fake.Purchases()); n != 0 {
		t.Fatalf("%d purchases", n)
	}
}

func TestRestrictedItemsAreListedAndTravelWithTheOrder(t *testing.T) {
	w := newWorld(t)
	w.fill(t, cornerID, shop.Line{ItemID: beer, Quantity: 6})
	q := w.prepare(t, cornerID)
	found := false
	for _, a := range q.Acknowledgments {
		found = found || bytes.Contains([]byte(a), []byte("Lager beer"))
	}
	if !found {
		t.Fatalf("acknowledgments = %v", q.Acknowledgments)
	}
	if _, err := w.place(q); err != nil {
		t.Fatal(err)
	}
	if got := w.fake.Purchases(); len(got) != 1 || !bytes.Contains(got[0], []byte(`"type":"alcohol"`)) {
		t.Fatalf("purchase body lacks the restriction: %q", got)
	}
}

func TestAWeighedItemIsOrderedByItsWeightForTheTotalWithTheHold(t *testing.T) {
	w := newWorld(t)
	w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8}, shop.Line{ItemID: apples, Grams: 700})
	q := w.prepare(t, northside)
	var sum, held int64
	for _, r := range q.Bill.Checkout.Rows {
		switch r.Label {
		case "Total":
		case "Reserved for weight-based items":
			held = r.Amount.Amount
			fallthrough
		default:
			sum += r.Amount.Amount
		}
	}
	if held != 46 || q.Total.Amount != sum {
		t.Fatalf("held %d, total %d of rows adding up to %d", held, q.Total.Amount, sum)
	}
	res, err := w.place(q)
	if err != nil || res.Status != StatusPlaced {
		t.Fatalf("%+v, %v", res, err)
	}
	if w.basketLeft(t, northside) {
		t.Error("the basket is still there after the order")
	}
	var body struct {
		EndAmount int64 `json:"end_amount"`
		Items     []struct {
			ID        string          `json:"id"`
			Count     int             `json:"count"`
			BasePrice int64           `json:"baseprice"`
			EndAmount int64           `json:"end_amount"`
			Weight    json.RawMessage `json:"weighted_item_info"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.fake.Purchases()[0], &body); err != nil {
		t.Fatal(err)
	}
	if body.EndAmount != q.Total.Amount || len(body.Items) != 2 {
		t.Fatalf("body = %+v", body)
	}
	for _, it := range body.Items {
		if it.ID != apples {
			if it.Weight != nil {
				t.Errorf("an item sold by the piece carries a weight: %s", it.Weight)
			}
			continue
		}
		want := `{"count":1,"purchased_weight_in_grams":700,"weighted_item_input_type":"grams","price_per_kg":329,"grams_per_step":100}`
		if it.Count != 1 || it.BasePrice != 329 || it.EndAmount != 230 || string(it.Weight) != want {
			t.Errorf("apples = %+v, weight %s", it, it.Weight)
		}
	}
}

func TestAnItemPricedByWeightButBoughtByThePieceIsOrderedAsPieces(t *testing.T) {
	w := newWorld(t)
	w.fill(t, northside, shop.Line{ItemID: chicken, Quantity: 2})
	q := w.prepare(t, northside)
	if res, err := w.place(q); err != nil || res.Status != StatusPlaced {
		t.Fatalf("%+v, %v", res, err)
	}
	var body struct {
		Items []struct {
			Count     int             `json:"count"`
			BasePrice int64           `json:"baseprice"`
			EndAmount int64           `json:"end_amount"`
			Weight    json.RawMessage `json:"weighted_item_info"`
		} `json:"items"`
	}
	if err := json.Unmarshal(w.fake.Purchases()[0], &body); err != nil || len(body.Items) != 1 {
		t.Fatalf("%v, body = %+v", err, body)
	}
	want := `{"count":2,"purchased_weight_in_grams":1800,"weighted_item_input_type":"number_of_items","price_per_kg":695,"grams_per_step":900}`
	if it := body.Items[0]; it.Count != 1 || it.BasePrice != 695 || it.EndAmount != 1251 || string(it.Weight) != want {
		t.Errorf("chicken = %+v, weight %s", it, it.Weight)
	}
}

// A basket keeps the price that a line was added at.
func TestAWeighedItemIsOrderedAtTheStoresPriceAndNotTheBaskets(t *testing.T) {
	w := newWorld(t)
	err := w.c.WriteBasket(context.Background(), w.acc.tok, northside, "EUR", []wolt.WriteLine{
		{ID: milk, Name: "Milk", Count: 8, Price: 8 * 149},
		{ID: apples, Name: "Apples", Count: 1, Price: 150, Weighted: &wolt.WeightedInfo{Count: 1, PurchasedGrams: 700}},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.fake.SetBasketTime(northside, w.now.Add(-time.Hour))
	q := w.prepare(t, northside)
	if got := q.Bill.Checkout.Rows[0].Amount.Amount; got != 8*149+230 || q.Bill.Subtotal.Amount != got {
		t.Errorf("billed %d for the items, shown as %d", got, q.Bill.Subtotal.Amount)
	}
	if _, err := w.place(q); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(w.fake.Purchases()[0], []byte(`"baseprice":329,"end_amount":230,`)) {
		t.Errorf("purchase = %s", w.fake.Purchases()[0])
	}
	if w.basketLeft(t, northside) {
		t.Error("the basket is still there after the order")
	}
}

func TestAWeighedBasketWhoseWeightChangedIsNotOrdered(t *testing.T) {
	w := newWorld(t)
	w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8}, shop.Line{ItemID: apples, Grams: 700})
	q := w.prepare(t, northside)
	w.fill(t, northside, shop.Line{ItemID: apples, Grams: 800})
	if _, err := w.place(q); !errors.Is(err, ErrChanged) {
		t.Fatalf("another weight than was agreed to: %v", err)
	}
	if n := len(w.fake.Purchases()); n != 0 {
		t.Fatalf("%d purchases", n)
	}
}

func TestThePurchaseCarriesTheBillAndTheItemFieldsWoltGave(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	if _, err := w.place(q); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Items         []json.RawMessage `json:"items"`
		DeliveryPrice int64             `json:"delivery_price"`
		BagFee        int64             `json:"bag_fee"`
		PreEstimate   string            `json:"client_pre_estimate"`
		Links         struct {
			ReturnURL string `json:"return_url"`
		} `json:"payment_links"`
		Shadow struct {
			DeliveryPrice int64 `json:"delivery_price"`
			BagFee        int64 `json:"bag_fee"`
		} `json:"price_shadowing"`
	}
	if err := json.Unmarshal(w.fake.Purchases()[0], &body); err != nil {
		t.Fatal(err)
	}
	var bill struct {
		DeliveryPrice int64 `json:"delivery_price"`
		BagFee        int64 `json:"bag_fee"`
	}
	_ = json.Unmarshal(q.Bill.Checkout.PurchaseValidation, &bill)
	if bill.DeliveryPrice == 0 || body.DeliveryPrice != bill.DeliveryPrice || body.Shadow.DeliveryPrice != bill.DeliveryPrice {
		t.Fatalf("delivery price %d, the bill says %d", body.DeliveryPrice, bill.DeliveryPrice)
	}
	if bill.BagFee == 0 || body.BagFee != bill.BagFee || body.Shadow.BagFee != bill.BagFee {
		t.Fatalf("bag fee %d and %d, the bill says %d", body.BagFee, body.Shadow.BagFee, bill.BagFee)
	}
	if body.PreEstimate == "" || !strings.HasPrefix(body.Links.ReturnURL, "https://wolt.com/en/") ||
		!strings.HasSuffix(body.Links.ReturnURL, "/venue/northside-market/checkout") {
		t.Fatalf("estimate %q, return url %q", body.PreEstimate, body.Links.ReturnURL)
	}

	want, err := os.ReadFile("../wolt/testdata/purchase_request.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Items json.RawMessage `json:"items"`
	}
	_ = json.Unmarshal(want, &golden)
	got, _ := json.Marshal(map[string]any{"items": body.Items})
	wantItems, _ := json.Marshal(map[string]any{"items": golden.Items})
	if diff, err := shapeDiff(got, wantItems); err != nil || len(diff) > 0 {
		t.Fatalf("items differ from the web app's: %v, %v", diff, err)
	}
	var item map[string]any
	_ = json.Unmarshal(body.Items[0], &item)
	for _, k := range []string{"checksum", "vat_category_code", "vat_percentage_decimal", "baseprice", "original_price", "vat_percentage"} {
		if v, _ := item[k]; v == nil || v == "" || v == float64(0) {
			t.Fatalf("item has no %s: %v", k, item)
		}
	}
	if tags, _ := item["product_hierarchy_tags"].([]any); len(tags) == 0 {
		t.Fatalf("item has no hierarchy tags: %v", item)
	}
}

// shapeDiff lists the keys in which two JSON bodies differ, ignoring the values.
func shapeDiff(got, want []byte) ([]string, error) {
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(want, &w); err != nil {
		return nil, err
	}
	var out []string
	var walk func(path string, g, w any)
	walk = func(path string, g, w any) {
		switch gv := g.(type) {
		case map[string]any:
			wv, ok := w.(map[string]any)
			if !ok {
				return
			}
			for k, v := range gv {
				if x, ok := wv[k]; ok {
					walk(path+"."+k, v, x)
				} else {
					out = append(out, path+"."+k+": not in want")
				}
			}
			for k := range wv {
				if _, ok := gv[k]; !ok {
					out = append(out, path+"."+k+": missing")
				}
			}
		case []any:
			if wv, ok := w.([]any); ok && len(gv) > 0 && len(wv) > 0 {
				walk(path+"[]", gv[0], wv[0])
			}
		}
	}
	walk("", g, w)
	return out, nil
}

func TestAttemptsStayBounded(t *testing.T) {
	w := newWorld(t)
	for i := range 50 {
		w.acc.rec.Attempts = append(w.acc.rec.Attempts, accounts.Attempt{
			Key: "old" + string(rune('a'+i%26)), Store: cornerID, State: accounts.AttemptPlaced,
			StartedAt: noon.Add(-30 * 24 * time.Hour), FinishedAt: noon.Add(-30 * 24 * time.Hour)})
	}
	q := w.milkOrder(t)
	if _, err := w.place(q); err != nil {
		t.Fatal(err)
	}
	if a := w.acc.attempts(); len(a) != 1 {
		t.Fatalf("%d attempts kept", len(a))
	}
}

// restart is the server starting again on the same account store: the codes are gone, and an
// attempt left sending is unknown.
func (w *world) restart() {
	accounts.MarkStaleSending(&w.acc.rec, w.now)
	old := w.p
	w.p = &Placer{
		Preparer: &Preparer{Accounts: old.Preparer.Accounts, Wolt: old.Preparer.Wolt, Shop: old.Preparer.Shop,
			Quotes: &Quotes{Now: func() time.Time { return w.now }, TTL: 2 * time.Hour}},
		Wolt: w, Attempts: w.acc, Now: old.Now, SendTimeout: old.SendTimeout,
	}
}

func (w *world) resolve(ordered bool) (Result, error) {
	return w.p.Resolve(context.Background(), "acct", northside, ordered, "a receipt email from Yandex Eats")
}

func refusedAs(t *testing.T, err error, verb string, words ...string) {
	t.Helper()
	ref, ok := IsRefusal(err)
	if !ok || !strings.HasPrefix(ref.Error(), verb+":") {
		t.Fatalf("err = %v, want a refusal %q", err, verb)
	}
	for _, s := range words {
		if !strings.Contains(err.Error(), s) {
			t.Fatalf("refusal %q lacks %q", err, s)
		}
	}
}

func TestAnOrderOfUnknownOutcomeBlocksTheStoreUntilItIsResolved(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	q := w.milkOrder(t)
	if res, err := w.place(q); err != nil || res.Status != StatusUnknown || !w.basketLeft(t, northside) {
		t.Fatalf("result = %+v, %v", res, err)
	}
	w.fake.SetPurchaseMode(devwolt.PurchaseOK)
	w.now = noon.Add(48 * time.Hour)

	// No new code is given, and the used one answers as before, without a request.
	_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
	refusedAs(t, err, VerbPrepare, "2026-01-05 12:00 UTC", "resolve_order", "order_history")
	if again, err := w.place(q); err != nil || again.Status != StatusUnknown {
		t.Fatalf("again = %+v, %v", again, err)
	}
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}

	if _, err := w.resolve(false); err != nil {
		t.Fatal(err)
	}
	if a := w.acc.attempts(); a[0].State != accounts.AttemptFailed || a[0].Evidence != "a receipt email from Yandex Eats" {
		t.Fatalf("attempts = %+v", a)
	}
	if res, err := w.place(w.prepare(t, northside)); err != nil || res.Status != StatusPlaced {
		t.Fatalf("after resolving: %+v, %v", res, err)
	}
}

func TestResolvingAsOrderedRecordsTheOrderAndRemovesTheBasket(t *testing.T) {
	w := newWorld(t)
	w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown}
	q := w.milkOrder(t)
	if _, err := w.place(q); err != nil {
		t.Fatal(err)
	}
	w.answer = nil
	res, err := w.resolve(true)
	// The record keeps no charge, so the agreed total is given as that and as nothing else.
	if err != nil || res.Status != StatusPlaced || res.Charged != (wolt.Money{}) || res.Agreed != q.Total ||
		!strings.Contains(strings.Join(res.Notes, " "), "agreed total was "+moneyText(q.Total)) {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if a := w.acc.attempts(); a[0].State != accounts.AttemptPlaced || a[0].BasketPending {
		t.Fatalf("attempts = %+v", a)
	}
	if w.basketLeft(t, northside) || !strings.Contains(strings.Join(res.Notes, " "), "basket it was made from was removed") {
		t.Fatalf("the basket of an order that went through is still there, or nothing says it went: %q", res.Notes)
	}
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}
}

func TestResolvingAsNotOrderedLooksAtTheHistoryForALaterLiveOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		placed  time.Time
		status  string
		refused bool
	}{
		"a live order after the attempt started":           {noon.Add(time.Minute), devwolt.StatusReceived, true},
		"an order long before it":                          {noon.Add(-time.Hour), devwolt.StatusReceived, false},
		"an order Yandex Eats dates minutes before it":     {noon.Add(-9 * time.Minute), devwolt.StatusReceived, true},
		"a cancelled order after the attempt":              {noon.Add(time.Minute), "cancelled", false},
		"a rejected order after the attempt":               {noon.Add(time.Minute), "rejected", false},
		"an unpaid order after the attempt":                {noon.Add(time.Minute), "deferred_payment_failed", false},
		"a status that is not one Yandex Eats is known by": {noon.Add(time.Minute), "mystery", true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			if _, err := w.place(w.milkOrder(t)); err != nil {
				t.Fatal(err)
			}
			id := w.fake.AddOrder(northside, map[string]int{milk: 8}, tc.status, tc.placed)
			w.now = noon.Add(notOrderedAfter)
			_, err := w.resolve(false)
			if !tc.refused {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			refusedAs(t, err, VerbResolve, id)
			if a := w.acc.attempts(); a[0].State != accounts.AttemptUnknown {
				t.Fatalf("attempts = %+v", a)
			}
		})
	}
}

func TestACancelledNewestOrderDoesNotHideALiveOneBeforeIt(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	live := w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon.Add(time.Minute))
	w.fake.AddOrder(northside, map[string]int{milk: 8}, "cancelled", noon.Add(2*time.Minute))
	w.now = noon.Add(notOrderedAfter)
	_, err := w.resolve(false)
	refusedAs(t, err, VerbResolve, live)
}

func TestALaterOrderIsHandedBackToThePersonWithTheSafeChoice(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon.Add(time.Minute))
	w.now = noon.Add(notOrderedAfter)
	_, err := w.resolve(false)
	refusedAs(t, err, VerbResolve, "ask the person", "card transaction", "lower than the one agreed", "never sends anything", "safe choice")
}

func TestNotOrderedWaitsTenMinutesFromTheStartButOrderedDoesNot(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	w.now = noon.Add(notOrderedAfter - time.Second)
	_, err := w.resolve(false)
	refusedAs(t, err, VerbResolve, "12:10 UTC", "ordered at any time")
	if a := w.acc.attempts(); a[0].State != accounts.AttemptUnknown {
		t.Fatalf("attempts = %+v", a)
	}

	w.now = noon.Add(notOrderedAfter)
	if _, err := w.resolve(false); err != nil {
		t.Fatalf("at ten minutes: %v", err)
	}

	// An order that went through is recorded at once.
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.resolve(true); err != nil {
		t.Fatalf("ordered at once: %v", err)
	}
}

func TestABasketIdOfAnOrderedBasketThatIsGoneIsANewBasket(t *testing.T) {
	s := newSim()
	st := s.shops[0]
	ctx := context.Background()
	s.placeNew(t, ctx, st)
	if s.purchases != 1 || len(s.baskets) != 1 {
		t.Fatalf("purchases = %d, baskets = %d", s.purchases, len(s.baskets))
	}
	s.refill(st, true)
	s.placeNew(t, ctx, st)
	if s.purchases != 2 {
		t.Fatalf("%d purchases: the new basket with the old id was not ordered", s.purchases)
	}
}

func TestABasketOrderedAtAnotherStoreThatMayStillBeThereRefusesAtPrepare(t *testing.T) {
	s := newSim()
	other := s.shops[1]
	st := s.shops[0]
	s.acc.rec.Attempts = append(s.acc.rec.Attempts, accounts.Attempt{Key: "k", Store: other.id, BasketID: s.baskets[0].ID,
		State: accounts.AttemptPlaced, BasketPending: true, StartedAt: noon, FinishedAt: noon})
	_, err := s.p.Prepare(context.Background(), "acc", shop.Venue{ID: st.id})
	refusedAs(t, err, VerbPrepare, "already placed", "clear that basket in the Yandex Eats app")
}

func TestResolvingWithNothingUnclearIsRefused(t *testing.T) {
	w := newWorld(t)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	for _, ordered := range []bool{true, false} {
		_, err := w.resolve(ordered)
		refusedAs(t, err, VerbResolve, "check order_history and the Yandex Eats app before ordering here again")
	}
	if a := w.acc.attempts(); len(a) != 1 || a[0].State != accounts.AttemptPlaced {
		t.Fatalf("attempts = %+v", a)
	}
}

func TestAnUnclearOrderThatWasNotPaidIsSettledAsNotOrdered(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown,
		OrderID: w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusUnpaid, noon.Add(time.Second))}
	if res, err := w.place(w.milkOrder(t)); err != nil || res.Status != StatusUnknown {
		t.Fatalf("%+v, %v", res, err)
	}
	w.prepare(t, northside)
	if a := w.acc.attempts(); a[0].State != accounts.AttemptFailed || !w.basketLeft(t, northside) {
		t.Fatalf("attempts = %+v", a)
	}
}

func TestAnOrderWoltNamedIsSettledByItsDetails(t *testing.T) {
	w := newWorld(t)
	w.lose = true
	q := w.milkOrder(t)
	res, err := w.place(q)
	if err != nil || res.Status != StatusUnknown || res.OrderID == "" {
		t.Fatalf("result = %+v, %v", res, err)
	}
	w.lose = false
	// The order exists: preparing again settles it as placed and removes its basket, so nothing is left to order.
	_, err = w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
	refusedAs(t, err, VerbPrepare, "no basket")
	if a := w.acc.attempts(); a[0].State != accounts.AttemptPlaced || a[0].OrderID != res.OrderID || a[0].BasketPending {
		t.Fatalf("attempts = %+v", a)
	}
	if again, err := w.place(q); err != nil || again.Status != StatusPlaced || again.OrderID != res.OrderID {
		t.Fatalf("again = %+v, %v", again, err)
	}
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}
}

func TestAnOrderWoltNamedAtAnotherStoreIsNotTakenForThisOne(t *testing.T) {
	w := newWorld(t)
	other := w.fake.AddOrder(cornerID, map[string]int{beer: 1}, devwolt.StatusReceived, noon)
	w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: other}
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	w.answer = nil
	_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
	refusedAs(t, err, VerbPrepare, other, "resolve_order")
	if a := w.acc.attempts(); a[0].State != accounts.AttemptUnknown || !w.basketLeft(t, northside) {
		t.Fatalf("attempts = %+v", a)
	}
}

func TestAPlacedOrderWhoseAnswerWasLostIsAnsweredFromTheRecordAfterARestart(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	first, err := w.place(q)
	if err != nil || first.Status != StatusPlaced {
		t.Fatalf("first = %+v, %v", first, err)
	}
	w.restart()
	again, err := w.place(q)
	if err != nil || again.Status != StatusPlaced || again.OrderID != first.OrderID || again.Tracking == "" {
		t.Fatalf("after the restart: %+v, %v", again, err)
	}
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}
}

func TestACodeUsedAgainTellsWhatIsLeftInTheStoresBasket(t *testing.T) {
	t.Parallel()
	again := func(t *testing.T, w *world, q Quote) (Result, int) {
		t.Helper()
		w.now = noon.Add(5 * time.Minute)
		res, err := w.place(q)
		if err != nil || res.Status != StatusPlaced || !res.Reused || res.Earlier != "" {
			t.Fatalf("result = %+v, %v", res, err)
		}
		return res, strings.Count(strings.Join(res.Notes, " "), anotherBasket)
	}
	t.Run("the paid basket, until it is gone", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		q := w.milkOrder(t)
		w.unclearOrder(t, q)
		w.addRye(t)
		if res, others := again(t, w, q); !res.BasketLeft || others != 0 {
			t.Errorf("result = %+v", res)
		}
		w.clear(t, northside)
		if res, others := again(t, w, q); res.BasketLeft || others != 0 {
			t.Errorf("once it is gone: %+v", res)
		}
	})
	t.Run("another basket", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		q := w.milkOrder(t)
		w.unclearOrder(t, q)
		w.clear(t, northside)
		w.addRye(t)
		if res, others := again(t, w, q); res.BasketLeft || others != 1 {
			t.Errorf("result = %+v", res)
		}
	})
	t.Run("nothing, though its removal could not be recorded", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		q := w.milkOrder(t)
		w.deleteFails = true
		if res, err := w.place(q); err != nil || !res.BasketLeft {
			t.Fatalf("result = %+v, %v", res, err)
		}
		w.deleteFails = false
		store := &flakyStore{memAccounts: w.acc}
		store.arm()
		w.p.Attempts = store
		if res, _ := again(t, w, q); res.BasketLeft || w.basketLeft(t, northside) {
			t.Errorf("result = %+v", res)
		}
	})
}

func TestABasketThatCannotBeRemovedBlocksTheStoreUntilItIsGone(t *testing.T) {
	w := newWorld(t)
	w.deleteFails = true
	res, err := w.place(w.milkOrder(t))
	if err != nil || res.Status != StatusPlaced || !strings.Contains(strings.Join(res.Notes, " "), "basket could not be removed") {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if a := w.acc.attempts(); !a[0].BasketPending {
		t.Fatalf("attempts = %+v", a)
	}
	_, err = w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
	refusedAs(t, err, VerbPrepare, res.OrderID, "basket")
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}

	// The person clears it in the app and fills a new one: ordering is open again.
	bs, _ := w.c.Baskets(context.Background(), w.acc.tok)
	b, _ := shop.FindBasket(bs, northside)
	if err := w.c.DeleteBaskets(context.Background(), w.acc.tok, []string{b.ID}); err != nil {
		t.Fatal(err)
	}
	w.milkOrder(t)
	if a := w.acc.attempts(); a[0].BasketPending {
		t.Fatalf("attempts = %+v", a)
	}
}

var wayOut = []string{"changed since", "clear_baskets", "call prepare_order once while the store has no basket"}

func TestABasketTheSentOrderDoesNotCoverIsKept(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.beforeSend = func() { w.addRye(t) }
	res, err := w.place(w.milkOrder(t))
	w.beforeSend = nil
	if err != nil || res.Status != StatusPlaced || !res.BasketLeft || !w.basketLeft(t, northside) {
		t.Fatalf("result = %+v, %v", res, err)
	}
	for _, s := range wayOut {
		if !strings.Contains(strings.Join(res.Notes, " "), s) {
			t.Errorf("notes %q lack %q", res.Notes, s)
		}
	}

	// It is refused until the way out is taken, and then the store is open again.
	prepare := func() error {
		_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
		return err
	}
	w.now = noon.Add(5 * time.Minute)
	w.fake.SetBasketTime(northside, w.now)
	for range 2 {
		refusedAs(t, prepare(), VerbPrepare, append([]string{res.OrderID}, wayOut...)...)
	}
	w.clear(t, northside)
	refusedAs(t, prepare(), VerbPrepare, "no basket")
	if again, err := w.place(w.milkOrder(t)); err != nil || again.Status != StatusPlaced || w.basketLeft(t, northside) {
		t.Fatalf("after the way out: %+v, %v", again, err)
	}
	if n := len(w.fake.Purchases()); n != 2 {
		t.Fatalf("%d purchases", n)
	}
}

func TestABasketWhoseOptionsChangedWhileItWasOrderedIsKept(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	q := w.milkOrder(t)
	w.beforeSend = func() {
		l := q.Bill.Basket.Items[0].WriteLine()
		l.Options = json.RawMessage(`[{"id":"x"}]`)
		if err := w.c.WriteBasket(context.Background(), w.acc.tok, northside, "EUR", []wolt.WriteLine{l}); err != nil {
			t.Error(err)
		}
	}
	res, err := w.place(q)
	if err != nil || res.Status != StatusPlaced || !res.BasketLeft || !w.basketLeft(t, northside) {
		t.Fatalf("result = %+v, %v", res, err)
	}
}

func TestAnOrderedBasketIsLaterRemovedOnlyWhenWoltSaysItDidNotChange(t *testing.T) {
	t.Parallel()
	prepare := func(w *world) (string, error) {
		_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
		return "", err
	}
	// Each leaves an order that went through beside its basket, and gives the call that would remove it.
	paths := map[string]func(*testing.T, *world) func(*world) (string, error){
		"after a failed removal": func(t *testing.T, w *world) func(*world) (string, error) {
			w.deleteFails = true
			if res, err := w.place(w.milkOrder(t)); err != nil || !res.BasketLeft {
				t.Fatalf("result = %+v, %v", res, err)
			}
			w.deleteFails = false
			return prepare
		},
		"settled by its details": func(t *testing.T, w *world) func(*world) (string, error) {
			w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon)}
			if res, err := w.place(w.milkOrder(t)); err != nil || res.Status != StatusUnknown {
				t.Fatalf("result = %+v, %v", res, err)
			}
			return prepare
		},
		"settled by the person": func(t *testing.T, w *world) func(*world) (string, error) {
			w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			if res, err := w.place(w.milkOrder(t)); err != nil || res.Status != StatusUnknown {
				t.Fatalf("result = %+v, %v", res, err)
			}
			return func(w *world) (string, error) {
				res, err := w.resolve(true)
				return strings.Join(res.Notes, " "), err
			}
		},
	}
	at := func(when time.Time) func(*testing.T, *world) {
		return func(_ *testing.T, w *world) { w.fake.SetBasketTime(northside, when) }
	}
	for path, order := range paths {
		// The order's details list its lines, which tell that the basket holds the same where its time cannot.
		listed := path == "settled by its details"
		for since, tc := range map[string]struct {
			change func(*testing.T, *world)
			kept   bool
		}{
			"unchanged": {func(*testing.T, *world) {}, false},
			"added to":  {func(t *testing.T, w *world) { w.addRye(t) }, true},
			// While the order was priced, or later with this server's clock ahead of Yandex Eats'.
			"added to before the attempt began": {func(t *testing.T, w *world) {
				w.addRye(t)
				w.fake.SetBasketTime(northside, noon.Add(-9*time.Minute))
			}, true},
			"written as the attempt began":   {at(noon), !listed},
			"with no time given for changes": {at(time.Unix(0, 0)), !listed},
		} {
			t.Run(path+", "+since, func(t *testing.T) {
				t.Parallel()
				w := newWorld(t)
				call := order(t, w)
				w.now = noon.Add(5 * time.Minute)
				tc.change(t, w)
				said, err := call(w)
				if err != nil {
					said += err.Error()
				}
				if kept := w.basketLeft(t, northside); kept != tc.kept {
					t.Fatalf("kept = %v, said %q", kept, said)
				}
				if a := w.acc.attempts(); a[0].State != accounts.AttemptPlaced || a[0].BasketPending != tc.kept {
					t.Fatalf("attempts = %+v", a)
				}
				for _, s := range wayOut {
					if strings.Contains(said, s) != tc.kept {
						t.Errorf("said %q, of which %q", said, s)
					}
				}
			})
		}
	}
}

// An order's details give neither the weight of a line nor its options, so they cannot vouch for one.
func TestALineTheDetailsDoNotFullyTellIsNotTakenForTheOneOrdered(t *testing.T) {
	t.Parallel()
	details := []wolt.OrderItem{{ID: milk, Count: 1}}
	for name, tc := range map[string]struct {
		line wolt.BasketItem
		want bool
	}{
		"plain":        {wolt.BasketItem{ID: milk, Count: 1, Options: json.RawMessage("[]")}, true},
		"another":      {wolt.BasketItem{ID: rye, Count: 1}, false},
		"more of it":   {wolt.BasketItem{ID: milk, Count: 2}, false},
		"by weight":    {wolt.BasketItem{ID: milk, Count: 1, Weighted: &wolt.WeightedInfo{}}, false},
		"with options": {wolt.BasketItem{ID: milk, Count: 1, Options: json.RawMessage(`[{"id":"x"}]`)}, false},
	} {
		if got := holdsDetails(wolt.Basket{Items: []wolt.BasketItem{tc.line}}, details); got != tc.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestABasketWithMoreWeightOfWhatWasOrderedIsNotTakenForTheOneOrdered(t *testing.T) {
	t.Parallel()
	weighing := func(grams int) []wolt.BasketItem {
		return []wolt.BasketItem{{ID: milk, Count: 1, Weighted: &wolt.WeightedInfo{PurchasedGrams: grams}}}
	}
	b := wolt.Basket{Items: weighing(900)}
	if holdsLines(b, weighing(500)) || !holdsLines(b, weighing(900)) {
		t.Error("the weight of a line is not told apart")
	}
}

// Where Yandex Eats gives a changed basket a new id, only the answer can tell that it was paid for.
func TestABasketInThePlaceOfAnOrderedOneIsSaidToHoldWhatWasOrdered(t *testing.T) {
	t.Parallel()
	const takeOut = "take out what was already ordered"
	replace := func(t *testing.T, w *world) { w.clear(t, northside); w.addRye(t) }
	t.Run("just after the purchase", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.beforeSend = func() { replace(t, w) }
		res, err := w.place(w.milkOrder(t))
		if err != nil || res.Status != StatusPlaced || res.BasketLeft || !strings.Contains(strings.Join(res.Notes, " "), takeOut) {
			t.Fatalf("result = %+v, %v", res, err)
		}
	})
	t.Run("settled by the person", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.fake.SetPurchaseMode(devwolt.PurchaseCut)
		if _, err := w.place(w.milkOrder(t)); err != nil {
			t.Fatal(err)
		}
		replace(t, w)
		res, err := w.resolve(true)
		said := strings.Join(res.Notes, " ")
		if err != nil || res.BasketLeft || !strings.Contains(said, takeOut) || strings.Contains(said, "was removed") {
			t.Fatalf("result = %+v, %v", res, err)
		}
	})
	t.Run("after a failed removal", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		w.deleteFails = true
		res, err := w.place(w.milkOrder(t))
		if err != nil || !res.BasketLeft {
			t.Fatalf("result = %+v, %v", res, err)
		}
		w.deleteFails = false
		w.clear(t, northside)
		q := w.milkOrder(t)
		if !strings.Contains(q.Earlier, res.OrderID) || !strings.Contains(q.Earlier, takeOut) {
			t.Fatalf("earlier = %q", q.Earlier)
		}
	})
}

// aroundSend and pausedWolt run a hook inside a Placer's calls, once: before the first write of an
// attempt, and before the first read of the baskets.
type aroundSend struct {
	AttemptStore
	onUpdate func()
	fired    atomic.Bool
}

func (a *aroundSend) Update(id string, fn func(*accounts.Record) error) error {
	if a.fired.CompareAndSwap(false, true) {
		a.onUpdate()
	}
	return a.AttemptStore.Update(id, fn)
}

type pausedWolt struct {
	Wolt
	onBaskets func()
	fired     atomic.Bool
}

func (p *pausedWolt) Baskets(ctx context.Context, tok string) ([]wolt.Basket, error) {
	if p.fired.CompareAndSwap(false, true) {
		p.onBaskets()
	}
	return p.Wolt.Baskets(ctx, tok)
}

func TestACodeTakenByAnotherCallAtAnotherStoreSendsNothingFromThatStore(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	w.fill(t, cornerID, shop.Line{ItemID: beer, Quantity: 6})

	// A call for the other store has checked the code is unused and is pricing its basket when the call
	// for the right store takes the code, and then finishes before that call has recorded its attempt.
	paused, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	w.p.Preparer.Wolt = &pausedWolt{Wolt: w.p.Preparer.Wolt, onBaskets: func() { close(paused); <-release }}
	w.p.Attempts = &aroundSend{AttemptStore: w.acc, onUpdate: func() {
		close(release)
		if err := <-done; err == nil {
			t.Error("the call for another store was not refused")
		}
	}}
	go func() {
		_, err := w.p.Place(context.Background(), "acct", q.Code, cornerID, q.Total)
		done <- err
	}()
	<-paused
	res, err := w.place(q)
	if err != nil || res.Status != StatusPlaced {
		t.Fatalf("result = %+v, %v", res, err)
	}
	got := w.fake.Purchases()
	if len(got) != 1 || !bytes.Contains(got[0], []byte(northside)) || bytes.Contains(got[0], []byte(cornerID)) {
		t.Fatalf("purchases = %q", got)
	}
}

func TestAChangedCodeUsedAgainSaysToPrepareAgainOnce(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	w.fill(t, northside, shop.Line{ItemID: rye, Quantity: 1})
	for i := range 2 {
		_, err := w.place(q)
		if err == nil || strings.Count(strings.ToLower(err.Error()), "prepare the order again") != 1 {
			t.Fatalf("call %d: %v", i, err)
		}
	}
}

func TestAnOrderPlacedEarlierAtTheStoreIsNotTakenForTheUnclearOne(t *testing.T) {
	w := newWorld(t)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	w.now = noon.Add(notOrderedAfter)
	if _, err := w.resolve(false); err != nil {
		t.Fatalf("the earlier order, which has its own attempt, blocked it: %v", err)
	}
}

func TestThePersonLookingInTheAppSkipsTheWaitButNotTheHistoryCheck(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	w.now = noon.Add(time.Minute)
	ctx := WithPersonChecked(context.Background())
	live := w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon.Add(30*time.Second))
	_, err := w.p.Resolve(ctx, "acct", northside, false, "the person saw nothing in the Yandex Eats app")
	refusedAs(t, err, VerbResolve, live)
}

func TestThePersonLookingInTheAppOpensTheStoreOnceTheSendIsSurelyOver(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	w.p.SendTimeout = 0 // the real one: another process may be sending for that long
	ctx := WithPersonChecked(context.Background())
	over := noon.Add(DefaultSendTimeout + 30*time.Second)

	w.now = over.Add(-time.Second)
	// Without the flag the ten minutes still stand, so that time comes first.
	_, err := w.resolve(false)
	refusedAs(t, err, VerbResolve, "no earlier than 12:10:00 UTC", "from 12:01:30 UTC, only if the person has looked")
	_, err = w.p.Resolve(ctx, "acct", northside, false, "the person saw nothing in the Yandex Eats app")
	refusedAs(t, err, VerbResolve, "still be on its way", "wait 1s", "12:01:30 UTC")
	if a := w.acc.attempts(); a[0].State != accounts.AttemptUnknown {
		t.Fatalf("attempts = %+v", a)
	}

	w.now = over
	if _, err := w.p.Resolve(ctx, "acct", northside, false, "the person saw nothing in the Yandex Eats app"); err != nil {
		t.Fatal(err)
	}
}

func TestNotOrderedLooksUpTheOrderWoltNamed(t *testing.T) {
	for name, tc := range map[string]struct {
		status      string // empty: Yandex Eats knows no order by that id
		before      time.Duration
		undated     bool
		lookupFails bool
		refusal     string // empty: recorded as not ordered
	}{
		"that order is live":              {status: devwolt.StatusReceived, before: clockSkew, refusal: "call resolve_order with ordered"},
		"that order is live and undated":  {status: devwolt.StatusReceived, before: time.Hour, undated: true, refusal: "without the time it was placed"},
		"that order is an earlier one":    {status: devwolt.StatusReceived, before: clockSkew + time.Second},
		"that order cannot be looked up":  {status: devwolt.StatusReceived, before: time.Hour, lookupFails: true, refusal: "could not be looked up"},
		"that order was cancelled":        {status: "cancelled", before: time.Hour},
		"that order was not paid":         {status: "deferred_payment_failed"},
		"that order was rejected":         {status: "rejected", before: time.Hour},
		"Yandex Eats knows no such order": {},
	} {
		t.Run(name, func(t *testing.T) {
			for _, checkedApp := range []bool{false, true} {
				w := newWorld(t)
				w.fake.SetPurchaseMode(devwolt.PurchaseCut) // the order request makes no order of its own
				id := "00000000000000000000dead"
				if tc.status != "" {
					id = w.fake.AddOrder(northside, map[string]int{milk: 8}, tc.status, noon.Add(-tc.before))
				}
				w.undated = map[string]bool{id: tc.undated}
				w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: id}
				if _, err := w.place(w.milkOrder(t)); err != nil {
					t.Fatal(err)
				}
				w.lookupFails = tc.lookupFails
				w.now = noon.Add(notOrderedAfter)
				ctx := context.Background()
				if checkedApp {
					ctx = WithPersonChecked(ctx)
				}
				_, err := w.p.Resolve(ctx, "acct", northside, false, "the person saw nothing in the Yandex Eats app")
				want := accounts.AttemptFailed
				if tc.refusal != "" {
					refusedAs(t, err, VerbResolve, tc.refusal)
					want = accounts.AttemptUnknown
				} else if err != nil {
					t.Fatal(err)
				}
				if a := w.acc.attempts(); a[0].State != want {
					t.Fatalf("person checked %v: attempts = %+v", checkedApp, a)
				}
			}
		})
	}
}

func TestAnOrderWoltNamedButDoesNotKnowYetWaitsTheTenMinutesEvenWhenThePersonLooked(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: "00000000000000000000dead"}
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	ctx := WithPersonChecked(context.Background())
	w.now = noon.Add(90 * time.Second)
	_, err := w.p.Resolve(ctx, "acct", northside, false, "the person saw nothing in the Yandex Eats app")
	refusedAs(t, err, VerbResolve, "may not be readable yet", noon.Add(notOrderedAfter).Format("15:04:05 UTC"))
	w.now = noon.Add(notOrderedAfter)
	if _, err := w.p.Resolve(ctx, "acct", northside, false, "the person saw nothing in the Yandex Eats app"); err != nil {
		t.Fatal(err)
	}
}

func TestAHistoryCutOffBeforeTheAttemptIsNoProof(t *testing.T) {
	for name, tc := range map[string]struct {
		others  time.Time // when the orders at another store that fill the page were placed
		refused bool
	}{
		"newer orders fill the page":             {noon.Add(2 * time.Minute), true},
		"the page reaches back before the start": {noon.Add(-time.Hour), false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			if _, err := w.place(w.milkOrder(t)); err != nil {
				t.Fatal(err)
			}
			if tc.refused { // the unclear order itself, pushed off the page
				w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon.Add(time.Minute))
			}
			for range historyChecked {
				w.fake.AddOrder(cornerID, map[string]int{beer: 1}, devwolt.StatusReceived, tc.others)
			}
			w.now = noon.Add(notOrderedAfter)
			_, err := w.resolve(false)
			if !tc.refused {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			refusedAs(t, err, VerbResolve, "does not go back", "resolve_order with ordered")
		})
	}
}

func TestAnOrderSettledAsPlacedDuringItsSendIsNotMadeUnclearAgain(t *testing.T) {
	w := newWorld(t)
	const id = "00000000000000000000beef"
	w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: id}
	w.beforeSend = func() { // another process on the same record settles it
		if _, err := w.p.settle("acct", w.acc.attempts()[0].Key, true, "settled as ordered", ""); err != nil {
			t.Error(err)
		}
	}
	q := w.milkOrder(t)
	res, err := w.place(q)
	if err != nil || res.Status != StatusPlaced || res.OrderID != id || !res.BasketLeft || res.Charged != (wolt.Money{}) || res.Agreed != q.Total {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if said := strings.Join(res.Notes, " "); !strings.Contains(said, "was unclear") || !strings.Contains(said, "needs nothing more") {
		t.Fatalf("notes = %q", res.Notes)
	}
	if a := w.acc.attempts(); a[0].State != accounts.AttemptPlaced || !a[0].BasketPending || a[0].OrderID != id {
		t.Fatalf("attempts = %+v", a)
	}
}

func TestNotOrderedNeedsEvidence(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	w.now = noon.Add(notOrderedAfter)
	for _, ev := range []string{"", " \n\t "} {
		_, err := w.p.Resolve(context.Background(), "acct", northside, false, ev)
		refusedAs(t, err, VerbResolve, "evidence")
	}
	if a := w.acc.attempts(); a[len(a)-1].State != accounts.AttemptUnknown {
		t.Fatalf("attempts = %+v", a)
	}
	if _, err := w.p.Resolve(context.Background(), "acct", northside, true, ""); err != nil {
		t.Fatalf("ordered needs no evidence: %v", err)
	}
}

func TestAFailedLookupOfAnOrderOffersTheSafeChoice(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon.Add(time.Minute))
	w.lookupFails = true
	w.now = noon.Add(notOrderedAfter)
	_, err := w.resolve(false)
	refusedAs(t, err, VerbResolve, "could not be checked", "resolve_order with ordered", "safe choice")
}

func TestAnOrderAnotherProcessPlacedWhileThisOneWasPricedStopsThisOne(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	q := w.milkOrder(t)
	// Another name with the same record is another process: it shares no store lock with this one.
	theirs, err := w.p.Prepare(ctx, "other", shop.Venue{ID: northside})
	if err != nil {
		t.Fatal(err)
	}
	other := *w.p
	w.p.Attempts = &aroundSend{AttemptStore: w.acc, onUpdate: func() {
		if res, err := other.Place(ctx, "other", theirs.Code, northside, theirs.Total); err != nil || res.Status != StatusPlaced {
			t.Errorf("the other process: %+v, %v", res, err)
		}
	}}
	_, err = w.place(q)
	words := []string{"another order at this store was made or settled", "nothing was sent by this call",
		"order_history", "tell the person before preparing"}
	refusedAs(t, err, VerbPlace, words...)
	_, err = w.place(q) // the code used again must not fall back to asking for a new order
	refusedAs(t, err, VerbPlace, words...)
	if n := len(w.fake.Purchases()); n != 1 {
		t.Fatalf("%d purchases", n)
	}
}

func TestABasketGoneByTheTimeOfPlacingDoesNotInviteASecondOrder(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	if err := w.c.DeleteBaskets(context.Background(), w.acc.tok, []string{q.Bill.Basket.ID}); err != nil {
		t.Fatal(err)
	}
	_, err := w.place(q)
	refusedAs(t, err, VerbPlace, "may already have been ordered", "order_history")
	if strings.Contains(err.Error(), "update_basket") {
		t.Fatalf("err = %v", err)
	}
}

// onSecondRead adds to the record just as it is read for the second time: after the store's gate has
// passed, and before the order is priced.
type onSecondRead struct {
	AttemptStore
	reads int
	add   func()
}

func (o *onSecondRead) Get(id string) (accounts.Record, error) {
	if o.reads++; o.reads == 2 {
		o.add()
	}
	return o.AttemptStore.Get(id)
}

func TestAnEarlierOrderNotSettledForGoodWhenFirstReadStopsThisOne(t *testing.T) {
	for name, tc := range map[string]struct {
		seen, then accounts.Attempt // the other order as first read, and as the order is about to be recorded
	}{
		"its basket was still there": {
			accounts.Attempt{State: accounts.AttemptPlaced, BasketPending: true},
			accounts.Attempt{State: accounts.AttemptPlaced},
		},
		"recorded as not ordered, then confirmed": {
			accounts.Attempt{State: accounts.AttemptFailed},
			accounts.Attempt{State: accounts.AttemptPlaced},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			q := w.milkOrder(t)
			put := func(a accounts.Attempt) {
				a.Key, a.Store, a.StartedAt, a.FinishedAt = "other", northside, noon, noon
				w.acc.rec.Attempts = []accounts.Attempt{a}
			}
			read := &onSecondRead{AttemptStore: w.acc, add: func() { put(tc.seen) }}
			w.p.Attempts = &aroundSend{AttemptStore: read, onUpdate: func() { put(tc.then) }}
			_, err := w.place(q)
			refusedAs(t, err, VerbPlace, "nothing was sent")
			if n := len(w.fake.Purchases()); n != 0 {
				t.Fatalf("%d purchases", n)
			}
		})
	}
}

func TestSettingsChangedWhileAnOrderIsPricedStopIt(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*accounts.Settings)
		says   string
	}{
		"ordering turned off": {func(s *accounts.Settings) { s.Ordering = false }, "ordering is turned off for this person"},
		"limit removed":       {func(s *accounts.Settings) { s.Limit = nil }, "no spending limit is set"},
		"limit lowered": {func(s *accounts.Settings) { s.Limit = &wolt.Money{Amount: 500, Currency: "EUR"} },
			"above the spending limit of EUR 5.00"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			q := w.milkOrder(t)
			w.p.Attempts = &aroundSend{AttemptStore: w.acc, onUpdate: func() { tc.change(&w.acc.rec.Settings) }}
			_, err := w.place(q)
			refusedAs(t, err, VerbPlace, tc.says)
			// The setting can be changed back, so the spent code must lead to a new one.
			_, err = w.place(q)
			refusedAs(t, err, VerbPlace, tc.says, "Prepare the order again")
			if n, a := len(w.fake.Purchases()), w.acc.attempts(); n != 0 || len(a) != 0 {
				t.Fatalf("%d purchases, attempts = %+v", n, a)
			}
		})
	}
}

func TestNoOrderIsBegunOnceTheServerIsStoppingAndOneBegunGoesOn(t *testing.T) {
	t.Run("while it is priced", func(t *testing.T) {
		w := newWorld(t)
		stopping := make(chan struct{})
		w.p.Stop = stopping
		q := w.milkOrder(t)
		w.p.Attempts = &aroundSend{AttemptStore: w.acc, onUpdate: func() { close(stopping) }}
		_, err := w.place(q)
		refusedAs(t, err, VerbPlace, "stopping", "nothing was ordered", "again")
		if n, a := len(w.fake.Purchases()), w.acc.attempts(); n != 0 || len(a) != 0 {
			t.Fatalf("%d purchases, attempts = %+v", n, a)
		}
	})
	// stopAt stops the server as Yandex Eats gets the request for path, before it is answered.
	stopAt := func(t *testing.T, path string) *world {
		stopping := make(chan struct{})
		w := newWorldVia(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path {
					close(stopping)
				}
				next.ServeHTTP(rw, r)
			})
		})
		w.p.Stop = stopping
		return w
	}
	t.Run("while Yandex Eats is asked for consents", func(t *testing.T) {
		w := stopAt(t, "/v1/post-checkout-config")
		res, err := w.place(w.milkOrder(t))
		if err != nil || res.Status != StatusNeedsApp {
			t.Fatalf("result = %+v, %v", res, err)
		}
		if n, a := len(w.fake.Purchases()), w.acc.attempts(); n != 0 || len(a) != 1 || a[0].State != accounts.AttemptFailed {
			t.Fatalf("%d purchases, attempts = %+v", n, a)
		}
	})
	for mode, want := range map[devwolt.PurchaseMode]string{devwolt.PurchaseOK: StatusPlaced, devwolt.PurchaseCut: StatusUnknown} {
		t.Run("once it is sent, "+want, func(t *testing.T) {
			w := stopAt(t, "/v2/purchases")
			w.fake.SetPurchaseMode(mode)
			if res, err := w.place(w.milkOrder(t)); err != nil || res.Status != want {
				t.Fatalf("result = %+v, %v", res, err)
			}
			if a := w.acc.attempts(); len(a) != 1 || string(a[0].State) != want {
				t.Fatalf("attempts = %+v", a)
			}
		})
	}
}

func TestAChargeAboveTheAgreedTotalIsSaidWithBothAmounts(t *testing.T) {
	for name, tc := range map[string]struct {
		over     int64 // what Yandex Eats charged above the agreed total
		currency string
		said     bool
	}{
		"more than agreed":   {150, "EUR", true},
		"as agreed":          {0, "EUR", false},
		"another currency":   {150, "SEK", false},
		"no amount was read": {-1, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			q := w.milkOrder(t)
			out := wolt.Outcome{Kind: wolt.OutcomeSuccess, OrderID: "00000000000000000000beef"}
			if tc.currency != "" {
				out.Charged = wolt.Money{Amount: q.Total.Amount + tc.over, Currency: tc.currency}
			}
			w.answer = &out
			res, err := w.place(q)
			if err != nil || res.Status != StatusPlaced {
				t.Fatalf("result = %+v, %v", res, err)
			}
			notes := strings.Join(res.Notes, " ")
			charged := wolt.Money{Amount: q.Total.Amount + 150, Currency: "EUR"}
			if said := strings.Contains(notes, moneyText(charged)) && strings.Contains(notes, moneyText(q.Total)); said != tc.said {
				t.Fatalf("notes = %q", res.Notes)
			}
			// The record keeps only the agreed total, so a later answer must not pass it off as the charge.
			again, err := w.place(q)
			if err != nil || !strings.Contains(strings.Join(again.Notes, " "), "agreed total") {
				t.Fatalf("again = %+v, %v", again, err)
			}
		})
	}
}

func TestAnOrderWoltNamedWithAnUnsettledStatusStillBlocksTheStore(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	id := w.fake.AddOrder(northside, map[string]int{milk: 8}, "payment_pending", noon)
	w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: id}
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
	refusedAs(t, err, VerbPrepare, id, "resolve_order")
	if a := w.acc.attempts(); a[0].State != accounts.AttemptUnknown {
		t.Fatalf("attempts = %+v", a)
	}
}

// logLines gives what is logged while the test runs. The log is global: no test that calls it may be parallel.
func logLines(t *testing.T) func(words string) int {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return func(words string) int { return strings.Count(buf.String(), words) }
}

func TestAnOrderOfUnknownOutcomeIsLoggedOncePerSend(t *testing.T) {
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	const account = "account-of-a-person"
	w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
	q, err := w.p.Prepare(context.Background(), account, shop.Venue{ID: northside})
	if err != nil {
		t.Fatal(err)
	}
	logged := logLines(t)
	for range 2 { // the second is answered from the record
		if res, err := w.p.Place(context.Background(), account, q.Code, q.StoreID, q.Total); err != nil || res.Status != StatusUnknown {
			t.Fatalf("result = %+v, %v", res, err)
		}
	}
	if logged("WARN") != 1 || logged("account=accoun\n") != 1 || logged(account) != 0 {
		t.Fatalf("%d warnings, %d with the short account", logged("WARN"), logged("account=accoun\n"))
	}
}

// unreadStore is an account store whose records cannot be read, for the reason err gives.
type unreadStore struct {
	AttemptStore
	err error
}

func (u unreadStore) Get(string) (accounts.Record, error) { return accounts.Record{}, u.err }

func TestARecordThatCannotBeReadStopsEveryCallAndOnlyAPassingFailureSaysToTryAgain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		err    error
		passes bool
	}{
		"a damaged record": {fmt.Errorf("%w: record 1a2b3c: cipher", accounts.ErrUnreadable), false},
		"no record":        {accounts.ErrNotFound, false},
		"a busy disk":      {errors.New("input/output error"), true},
	} {
		w := newWorld(t)
		q := w.milkOrder(t)
		w.p.Attempts = unreadStore{w.acc, tc.err}
		_, prepare := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
		_, place := w.place(q)
		_, resolve := w.resolve(true)
		for verb, err := range map[string]error{VerbPrepare: prepare, VerbPlace: place, VerbResolve: resolve} {
			if tc.passes {
				refusedAs(t, err, verb, "could not be read", "Try again shortly")
			} else if _, ok := IsRefusal(err); ok || !errors.Is(err, tc.err) {
				t.Errorf("%s, %s: got %v, want the cause itself", name, verb, err)
			}
		}
		if n := len(w.fake.Purchases()); n != 0 {
			t.Errorf("%s: %d purchases", name, n)
		}
	}
}

func TestAnOrderThatCannotBeRecordedIsNotSent(t *testing.T) {
	w := newWorld(t)
	q := w.milkOrder(t)
	store := &flakyStore{memAccounts: w.acc}
	store.arm()
	w.p.Attempts = store
	logged := logLines(t)
	res, err := w.place(q)
	if err != nil || res.Status != StatusNeedsApp {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if n := len(w.fake.Purchases()); n != 0 {
		t.Fatalf("%d purchases", n)
	}
	if logged("ERROR") != 1 || logged("disk full") != 1 {
		t.Fatalf("%d errors logged", logged("ERROR"))
	}
}

func TestARecordWriteThatFailsIsLoggedWithoutThePathOrTheWholeAccount(t *testing.T) {
	const account = "account-of-a-person"
	const path = "/data/accounts/" + account + ".json"
	for name, failure := range map[string]error{
		"at a file":        fmt.Errorf("vault: %w", &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}),
		"replacing a file": &os.LinkError{Op: "rename", Old: path + ".tmp", New: path, Err: fs.ErrPermission},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
			q, err := w.p.Prepare(context.Background(), account, shop.Venue{ID: northside})
			if err != nil {
				t.Fatal(err)
			}
			store := &flakyStore{memAccounts: w.acc, err: failure}
			store.arm()
			w.p.Attempts = store
			logged := logLines(t)
			if _, err := w.p.Place(context.Background(), account, q.Code, q.StoreID, q.Total); err != nil {
				t.Fatal(err)
			}
			if logged("account=accoun ") != 1 || logged("permission denied") != 1 || logged(account) != 0 || logged("/data") != 0 {
				t.Fatalf("path %d, account %d, cause %d", logged("/data"), logged(account), logged("permission denied"))
			}
		})
	}
}

func TestAnEarlierOrderThatCannotBeSettledOnRecordIsLogged(t *testing.T) {
	for name, tc := range map[string]struct {
		status string // of the order Yandex Eats named; "" for none
		call   func(*world) error
	}{
		"as ordered by the person":     {"", func(w *world) error { _, err := w.resolve(true); return err }},
		"as not ordered by the person": {"", func(w *world) error { _, err := w.resolve(false); return err }},
		"as placed by its details": {devwolt.StatusReceived, func(w *world) error {
			_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
			return err
		}},
		"as cancelled by its details": {"cancelled", func(w *world) error {
			_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown}
			if tc.status != "" {
				w.answer.OrderID = w.fake.AddOrder(northside, map[string]int{milk: 8}, tc.status, noon)
			} else {
				w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			}
			if _, err := w.place(w.milkOrder(t)); err != nil {
				t.Fatal(err)
			}
			store := &flakyStore{memAccounts: w.acc}
			store.arm()
			w.p.Attempts, w.now = store, noon.Add(notOrderedAfter)
			logged := logLines(t)
			if err := tc.call(w); err == nil || !strings.Contains(err.Error(), "could not be recorded") {
				t.Fatalf("err = %v", err)
			}
			if logged("ERROR") != 1 || logged("disk full") != 1 {
				t.Fatalf("%d errors logged", logged("ERROR"))
			}
		})
	}
}

func TestAHistoryOrderThatCannotBeDatedIsNoProof(t *testing.T) {
	for name, tc := range map[string]struct {
		store string // whose orders have no payment time
		says  string
		gone  bool // Yandex Eats answers 404 for the details of the order at the store
	}{
		"an order at the store":                             {store: northside, says: "without a date"},
		"the oldest order of a full page":                   {store: cornerID, says: "does not go back"},
		"an order at the store whose details are not found": {store: northside, says: "without details", gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			if _, err := w.place(w.milkOrder(t)); err != nil {
				t.Fatal(err)
			}
			if tc.store == northside {
				id := w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon.Add(-time.Hour))
				if tc.gone {
					w.lookupErr = map[string]error{id: &wolt.StatusError{Status: http.StatusNotFound}}
				}
			} else {
				for range historyChecked {
					w.fake.AddOrder(cornerID, map[string]int{beer: 1}, devwolt.StatusReceived, noon.Add(-time.Hour))
				}
			}
			w.undated, w.now = map[string]bool{tc.store: !tc.gone}, noon.Add(notOrderedAfter)
			_, err := w.resolve(false)
			refusedAs(t, err, VerbResolve, tc.says)
		})
	}
}

func TestAHistoryOrderWithoutItsStoreIsNotTakenForAnotherStores(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		store   string
		placed  time.Time
		nowhere bool
		refused bool
	}{
		"its details name this store":    {northside, noon.Add(time.Minute), false, true},
		"its details name no store":      {cornerID, noon.Add(time.Minute), true, true},
		"its details name another store": {cornerID, noon.Add(time.Minute), false, false},
		"it was made long before":        {northside, noon.Add(-time.Hour), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			if _, err := w.place(w.milkOrder(t)); err != nil {
				t.Fatal(err)
			}
			id := w.fake.AddOrder(tc.store, map[string]int{milk: 8, beer: 1}, devwolt.StatusReceived, tc.placed)
			w.storeless, w.nowhere = map[string]bool{id: true}, map[string]bool{id: tc.nowhere}
			w.now = noon.Add(notOrderedAfter)
			_, err := w.resolve(false)
			if tc.refused {
				refusedAs(t, err, VerbResolve, id, "may be that order")
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAnOldHistoryOrderWithoutItsStoreDoesNotHideAnUndatedOneAtThisStore(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	// Listed below the old one, though the list dates it later: the list is not newest first.
	undated := w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon.Add(-30*time.Minute))
	old := w.fake.AddOrder(cornerID, map[string]int{beer: 1}, devwolt.StatusReceived, noon.Add(-time.Hour))
	w.undated, w.storeless = map[string]bool{undated: true}, map[string]bool{old: true}
	w.now = noon.Add(notOrderedAfter)
	_, err := w.resolve(false)
	refusedAs(t, err, VerbResolve, undated, "without a date")
}

// The list is newest first, so an order without details or a date is as old as any dated one above it.
func TestAHistoryOrderThatCannotBeDatedIsOldOnlyBelowOneKnownToBeOld(t *testing.T) {
	t.Parallel()
	type listed struct {
		store string
		ago   time.Duration // before the unclear order was started
		// how its details are: dated as listed when empty, else "gone", "undated" or "fails"
		details string
		status  string
		listed  time.Duration // what the list says in place of ago, when set
	}
	const old = clockSkew + time.Minute
	for name, tc := range map[string]struct {
		orders []listed // newest first, as listed
		said   string   // empty: recorded as not ordered
	}{
		"below an old order elsewhere, without details": {[]listed{{store: cornerID, ago: old}, {store: northside, ago: old, details: "gone"}}, ""},
		"below an old order elsewhere, without a date":  {[]listed{{store: cornerID, ago: old}, {store: northside, ago: old, details: "undated"}}, ""},
		"below, with others that cannot be dated between": {[]listed{{store: cornerID, ago: old}, {store: cornerID, ago: old, details: "gone"},
			{store: cornerID, ago: old, details: "undated"}, {store: northside, ago: old, details: "gone"}, {store: northside, ago: old, details: "undated"}}, ""},
		"above an old order":                      {[]listed{{store: northside, ago: old, details: "gone"}, {store: cornerID, ago: 2 * old}, {store: northside, ago: 3 * old}}, "without details"},
		"below one from within the clocks' drift": {[]listed{{store: cornerID, ago: clockSkew}, {store: northside, ago: old, details: "gone"}}, "without details"},
		"below a newer one that is below an old one": {[]listed{{store: cornerID, ago: old}, {store: cornerID, ago: -time.Minute, listed: old},
			{store: northside, ago: old, details: "gone"}}, "without details"},
		"listed as newer than the old one above it": {[]listed{{store: cornerID, ago: 2 * old}, {store: northside, ago: old, details: "gone"}}, "without details"},
		"above a cancelled one with a later date": {[]listed{{store: cornerID, ago: 2 * old}, {store: northside, ago: 2 * old, details: "gone"},
			{store: northside, ago: old, status: "cancelled"}}, "without details"},
		"above a cancelled one that its details date later": {[]listed{{store: cornerID, ago: 3 * old}, {store: northside, ago: 3 * old, details: "gone"},
			{store: northside, ago: old, status: "cancelled", listed: 4 * old}}, "without details"},
		"above one made since": {[]listed{{store: cornerID, ago: old}, {store: northside, ago: old, details: "gone"},
			{store: northside, ago: -time.Minute, listed: 2 * old}}, "may be that order"},
		"below only orders that cannot be dated": {[]listed{{store: cornerID, ago: old, details: "undated"}, {store: northside, ago: old, details: "gone"}}, "without details"},
		"below one whose details do not come":    {[]listed{{store: cornerID, ago: old, details: "fails"}, {store: northside, ago: old, details: "gone"}}, "could not be checked"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			if _, err := w.place(w.milkOrder(t)); err != nil {
				t.Fatal(err)
			}
			w.undated, w.lookupErr, w.listedAs = map[string]bool{}, map[string]error{}, map[string]string{}
			for _, o := range slices.Backward(tc.orders) {
				id := w.fake.AddOrder(o.store, map[string]int{milk: 1, beer: 1}, o.status, noon.Add(-o.ago))
				switch o.details {
				case "gone":
					w.lookupErr[id] = &wolt.StatusError{Status: http.StatusNotFound}
				case "fails":
					w.lookupErr[id] = &wolt.TransientError{Reason: "status 503"}
				}
				w.undated[id] = o.details == "undated"
				if o.listed != 0 {
					w.listedAs[id] = noon.Add(-o.listed).Format(listedDate)
				}
			}
			w.now = noon.Add(notOrderedAfter)
			_, err := w.resolve(false)
			if tc.said != "" {
				refusedAs(t, err, VerbResolve, tc.said)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAHistoryWhoseDatesDoNotReadProvesNoOrderOld(t *testing.T) {
	t.Parallel()
	for name, placed := range map[string][2]string{
		"written another way": {"5 Jan 2026 11:00", "5 Jan 2026 10:00"},
		"not given":           {"", ""},
		"one of them missing": {"05/01/2026, 11:00", ""},
	} {
		w := newWorld(t)
		w.fake.SetPurchaseMode(devwolt.PurchaseCut)
		if _, err := w.place(w.milkOrder(t)); err != nil {
			t.Fatal(err)
		}
		undated := w.fake.AddOrder(northside, map[string]int{milk: 1}, "", noon.Add(-2*time.Hour))
		above := w.fake.AddOrder(cornerID, map[string]int{beer: 1}, "", noon.Add(-time.Hour))
		w.undated = map[string]bool{undated: true}
		w.listedAs = map[string]string{above: placed[0], undated: placed[1]}
		w.now = noon.Add(notOrderedAfter)
		if _, err := w.resolve(false); err == nil || !strings.Contains(err.Error(), "without a date") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestAChargeThatIsNotKnownIsNotGivenAsTheAgreedTotal(t *testing.T) {
	for name, use := range map[string]func(*world, Quote) (Result, error){
		"Yandex Eats names no charge": func(w *world, q Quote) (Result, error) {
			w.answer = &wolt.Outcome{Kind: wolt.OutcomeSuccess}
			return w.place(q)
		},
		"the code is used again after a restart": func(w *world, q Quote) (Result, error) {
			if _, err := w.place(q); err != nil {
				return Result{}, err
			}
			w.restart()
			return w.place(q)
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			q := w.milkOrder(t)
			res, err := use(w, q)
			if err != nil || res.Status != StatusPlaced || res.Charged != (wolt.Money{}) || res.Agreed != q.Total ||
				!strings.Contains(strings.Join(res.Notes, " "), "agreed total was "+moneyText(q.Total)) {
				t.Fatalf("result = %+v, %v", res, err)
			}
		})
	}
}

// lockWaiter reports whether a goroutine that is inside caller is waiting for a store's lock.
func lockWaiter(caller string) bool {
	buf := make([]byte, 1<<22)
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(g, "shop.Lock(") && strings.Contains(g, caller) && strings.Contains(g, "sync.(*Mutex).Lock") {
			return true
		}
	}
	return false
}

// waitsForTheLock runs call and fails unless it stops at the store's lock instead of returning.
func waitsForTheLock(t *testing.T, caller string, call func()) (done <-chan struct{}) {
	t.Helper()
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		call()
	}()
	// A goroutine waiting for a mutex shows only in the stacks, so they are polled: how long that
	// takes changes no outcome, and the deadline only ends a test that would otherwise hang.
	deadline := time.Now().Add(10 * time.Second)
	for !lockWaiter(caller) {
		if time.Now().After(deadline) {
			t.Fatalf("%s was not seen waiting for the store's lock", caller)
		}
		select {
		case <-ch:
			t.Fatalf("%s did not wait for the order being sent", caller)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	return ch
}

func TestPreparingAndResolvingWaitForAnOrderBeingSent(t *testing.T) {
	for name, call := range map[string]func(*world){
		"(*Placer).Prepare": func(w *world) { _, _ = w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside}) },
		"(*Placer).Resolve": func(w *world) { _, _ = w.resolve(true) },
		"(*Placer).Place":   func(w *world) { _, _ = w.p.Place(context.Background(), "acct", "x", northside, wolt.Money{}) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			q := w.milkOrder(t)
			sending, release, sent := make(chan struct{}), make(chan struct{}), make(chan struct{})
			w.beforeSend = func() { close(sending); <-release }
			over := sync.OnceFunc(func() { close(release); <-sent })
			go func() {
				defer close(sent)
				_, _ = w.place(q)
			}()
			<-sending
			defer over() // the send holds the store's lock, which the other cases need
			done := waitsForTheLock(t, name, func() { call(w) })
			over()
			<-done
		})
	}
}

func TestSettlingAnOrderDropsTheOtherCodesForTheStore(t *testing.T) {
	for name, ordered := range map[string]bool{"as ordered": true, "as not ordered": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			q := w.milkOrder(t)
			older := w.prepare(t, northside)
			if _, err := w.place(q); err != nil {
				t.Fatal(err)
			}
			w.fake.SetPurchaseMode(devwolt.PurchaseOK)
			w.now = noon.Add(notOrderedAfter)
			if _, err := w.resolve(ordered); err != nil {
				t.Fatal(err)
			}
			if ordered { // the same things in a new basket, which is what the older code showed
				w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
			}
			if _, err := w.place(older); !errors.Is(err, ErrUnknown) {
				t.Fatalf("err = %v", err)
			}
			if n := len(w.fake.Purchases()); n != 1 {
				t.Fatalf("%d purchases", n)
			}
		})
	}
}

// Yandex Eats may give the basket that was ordered a new id: a code made before the order then still matches it.
func TestACodeMadeBeforeAnOrderWentThroughSendsNoSecondOne(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer func(*testing.T, *world) // to the first order
		says   []string
	}{
		"settled by the call that uses the code": {
			func(_ *testing.T, w *world) { w.lose = true }, []string{"is placed", "take out what was already ordered", "nothing was sent", "prepare_order"}},
		"placed with its basket left behind": {
			func(_ *testing.T, w *world) { w.deleteFails = true }, []string{"is placed", "take out what was already ordered", "nothing was sent", "prepare_order"}},
		"placed at once": {
			func(t *testing.T, w *world) { w.beforeSend = func() { w.clear(t, northside) } }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			q, other := w.milkOrder(t), w.prepare(t, northside)
			tc.answer(t, w)
			first, err := w.place(q)
			if err != nil {
				t.Fatal(err)
			}
			w.lose, w.deleteFails, w.beforeSend = false, false, nil
			if w.basketLeft(t, northside) {
				w.clear(t, northside)
			}
			w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
			_, err = w.place(other)
			if n := len(w.fake.Purchases()); n != 1 {
				t.Fatalf("%d purchases", n)
			}
			if tc.says != nil {
				refusedAs(t, err, VerbPlace)
				for _, s := range append(tc.says, first.OrderID) {
					if !strings.Contains(err.Error(), s) {
						t.Errorf("said %q, without %q", err, s)
					}
				}
			}
			// The code is gone for good, and one prepared now works.
			if _, err := w.place(other); !errors.Is(err, ErrUnknown) {
				t.Fatalf("the code again: %v", err)
			}
			if res, err := w.place(w.prepare(t, northside)); err != nil || res.Status != StatusPlaced {
				t.Fatalf("a new code: %+v, %v", res, err)
			}
		})
	}
}

// Two processes share the record of the attempts, and each keeps its own codes.
func TestACodeAnotherProcessHoldsIsNotSentOnceAnOrderItWasMadeWithoutWentThrough(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		order   func(*testing.T, *world, Quote) // what the first process does with its code
		refused bool
	}{
		"placed": {func(t *testing.T, w *world, q Quote) {
			if res, err := w.place(q); err != nil || res.Status != StatusPlaced {
				t.Fatalf("result = %+v, %v", res, err)
			}
		}, true},
		"unclear, then settled as placed": {func(t *testing.T, w *world, q Quote) {
			w.unclearOrder(t, q)
			if _, err := w.resolve(true); err != nil {
				t.Fatal(err)
			}
		}, true},
		"unclear, then found cancelled": {func(t *testing.T, w *world, q Quote) {
			w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: w.fake.AddOrder(northside, map[string]int{milk: 8}, "cancelled", noon)}
			if _, err := w.place(q); err != nil {
				t.Fatal(err)
			}
			w.answer = nil
			w.prepare(t, northside)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			q, first := w.milkOrder(t), w.p
			w.restart()
			theirs, second := w.prepare(t, northside), w.p
			w.p = first
			tc.order(t, w, q)
			w.p = second
			if !w.basketLeft(t, northside) {
				w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
			}
			res, err := w.place(theirs)
			if !tc.refused {
				if err != nil || res.Status != StatusPlaced {
					t.Fatalf("result = %+v, %v", res, err)
				}
				return
			}
			if n := len(w.fake.Purchases()); n != 1 {
				t.Fatalf("%d purchases", n)
			}
			refusedAs(t, err, VerbPlace, "nothing was sent by this call", "order "+w.acc.attempts()[0].OrderID, "prepare_order")
			// One prepared now is made knowing of that order.
			if res, err := w.p.Place(ctx, "acct", w.prepare(t, northside).Code, northside, theirs.Total); err != nil || res.Status != StatusPlaced {
				t.Fatalf("a new code: %+v, %v", res, err)
			}
		})
	}
}

func TestACodeMadeWhileAnOrderWasUnclearIsNotSentOnceThatOrderIsKnownAsPlaced(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	put := func(state accounts.AttemptState) {
		w.acc.rec.Attempts = []accounts.Attempt{{Key: "other", Store: northside, State: state, StartedAt: noon, FinishedAt: noon}}
	}
	// Another process sends its order just after the gate of this one has passed.
	w.p.Attempts = &onSecondRead{AttemptStore: w.acc, add: func() { put(accounts.AttemptUnknown) }}
	q := w.milkOrder(t)
	put(accounts.AttemptPlaced)
	_, err := w.place(q)
	refusedAs(t, err, VerbPlace, "nothing was sent by this call")
	if n := len(w.fake.Purchases()); n != 0 {
		t.Fatalf("%d purchases", n)
	}
}

func TestACodeGoesAheadWhenTheCallFindsTheEarlierOrderCancelled(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	q, other := w.milkOrder(t), w.prepare(t, northside)
	w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: w.fake.AddOrder(northside, map[string]int{milk: 8}, "cancelled", noon)}
	if res, err := w.place(q); err != nil || res.Status != StatusUnknown {
		t.Fatalf("result = %+v, %v", res, err)
	}
	w.answer = nil
	if res, err := w.place(other); err != nil || res.Status != StatusPlaced || len(w.fake.Purchases()) != 2 {
		t.Fatalf("result = %+v, %v", res, err)
	}
}

func TestAnyDatedOrderNearTheEndOfAFullPageShowsHowFarItReaches(t *testing.T) {
	gone := &wolt.StatusError{Status: http.StatusNotFound}
	for name, tc := range map[string]struct {
		oldest  int   // how many of the page's oldest orders are affected
		fails   error // their look-up fails with this; nil: their details give no payment time
		refusal string
	}{
		"the oldest has no date":            {oldest: 1},
		"the oldest is not found":           {oldest: 1, fails: gone},
		"the oldest cannot be looked up":    {oldest: 1, fails: &wolt.TransientError{Reason: "status 503"}, refusal: "could not be checked"},
		"more than a handful have no date":  {oldest: 5, refusal: "do not record it as ordered"},
		"more than a handful are not found": {oldest: 5, fails: gone, refusal: "does not go back"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			if _, err := w.place(w.milkOrder(t)); err != nil {
				t.Fatal(err)
			}
			var ids []string // oldest first, as listed; together they fill the page with another store's orders
			for i := range historyChecked {
				ids = append(ids, w.fake.AddOrder(cornerID, map[string]int{beer: 1}, devwolt.StatusReceived, noon.Add(-2*time.Hour+time.Duration(i)*time.Minute)))
			}
			w.undated, w.lookupErr = map[string]bool{}, map[string]error{}
			for _, id := range ids[:tc.oldest] {
				w.undated[id], w.lookupErr[id] = tc.fails == nil, tc.fails
			}
			w.now = noon.Add(notOrderedAfter)
			_, err := w.resolve(false)
			if tc.refusal != "" {
				refusedAs(t, err, VerbResolve, tc.refusal)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// inKazakhstan is the stand-in with its stores in Kazakhstan.
func inKazakhstan(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(strings.NewReplacer(`"currency":"EUR"`, `"currency":"KZT"`,
			`"country":"FIN"`, `"country":"KAZ"`).Replace(rec.Body.String())))
	})
}

func TestATengeBasketWithNoCurrencyIsPreparedAndPlaced(t *testing.T) {
	t.Parallel()
	w := newWorldVia(t, inKazakhstan)
	w.acc.rec.Settings.Limit = &wolt.Money{Amount: 100000, Currency: "KZT"}
	venue := shop.Venue{ID: northside, Slug: "northside-market", Currency: "KZT"}
	if _, _, err := shop.Update(context.Background(), w.c, w.acc.tok, "acct", venue, []shop.Line{{ItemID: milk, Quantity: 8}}); err != nil {
		t.Fatal(err)
	}
	q := w.prepare(t, northside)
	if q.Total.Currency != "KZT" || q.Bill.Basket.Currency != "KZT" {
		t.Fatalf("quote in %q for a basket in %q", q.Total.Currency, q.Bill.Basket.Currency)
	}
	res, err := w.place(q)
	if err != nil || res.Status != StatusPlaced || res.Charged != q.Total {
		t.Fatalf("%+v, %v", res, err)
	}
	sent := w.fake.Purchases()
	if len(sent) != 1 || !strings.Contains(string(sent[0]), `"currency":"KZT"`) || !strings.Contains(string(sent[0]), `/kaz/`) {
		t.Fatalf("sent %s", sent)
	}
}

// failingBaskets is Yandex Eats failing to list the baskets after it has listed them once.
type failingBaskets struct {
	Wolt
	listed bool
}

func (f *failingBaskets) Baskets(ctx context.Context, tok string) ([]wolt.Basket, error) {
	if f.listed {
		return nil, &wolt.TransientError{Reason: "status 503"}
	}
	f.listed = true
	return f.Wolt.Baskets(ctx, tok)
}

// unclearOrder places an order whose answer is lost though Yandex Eats named it, so the next call settles it.
func (w *world) unclearOrder(t *testing.T, q Quote) string {
	t.Helper()
	w.lose = true
	res, err := w.place(q)
	if err != nil || res.Status != StatusUnknown || res.OrderID == "" {
		t.Fatalf("result = %+v, %v", res, err)
	}
	w.lose = false
	return res.OrderID
}

func TestACallThatSettlesAnEarlierOrderAsPlacedSaysSoWhateverComesNext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	prepare := func(w *world) (string, error) {
		q, err := w.p.Prepare(ctx, "acct", shop.Venue{ID: northside})
		return q.Earlier, err
	}
	says := func(t *testing.T, told, id string) {
		t.Helper()
		if !strings.Contains(told, "order "+id+" is placed") || strings.Contains(told, "Add items with update_basket first") {
			t.Errorf("told %q, want it to say that order %s is placed", told, id)
		}
	}
	t.Run("then a failure", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		id := w.unclearOrder(t, w.milkOrder(t))
		w.p.Preparer.Wolt = &failingBaskets{Wolt: w.c}
		_, err := prepare(w)
		var at *StepError
		if !errors.As(err, &at) {
			t.Fatalf("err = %v", err)
		}
		says(t, err.Error(), id)
	})
	t.Run("then no basket", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		id := w.unclearOrder(t, w.milkOrder(t))
		_, err := prepare(w)
		refusedAs(t, err, VerbPrepare, "no basket")
		says(t, err.Error(), id)
		// Later calls go on naming it, from the record.
		for range 2 {
			_, err := prepare(w)
			refusedAs(t, err, VerbPrepare, "no basket", "order "+id)
			// Only the call that settled the order may say that it did.
			if strings.Contains(err.Error(), "This call first confirmed") || strings.Contains(err.Error(), "Add items with update_basket first") {
				t.Errorf("err = %v", err)
			}
		}
	})
	t.Run("then a new basket", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		q := w.milkOrder(t)
		id := w.unclearOrder(t, q)
		if err := w.c.DeleteBaskets(ctx, w.acc.tok, []string{q.Bill.Basket.ID}); err != nil {
			t.Fatal(err)
		}
		w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
		told, err := prepare(w)
		if err != nil {
			t.Fatal(err)
		}
		says(t, told, id)
		if strings.Count(told, id) != 1 {
			t.Errorf("told twice: %q", told)
		}
	})
	t.Run("placing another code", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		q, other := w.milkOrder(t), w.prepare(t, northside)
		id := w.unclearOrder(t, q)
		_, err := w.place(other)
		refusedAs(t, err, VerbPlace)
		says(t, err.Error(), id)
		if n := len(w.fake.Purchases()); n != 1 {
			t.Errorf("%d purchases", n)
		}
	})
}

func TestANoBasketAnswerNamesAnOrderJustPlacedAtTheStoreForADay(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	res, err := w.place(w.milkOrder(t))
	if err != nil || res.Status != StatusPlaced {
		t.Fatalf("result = %+v, %v", res, err)
	}
	again := func() error {
		_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
		return err
	}
	// Each time, not only the first.
	for range 2 {
		refusedAs(t, again(), VerbPrepare, "no basket", res.OrderID, "2026-01-05 12:00 UTC", "second order")
	}
	w.now = noon.Add(25 * time.Hour)
	err = again()
	refusedAs(t, err, VerbPrepare, "update_basket first")
	if strings.Contains(err.Error(), res.OrderID) {
		t.Fatalf("an old order is still named: %v", err)
	}
}

// A basket back under a new id may hold what was just bought, so no refusal may lead to paying for it.
func TestEveryRefusalAtAStoreNamesTheOrderJustPlacedThereOnceAndDoesNotSendToTheAppToPay(t *testing.T) {
	t.Parallel()
	limit := func(amount int64, currency string) func(*testing.T, *world) {
		return func(_ *testing.T, w *world) {
			w.acc.rec.Settings.Limit = &wolt.Money{Amount: amount, Currency: currency}
		}
	}
	for name, tc := range map[string]struct {
		change func(*testing.T, *world)
		says   string
	}{
		"above the limit":           {limit(500, "EUR"), "above the spending limit"},
		"a limit in other currency": {limit(100000, "SEK"), "the spending limit is in SEK"},
		"ordering turned off":       {func(_ *testing.T, w *world) { w.acc.rec.Settings.Ordering = false }, "ordering is turned off"},
		"no basket":                 {func(t *testing.T, w *world) { w.clear(t, northside) }, "basket"},
		"Yandex Eats refuses to price it": {func(_ *testing.T, w *world) {
			w.fake.FailNext("/order-xp/web/v2/pages/checkout", http.StatusUnprocessableEntity)
		}, "the bill"},
	} {
		for _, verb := range []string{VerbPrepare, VerbPlace} {
			t.Run(name+", "+verb, func(t *testing.T) {
				t.Parallel()
				w := newWorld(t)
				res, err := w.place(w.milkOrder(t))
				if err != nil || res.Status != StatusPlaced {
					t.Fatalf("result = %+v, %v", res, err)
				}
				q := w.milkOrder(t)
				tc.change(t, w)
				if verb == VerbPlace {
					_, err = w.place(q)
				} else {
					_, err = w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
				}
				if err == nil {
					t.Fatal("not refused")
				}
				said := err.Error()
				if !strings.Contains(said, tc.says) || strings.Count(said, res.OrderID) != 1 || !strings.Contains(said, "unless the person wants a second order") {
					t.Errorf("said %q", said)
				}
				if strings.Contains(strings.ToLower(said), "finish") {
					t.Errorf("sends the person to the app to pay: %q", said)
				}
			})
		}
	}
	t.Run("Yandex Eats refuses the purchase", func(t *testing.T) {
		t.Parallel()
		w := newWorld(t)
		first, err := w.place(w.milkOrder(t))
		if err != nil || first.Status != StatusPlaced {
			t.Fatalf("result = %+v, %v", first, err)
		}
		q := w.milkOrder(t)
		w.fake.SetPurchaseMode(devwolt.PurchaseRefused)
		res, err := w.place(q)
		said := res.Earlier + " " + strings.Join(res.Notes, " ") + " " + res.Reason
		if err != nil || res.Status != StatusNeedsApp || strings.Count(said, first.OrderID) != 1 || strings.Contains(strings.ToLower(said), "finish") {
			t.Fatalf("result = %+v, %v", res, err)
		}
	})
}

func TestAQuoteNamesAnOrderJustPlacedAtTheStoreForADay(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	res, err := w.place(w.milkOrder(t))
	if err != nil || res.Status != StatusPlaced {
		t.Fatalf("result = %+v, %v", res, err)
	}
	// Each time, not only the first.
	for range 2 {
		if q := w.milkOrder(t); !strings.Contains(q.Earlier, "order "+res.OrderID+", started 2026-01-05 12:00 UTC for "+moneyText(q.Total)) {
			t.Fatalf("earlier = %q", q.Earlier)
		}
	}
	w.now = noon.Add(25 * time.Hour)
	if q := w.milkOrder(t); q.Earlier != "" {
		t.Fatalf("an old order is still named: %q", q.Earlier)
	}
}

// The answer that an order may be a second one must not hang on what was tried since.
func TestAFailedAttemptDoesNotHideAnOrderJustPlacedAtTheStore(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	res, err := w.place(w.milkOrder(t))
	if err != nil || res.Status != StatusPlaced {
		t.Fatalf("result = %+v, %v", res, err)
	}
	w.now = noon.Add(time.Minute)
	w.answer = &wolt.Outcome{Kind: wolt.OutcomeNeedsApp, Reason: "refused"}
	if res, err := w.place(w.milkOrder(t)); err != nil || res.Status != StatusNeedsApp {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if q := w.prepare(t, northside); !strings.Contains(q.Earlier, res.OrderID) {
		t.Fatalf("earlier = %q", q.Earlier)
	}
}

func TestABasketWoltRefusesToRemoveSaysTheStepAndStatus(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.deleteRefused = &wolt.StatusError{Status: http.StatusUnprocessableEntity}
	res, err := w.place(w.milkOrder(t))
	if err != nil || res.Status != StatusPlaced {
		t.Fatalf("result = %+v, %v", res, err)
	}
	_, err = w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
	refusedAs(t, err, VerbPrepare, res.OrderID, "the removal of the basket (status 422)")
}

// Each call reads the store page and the items once, and placing reads everything afresh.
func TestPricingAnOrderAsksForNothingTwice(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var asked []string
	w := newWorldVia(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			mu.Lock()
			asked = append(asked, r.URL.Path)
			mu.Unlock()
			next.ServeHTTP(rw, r)
		})
	})
	w.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
	count := func(what string, call func()) {
		mu.Lock()
		asked = nil
		mu.Unlock()
		call()
		mu.Lock()
		defer mu.Unlock()
		page, items, addresses := 0, 0, 0
		for _, path := range asked {
			if path == "/v2/delivery/info" {
				addresses++
			}
			if strings.HasSuffix(path, "/dynamic/") {
				page++
			}
			if strings.HasSuffix(path, "/assortment/items") {
				items++
			}
		}
		t.Logf("%s: %d requests", what, len(asked))
		if page != 1 || items != 1 || addresses != 1 {
			t.Errorf("%s asked for the store page %d times, the items %d times and the addresses %d times: %q", what, page, items, addresses, asked)
		}
	}
	var q Quote
	count("prepare", func() { q = w.prepare(t, northside) })
	count("place", func() {
		if res, err := w.place(q); err != nil || res.Status != StatusPlaced {
			t.Fatalf("result = %+v, %v", res, err)
		}
	})
}

func TestUnclearNamesOnlyTheStoresWhereAnOrderMayStand(t *testing.T) {
	t.Parallel()
	open := func(store string, state accounts.AttemptState) accounts.Attempt {
		return accounts.Attempt{Store: store, State: state, StartedAt: noon, Total: eur(1250)}
	}
	p := &Placer{Attempts: &memAccounts{rec: accounts.Record{Attempts: []accounts.Attempt{
		open("sending", accounts.AttemptSending),
		open("unknown", accounts.AttemptUnknown),
		open("placed", accounts.AttemptPlaced),
		open("failed", accounts.AttemptFailed),
		open("not asked", accounts.AttemptUnknown),
	}}}}
	got, err := p.Unclear(context.Background(), "acct", "sending", "unknown", "placed", "failed", "never ordered")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, store := range []string{"sending", "unknown"} {
		for _, w := range []string{"2026-01-05 12:00 UTC", "EUR 12.50", "may have gone through", "resolve_order"} {
			if !strings.Contains(got[store], w) {
				t.Errorf("%s: %q lacks %q", store, got[store], w)
			}
		}
	}
}

func TestUnclearNamesTheBasketAnOrderWasPlacedFromByItsOwnID(t *testing.T) {
	t.Parallel()
	from := func(basket, order string, state accounts.AttemptState, pending bool) accounts.Attempt {
		return accounts.Attempt{Store: "shop", BasketID: basket, OrderID: order, State: state, BasketPending: pending}
	}
	p := &Placer{Attempts: &memAccounts{rec: accounts.Record{Attempts: []accounts.Attempt{
		from("left", "0000000000000000000a0001", accounts.AttemptPlaced, true),
		from("unnamed", "", accounts.AttemptPlaced, true),
		from("gone", "0000000000000000000a0002", accounts.AttemptPlaced, false),
		from("failed", "", accounts.AttemptFailed, false),
	}}}}
	got, err := p.Unclear(context.Background(), "acct", "shop", "left", "unnamed", "gone", "failed", "new basket")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %q, %v", got, err)
	}
	for basket, named := range map[string]string{"left": "as order 0000000000000000000a0001", "unnamed": "already ordered"} {
		if w := got[basket]; !strings.Contains(w, named) || !strings.Contains(w, "do not pay") || !strings.Contains(w, "clear_baskets") {
			t.Errorf("%s: %q", basket, w)
		}
	}
}

func TestUnclearNamesAnOrderJustPlacedAtTheStoreOnce(t *testing.T) {
	t.Parallel()
	const first, second = "0000000000000000000a0001", "0000000000000000000a0002"
	placed := func(id string, since time.Duration, pending bool) accounts.Attempt {
		return accounts.Attempt{Store: "shop", OrderID: id, BasketID: "ordered", State: accounts.AttemptPlaced, BasketPending: pending, StartedAt: noon.Add(-since)}
	}
	open := accounts.Attempt{Store: "shop", State: accounts.AttemptUnknown, StartedAt: noon}
	for name, tc := range map[string]struct {
		attempts []accounts.Attempt
		basket   string
		on, says string // where the only warning is, and what it names
	}{
		"whose basket is gone":         {[]accounts.Attempt{placed(first, 2*time.Hour, false), placed(second, time.Hour, false)}, "new", "shop", second},
		"whose basket has a new id":    {[]accounts.Attempt{placed(first, time.Hour, true)}, "new", "shop", first},
		"whose basket warns by itself": {[]accounts.Attempt{placed(first, time.Hour, true)}, "ordered", "ordered", first},
		"before an unclear one":        {[]accounts.Attempt{placed(first, time.Hour, false), open}, "new", "shop", "may have gone through"},
		"more than a day ago":          {[]accounts.Attempt{placed(first, 25*time.Hour, false)}, "new", "", ""},
	} {
		p := &Placer{Now: func() time.Time { return noon }, Attempts: &memAccounts{rec: accounts.Record{Attempts: tc.attempts}}}
		got, err := p.Unclear(context.Background(), "acct", "shop", tc.basket, "another shop")
		if err != nil || (tc.on == "") != (len(got) == 0) || len(got) > 1 || !strings.Contains(got[tc.on], tc.says) {
			t.Errorf("%s: got %q, %v", name, got, err)
		}
	}
}

// With ordering off on the server the tools that settle and prepare orders are not there.
func TestUnclearWithOrderingOffNamesNoOrderingTool(t *testing.T) {
	t.Parallel()
	p := &Placer{Now: func() time.Time { return noon }, OrderingOff: true, Attempts: &memAccounts{rec: accounts.Record{Attempts: []accounts.Attempt{
		{Store: "unclear", State: accounts.AttemptUnknown, StartedAt: noon},
		{Store: "ordered", State: accounts.AttemptPlaced, StartedAt: noon, BasketID: "left", BasketPending: true},
		{Store: "placed", State: accounts.AttemptPlaced, StartedAt: noon},
	}}}}
	got, err := p.Unclear(context.Background(), "acct", "unclear", "left", "placed")
	if err != nil || len(got) != 3 {
		t.Fatalf("got %q, %v", got, err)
	}
	for id, said := range got {
		if !strings.Contains(said, "order_history") {
			t.Errorf("%s: %q does not name order_history", id, said)
		}
		for _, tool := range []string{"resolve_order", "prepare_order", "place_order"} {
			if strings.Contains(said, tool) {
				t.Errorf("%s: %q names %s", id, said, tool)
			}
		}
	}
	for _, s := range []string{"stays until ordering is turned on", "go by what they found"} {
		if !strings.Contains(got["unclear"], s) {
			t.Errorf("%q does not say %q", got["unclear"], s)
		}
	}
	for _, id := range []string{"unclear", "left"} {
		if !strings.Contains(got[id], "Yandex Eats app") {
			t.Errorf("%s: %q does not name the Yandex Eats app", id, got[id])
		}
	}
}

func TestTheWarningOnAnOrderedBasketGivesTheWayOutOfTheRefusal(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.beforeSend = func() { w.addRye(t) }
	q := w.milkOrder(t)
	if res, err := w.place(q); err != nil || !res.BasketLeft {
		t.Fatalf("result = %+v, %v", res, err)
	}
	_, refusal := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
	refusedAs(t, refusal, VerbPrepare, basketWayOut)
	got, err := w.p.Unclear(context.Background(), "acct", northside, q.Bill.Basket.ID)
	if err != nil || !strings.Contains(got[q.Bill.Basket.ID], basketWayOut) {
		t.Fatalf("got %q, %v", got, err)
	}
}

// An id from an unclear answer may name an earlier order, which says nothing about this one.
func TestAnIDThatIsNotThisAttemptsOrderSettlesAndDeletesNothing(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status  string
		placed  time.Time
		held    bool
		undated bool
	}{
		"an older order going ahead":     {status: devwolt.StatusReceived, placed: noon.Add(-time.Hour)},
		"an older order cancelled":       {status: "cancelled", placed: noon.Add(-time.Hour)},
		"an order another attempt holds": {status: devwolt.StatusReceived, placed: noon, held: true},
		"one made shortly before":        {status: devwolt.StatusReceived, placed: noon.Add(-5 * time.Minute)},
		"one made shortly before, gone":  {status: "cancelled", placed: noon.Add(-5 * time.Minute)},
		"an order without a time":        {status: devwolt.StatusReceived, placed: noon, undated: true},
		"a cancelled one without a time": {status: "cancelled", placed: noon, undated: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			other := w.fake.AddOrder(northside, map[string]int{milk: 1}, tc.status, tc.placed)
			w.undated = map[string]bool{other: tc.undated}
			if tc.held {
				w.acc.rec.Attempts = append(w.acc.rec.Attempts, accounts.Attempt{Key: "earlier", Store: northside, OrderID: other,
					State: accounts.AttemptPlaced, StartedAt: noon.Add(-time.Hour), FinishedAt: noon, Total: eur(100)})
			}
			w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: other}
			if res, err := w.place(w.milkOrder(t)); err != nil || res.Status != StatusUnknown {
				t.Fatalf("result = %+v, %v", res, err)
			}
			w.answer = nil
			_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
			refusedAs(t, err, VerbPrepare, "may have gone through")
			a := w.acc.attempts()
			if a[len(a)-1].State != accounts.AttemptUnknown || !w.basketLeft(t, northside) {
				t.Fatalf("attempts = %+v", a)
			}
			// The person can still settle it as ordered.
			if res, err := w.resolve(true); err != nil || res.Status != StatusPlaced {
				t.Fatalf("resolve = %+v, %v", res, err)
			}
		})
	}
}

// The attempt's own order is dated at its start or later, give or take the two clocks.
func TestAnOrderDatedToTheAttemptSettlesIt(t *testing.T) {
	t.Parallel()
	for name, placed := range map[string]time.Time{
		"just after the start":        noon.Add(time.Second),
		"behind by the clocks' drift": noon.Add(-30 * time.Second),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			id := w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, placed)
			w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: id}
			if res, err := w.place(w.milkOrder(t)); err != nil || res.Status != StatusUnknown {
				t.Fatalf("result = %+v, %v", res, err)
			}
			w.answer = nil
			_, err := w.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
			refusedAs(t, err, VerbPrepare, "no basket")
			if a := w.acc.attempts(); a[0].State != accounts.AttemptPlaced || w.basketLeft(t, northside) {
				t.Fatalf("attempts = %+v", a)
			}
		})
	}
}

func TestAnEarlierOrderNamedForTheUnclearOneDoesNotHideALaterOne(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.fake.SetPurchaseMode(devwolt.PurchaseCut)
	earlier := w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon.Add(-time.Hour))
	w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: earlier}
	if _, err := w.place(w.milkOrder(t)); err != nil {
		t.Fatal(err)
	}
	later := w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, noon.Add(time.Second))
	w.now = noon.Add(notOrderedAfter)
	_, err := w.resolve(false)
	refusedAs(t, err, VerbResolve, later, "may be that order")
}

// Advising "ordered" for an order that cannot be this one would record an order that may not exist.
func TestNotOrderedSaysWhenTheNamedOrderMayBeAnother(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		placed  time.Time
		undated bool
		says    []string
	}{
		"made shortly before the attempt": {placed: noon.Add(-5 * time.Minute),
			says: []string{"made shortly before the unclear order was started", "do not record this one as ordered", "order in the Yandex Eats app"}},
		"without a time": {placed: noon, undated: true,
			says: []string{"without the time it was placed", "do not record this one as ordered", "order in the Yandex Eats app"}},
		"made since the attempt": {placed: noon, says: []string{"call resolve_order with ordered: that never sends anything"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.fake.SetPurchaseMode(devwolt.PurchaseCut)
			id := w.fake.AddOrder(northside, map[string]int{milk: 8}, devwolt.StatusReceived, tc.placed)
			w.undated = map[string]bool{id: tc.undated}
			w.answer = &wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: id}
			if _, err := w.place(w.milkOrder(t)); err != nil {
				t.Fatal(err)
			}
			w.now = noon.Add(notOrderedAfter)
			_, err := w.resolve(false)
			refusedAs(t, err, VerbResolve, tc.says...)
			if len(tc.says) == 1 && strings.Contains(err.Error(), "do not record") {
				t.Errorf("err = %v", err)
			}
			if a := w.acc.attempts(); a[0].State != accounts.AttemptUnknown {
				t.Fatalf("attempts = %+v", a)
			}
		})
	}
}
