//go:build unported

package order

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const simAccount = "acc"

// maxHistoryLag is the longest Yandex Eats takes to list a new order in the history, in the model. It is
// shorter than the wait before an order may be recorded as not made, which is what makes that wait
// enough.
const maxHistoryLag = notOrderedAfter - time.Minute

// flakyStore is the account store whose next write can be made to fail, as a full disk would.
type flakyStore struct {
	*memAccounts
	mu   sync.Mutex
	fail bool
	err  error // what that write fails with, in place of a full disk
}

func (k *flakyStore) arm() {
	k.mu.Lock()
	k.fail = true
	k.mu.Unlock()
}

func (k *flakyStore) Update(id string, fn func(*accounts.Record) error) error {
	k.mu.Lock()
	failed := k.fail
	k.fail = false
	k.mu.Unlock()
	if failed {
		if k.err != nil {
			return k.err
		}
		return errors.New("disk full")
	}
	return k.memAccounts.Update(id, fn)
}

// shopSim is what the model knows about one store.
type shopSim struct {
	id         string
	next       string            // what the next purchase does
	failEnd    bool              // the write that ends the next purchase's attempt fails
	unsure     bool              // the latest purchase may have made an order the record does not show
	blind      bool              // ... and the record cannot find it out by Yandex Eats' id either
	pending    string            // the order Yandex Eats named for the latest purchase
	last       string            // the order the latest purchase really made
	addDuring  bool              // the person adds to the basket while the next purchase is sent
	lastBasket map[string]string // by login, the id of the basket the store had last
}

type basketKey struct {
	id  string
	gen int
}

type orderRec struct {
	store  string
	at     time.Time
	lag    time.Duration // how long Yandex Eats takes to list it in the history
	status string
	basket basketKey // zero for an order not made by a purchase of ours
	login  string
	hidden string // what its details lack: "all" of them, or their "date"
}

// sim is Yandex Eats and the account store in memory, scripted step by step, with a model of what Yandex Eats
// really holds, so that it can say when an order went out that should not have, or when an order
// was recorded as not made that was. It is safe for one goroutine per store.
type sim struct {
	mu sync.Mutex // guards all that follows, and the baskets and bill of the fake
	*fake
	acc *memAccounts
	end *flakyStore
	now time.Time
	p   *Placer
	alt *Placer // another process on the same record, with codes of its own

	// login is the Yandex login linked now, whose access token is its name. Each has its own baskets, by
	// whose, and its own orders.
	login string
	whose map[string]string

	shops       []*shopSim
	lookup      string // how an order is answered by id: normal, error or not found
	deleteFails bool

	seq, basketSeq int
	orders         map[string]*orderRec
	order          []string // their ids, oldest first
	gen            map[string]int
	quoted         map[string]int    // by code, how many orders there were when it was made
	elsewhere      map[string]bool   // the codes that the other process made
	sent           map[basketKey]int // how many lines each basket had when it was last sent as an order

	purchases int
	violation string
}

func newSim() *sim {
	f := happy()
	f.bill.Checkout.Toasts = nil
	f.baskets = nil
	acc := &memAccounts{rec: accounts.Record{Settings: f.set}}
	s := &sim{fake: f, acc: acc, end: &flakyStore{memAccounts: acc}, now: noon.Add(-time.Minute), lookup: "normal",
		orders: map[string]*orderRec{}, login: "one", whose: map[string]string{}, gen: map[string]int{}, sent: map[basketKey]int{}, quoted: map[string]int{}, elsewhere: map[string]bool{}}
	for _, id := range []string{"v1", "v2"} {
		st := &shopSim{id: id, next: "ok", lastBasket: map[string]string{}}
		s.shops = append(s.shops, st)
		s.refill(st, false)
	}
	s.now = noon
	s.restart()
	return s
}

func (s *sim) clock() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now
}

func (s *sim) restart() {
	accounts.MarkStaleSending(&s.acc.rec, s.now)
	for _, p := range []**Placer{&s.p, &s.alt} {
		*p = &Placer{Preparer: &Preparer{Accounts: s, Wolt: s, Shop: s, Quotes: &Quotes{Now: s.clock}},
			Wolt: s, Attempts: s.end, Now: s.clock}
	}
}

func (s *sim) flag(format string, a ...any) {
	if s.violation == "" {
		s.violation = fmt.Sprintf(format, a...)
	}
}

func (s *sim) shop(id string) *shopSim {
	for _, st := range s.shops {
		if st.id == id {
			return st
		}
	}
	return nil
}

func (s *sim) otherShop(st *shopSim) *shopSim {
	if s.shops[0] == st {
		return s.shops[1]
	}
	return s.shops[0]
}

// basketsOf are the login's baskets. The caller holds the lock.
func (s *sim) basketsOf(login string) []wolt.Basket {
	return slices.DeleteFunc(slices.Clone(s.baskets), func(b wolt.Basket) bool { return s.whose[b.ID] != login })
}

func (s *sim) basketAt(store, login string) (wolt.Basket, bool) {
	return shop.FindBasket(s.basketsOf(login), store)
}

// drop is the linked login's basket at the store going away. The caller holds the lock.
func (s *sim) drop(st *shopSim) {
	s.baskets = slices.DeleteFunc(s.baskets, func(b wolt.Basket) bool { return b.VenueID == st.id && s.whose[b.ID] == s.login })
}

func (s *sim) WithSession(ctx context.Context, _ string, fn func(context.Context, string) error) error {
	s.mu.Lock()
	tok := s.login
	s.mu.Unlock()
	return fn(ctx, tok)
}

func (s *sim) DeliveryInfo(_ context.Context, tok string) ([]wolt.Address, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	addrs := slices.Clone(s.addrs)
	for i := range addrs {
		addrs[i].UserID = tok
	}
	return addrs, nil
}

// refill puts a basket back at the store if it has none, with the id of the last one when same.
func (s *sim) refill(st *shopSim, same bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.basketAt(st.id, s.login); ok {
		return
	}
	id := st.lastBasket[s.login]
	if id == "" || !same {
		s.basketSeq++
		id = fmt.Sprintf("b%023x", s.basketSeq)
	}
	st.lastBasket[s.login], s.whose[id] = id, s.login
	s.gen[id]++
	s.baskets = append(s.baskets, wolt.Basket{ID: id, VenueID: st.id, Slug: "shop", Currency: "EUR", Updated: s.now.Unix(),
		Items: []wolt.BasketItem{{ID: "i1", Name: "Milk", Count: 1, Price: 900, Available: true}}})
}

// add is the person adding to the login's basket at the store, if it has one. The caller holds the lock.
func (s *sim) add(st *shopSim, login string) {
	for i := range s.baskets {
		if b := &s.baskets[i]; b.VenueID == st.id && s.whose[b.ID] == login {
			b.Items = append(slices.Clone(b.Items), wolt.BasketItem{ID: "i2", Name: "Bread", Count: 1, Price: 300, Available: true})
			b.Updated = s.now.Unix()
		}
	}
}

// pass lets time go by between the steps of the stores, never inside one, as the clock of a purchase
// is read in it.
func (s *sim) pass(d time.Duration) {
	for _, st := range s.shops {
		defer shop.Lock(simAccount, st.id)()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = s.now.Add(d)
}

func (s *sim) Baskets(_ context.Context, tok string) ([]wolt.Basket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.basketsOf(tok), nil
}

func (s *sim) Quote(ctx context.Context, tok string, b wolt.Basket, addr wolt.Address) (shop.Bill, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fake.Quote(ctx, tok, b, addr)
}

// newOrder makes an order at the store that really exists, from the basket when given.
func (s *sim) newOrder(store, login string, basket basketKey) string {
	s.seq++
	id := fmt.Sprintf("%024x", s.seq)
	s.orders[id] = &orderRec{store: store, at: s.now, lag: time.Duration(s.seq%10) * maxHistoryLag / 9, status: "received", basket: basket, login: login}
	s.order = append(s.order, id)
	return id
}

// FailedOrders finds none: what the gate guards does not depend on why an order failed.
func (s *sim) FailedOrders(context.Context, string, time.Time, int) ([]wolt.FailedOrder, error) {
	return nil, nil
}

func (s *sim) Purchase(_ context.Context, tok string, r wolt.PurchaseRequest) wolt.Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.shop(r.VenueID)
	s.purchases++
	var from basketKey
	if b, ok := s.basketAt(st.id, tok); ok {
		from = basketKey{b.ID, s.gen[b.ID]}
		s.sent[from] = len(b.Items)
	}
	if st.addDuring {
		st.addDuring = false
		s.add(st, tok)
	}
	if st.unsure {
		s.flag("purchase %d at %s went out while an earlier one may stand", s.purchases, st.id)
	}
	for _, id := range s.order {
		if o := s.orders[id]; o.basket == from && o.status != "cancelled" {
			s.flag("purchase %d at %s ordered a basket that was already ordered", s.purchases, st.id)
		}
	}
	st.last, st.pending = "", ""
	made := func() string {
		st.last = s.newOrder(st.id, tok, from)
		return st.last
	}
	var out wolt.Outcome
	switch st.next {
	case "ok":
		out = wolt.Outcome{Kind: wolt.OutcomeSuccess, OrderID: made(), Charged: wolt.Money{Amount: r.Total, Currency: r.Currency}}
	case "lost": // it went through and the answer was lost
		made()
		out = wolt.Outcome{Kind: wolt.OutcomeUnknown}
	case "cut": // it never reached Yandex Eats
		out = wolt.Outcome{Kind: wolt.OutcomeUnknown}
	case "named":
		st.pending = made()
		out = wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: st.pending}
	case "named-not": // Yandex Eats named an order that does not exist
		s.seq++
		st.pending = fmt.Sprintf("%024x", s.seq)
		out = wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: st.pending}
	case "named-earlier": // it went through, and Yandex Eats named an earlier order at this store
		out = wolt.Outcome{Kind: wolt.OutcomeUnknown}
		for _, id := range s.order {
			if o := s.orders[id]; o.store == st.id && o.login == tok {
				out.OrderID = id
			}
		}
		made()
	case "named-other": // it went through, and Yandex Eats named an order at the other store
		made()
		other := s.otherShop(st)
		if len(s.order) > 0 {
			for _, id := range slices.Backward(s.order) {
				if o := s.orders[id]; o.store == other.id && o.login == tok {
					st.pending = id
					break
				}
			}
		}
		if st.pending == "" {
			st.pending = s.newOrder(other.id, tok, basketKey{})
		}
		out = wolt.Outcome{Kind: wolt.OutcomeUnknown, OrderID: st.pending}
	default:
		out = wolt.Outcome{Kind: wolt.OutcomeNeedsApp, Reason: "refused"}
	}
	st.unsure = out.Kind == wolt.OutcomeUnknown
	if st.failEnd {
		st.failEnd = false
		st.unsure, st.blind = true, true
		s.end.arm()
	}
	return out
}

func (s *sim) OrderByID(_ context.Context, tok, id string) (*wolt.Tracking, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.lookup {
	case "error":
		return nil, &wolt.TransientError{Reason: "timeout"}
	case "not found":
		return nil, &wolt.StatusError{Status: 404}
	}
	o := s.orders[id]
	if o == nil || o.login != tok || o.hidden == "all" {
		return nil, &wolt.StatusError{Status: 404}
	}
	if o.hidden == "date" {
		return &wolt.Tracking{OrderID: id, StoreID: o.store, StatusCode: o.status}, nil
	}
	// An order Yandex Eats named, found at its own store, settles the attempt.
	for _, st := range s.shops {
		if st.pending == id && st.id == o.store && !st.blind {
			st.unsure = false
		}
	}
	return &wolt.Tracking{OrderID: id, StoreID: o.store, StatusCode: o.status, PlacedAt: o.at}, nil
}

func (s *sim) HistoryPage(_ context.Context, tok string, _ int) ([]wolt.Order, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []wolt.Order
	for _, id := range slices.Backward(s.order) {
		if o := s.orders[id]; o.login == tok && !s.now.Before(o.at.Add(o.lag)) {
			out = append(out, wolt.Order{ID: id, StoreID: o.store, Placed: o.at.Format(listedDate)})
		}
	}
	return out, false, nil
}

func (s *sim) DeleteBaskets(_ context.Context, tok string, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteFails {
		return &wolt.TransientError{Reason: "status 503"}
	}
	s.baskets = slices.DeleteFunc(s.baskets, func(b wolt.Basket) bool {
		if !slices.Contains(ids, b.ID) || s.whose[b.ID] != tok {
			return false
		}
		// The person only ever adds, so as many lines are the same lines.
		if s.sent[basketKey{b.ID, s.gen[b.ID]}] != len(b.Items) {
			s.flag("a basket at %s was deleted with items that no order was sent for", b.VenueID)
		}
		return true
	})
	return nil
}

// simSteps are the steps a run draws from; preparing and placing come up most, so runs reach far.
var simSteps = []string{
	"prepare", "prepare", "prepare", "prepare elsewhere", "prepare elsewhere", "place last", "place last", "place last", "place any", "place earlier", "place earlier", "later 1", "later 5", "later 11", "later 60",
	"next ok", "next lost", "next cut", "next named", "next named-not", "next named-other", "next named-earlier", "next refused",
	"lookup normal", "lookup cancelled", "lookup not found", "lookup error",
	"delete fails", "delete works", "resolve ordered", "resolve not ordered", "resolve not ordered",
	"refill new", "refill same", "refill same", "add now", "add while sending", "clear", "new id", "new id", "new id", "cancel", "link one", "link two", "hide all", "hide date",
	"restart", "write fails",
}

// concurrentSteps are those that do not need the whole server to stop.
var concurrentSteps = slices.DeleteFunc(slices.Clone(simSteps), func(op string) bool { return op == "restart" || op == "write fails" })

func (s *sim) step(ctx context.Context, op string, st *shopSim, codes *[]Quote, rng *rand.Rand) {
	place := func(q Quote) {
		s.mu.Lock()
		before, p := len(s.order), s.p
		if s.elsewhere[q.Code] {
			p = s.alt
		}
		s.mu.Unlock()
		res, err := p.Place(ctx, simAccount, q.Code, q.StoreID, q.Total)
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil || res.Status != StatusPlaced || res.Reused {
			return
		}
		for _, id := range s.order[s.quoted[q.Code]:before] {
			if o := s.orders[id]; o.store == q.StoreID && o.basket.id != "" && o.status != "cancelled" {
				s.flag("a code at %s was ordered though order %s went through since it was made", q.StoreID, id)
			}
		}
	}
	switch kind, arg, _ := strings.Cut(op, " "); kind {
	case "prepare":
		p := s.p
		if arg == "elsewhere" {
			p = s.alt
		}
		if q, err := p.Prepare(ctx, simAccount, shop.Venue{ID: st.id}); err == nil {
			*codes = append(*codes, q)
			s.mu.Lock()
			s.quoted[q.Code], s.elsewhere[q.Code] = len(s.order), arg == "elsewhere"
			s.mu.Unlock()
		}
	case "place":
		if len(*codes) == 0 {
			return
		}
		switch arg {
		case "last":
			place((*codes)[len(*codes)-1])
		case "earlier": // the one made before the last
			place((*codes)[max(len(*codes)-2, 0)])
		default:
			place((*codes)[rng.IntN(len(*codes))])
		}
	case "restart":
		s.restart()
	case "later":
		min := map[string]int{"1": 1, "5": 5, "11": 11, "60": 60}[arg]
		s.pass(time.Duration(min) * time.Minute)
	case "next":
		s.mu.Lock()
		st.next = arg
		s.mu.Unlock()
	case "write":
		s.mu.Lock()
		st.failEnd = true
		s.mu.Unlock()
	case "lookup":
		s.mu.Lock()
		s.lookup = arg
		if arg == "cancelled" { // the latest order is cancelled, and lookups go back to normal
			s.lookup = "normal"
			if o := s.orders[st.last]; o != nil {
				o.status = "cancelled"
			}
		}
		s.mu.Unlock()
	case "cancel":
		s.mu.Lock()
		if o := s.orders[st.last]; o != nil {
			o.status = "cancelled"
		}
		s.mu.Unlock()
	case "hide":
		s.mu.Lock()
		if o := s.orders[st.last]; o != nil {
			o.hidden = arg
		}
		s.mu.Unlock()
	case "delete":
		s.mu.Lock()
		s.deleteFails = arg == "fails"
		s.mu.Unlock()
	case "refill":
		s.refill(st, arg == "same")
		s.pass(time.Second)
	case "add":
		s.mu.Lock()
		if arg == "now" {
			s.add(st, s.login)
		} else {
			st.addDuring = true
		}
		s.mu.Unlock()
		s.pass(time.Second)
	case "new": // Yandex Eats gives the basket another id, with the same things in it
		s.mu.Lock()
		s.drop(st)
		s.mu.Unlock()
		s.refill(st, false)
		s.pass(time.Second)
	case "link":
		s.mu.Lock()
		s.login = arg
		s.mu.Unlock()
	case "clear":
		s.mu.Lock()
		s.drop(st)
		s.mu.Unlock()
	case "resolve":
		ordered := arg == "ordered"
		_, err := s.p.Resolve(ctx, simAccount, st.id, ordered, "an email from Yandex Eats")
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			return
		}
		if o := s.orders[st.last]; !ordered && o != nil && o.status != "cancelled" {
			s.flag("recorded as not ordered at %s while order %s exists", st.id, st.last)
		}
		st.unsure, st.blind = false, false
	}
}

// drive runs a script of steps at random against the stores it is given, and says what it did.
func (s *sim) drive(ctx context.Context, rng *rand.Rand, steps []string, stores []*shopSim, n int, done *[]string) {
	var codes []Quote
	for range n {
		op := steps[rng.IntN(len(steps))]
		st := stores[rng.IntN(len(stores))]
		*done = append(*done, st.id+" "+op)
		s.step(ctx, op, st, &codes, rng)
	}
}

// quiet silences the log of a placer whose end-of-attempt writes are made to fail.
func quiet(t *testing.T) {
	t.Helper()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
}

func (s *sim) failure() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.violation
}

func (s *sim) placeNew(t *testing.T, ctx context.Context, st *shopSim) {
	t.Helper()
	q, err := s.p.Prepare(ctx, simAccount, shop.Venue{ID: st.id})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.p.Place(ctx, simAccount, q.Code, q.StoreID, q.Total); err != nil {
		t.Fatal(err)
	}
}

func TestNoSecondPurchaseGoesOutWhileAnEarlierOneMayStandAndNoRealOrderIsRecordedAsNotMade(t *testing.T) {
	quiet(t)
	rng := rand.New(rand.NewPCG(1, 2))
	ctx := context.Background()
	for run := range 4000 {
		s := newSim()
		var done []string
		s.drive(ctx, rng, simSteps, s.shops, 60, &done)
		if v := s.failure(); v != "" {
			t.Fatalf("run %d: %s after: %s", run, v, strings.Join(done, ", "))
		}
	}
}

func TestTwoStoresOrderingAtOnceNeverBreakTheRules(t *testing.T) {
	quiet(t)
	ctx := context.Background()
	for run := range 400 {
		s := newSim()
		done := make([][]string, len(s.shops))
		var wg sync.WaitGroup
		for i, st := range s.shops {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := rand.New(rand.NewPCG(uint64(run), uint64(i+1)))
				s.drive(ctx, rng, concurrentSteps, []*shopSim{st}, 60, &done[i])
			}()
		}
		wg.Wait()
		if v := s.failure(); v != "" {
			t.Fatalf("run %d: %s after: %s | %s", run, v, strings.Join(done[0], ", "), strings.Join(done[1], ", "))
		}
	}
}
