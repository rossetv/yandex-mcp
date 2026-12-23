package order

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const (
	noodles = "paper_lantern_north"
	grocer  = "green_crate"
	tea     = "1001"
	bowl    = "1003"

	person, stranger = "aa11bb22cc33dd44", "ee55ff66aa77bb88"

	ordersPath    = "/api/v1/orders"
	addressesPath = "/api/v3/user/addresses"
	checkoutPath  = "/api/v2/cart/go-checkout"
	awaitingPath  = "/api/v1/orders/awaiting-payment"
)

var (
	ctx   = context.Background()
	noon  = time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	at    = yandex.Point{Lat: 51.1283, Lon: 71.4305}
	soy   = yandex.Pick{GroupID: "1031", OptionID: "1311", Count: 1}
	penut = yandex.Pick{GroupID: "1031", OptionID: "1312", Count: 1}
)

func kzt(tenge int64) yandex.Money { return yandex.Money{Amount: tenge * 100, Currency: "KZT"} }

type env struct {
	t        *testing.T
	dev      *devyandex.Server
	url      string
	store    *accounts.Store
	sessions *accounts.Sessions
	p        *Placer

	mu  sync.Mutex
	now time.Time
	// intercept answers a request itself, or lets it through by returning false.
	intercept func(w http.ResponseWriter, r *http.Request) bool
	followed  []string
}

func (e *env) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

func (e *env) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = e.now.Add(d)
}

// newEnv is a person who may order up to 100000 KZT to their first address, with one saved card.
func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvAt(t, "yandex.example.com")
}

// newEnvAt is newEnv on a client of the host, whose requests go to the fake all the same.
func newEnvAt(t *testing.T, host string) *env {
	t.Helper()
	t.Parallel()
	e := &env{t: t, dev: devyandex.New(), now: noon}
	e.dev.SetClock(e.clock)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		f := e.intercept
		e.mu.Unlock()
		if f == nil || !f(w, r) {
			e.dev.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	e.url = ts.URL
	v, err := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	must(t, err)
	e.store = accounts.New(v, t.TempDir(), 5)
	client := yandex.New(host, yandex.WithBaseURL(ts.URL), yandex.WithPace(10000, 10000),
		yandex.WithClock(e.clock), yandex.WithOrdering())
	e.sessions = accounts.NewSessions(e.store, client, accounts.Config{Now: e.clock})
	must(t, e.store.Create(person, noon))
	e.link(devyandex.SessionA)
	e.p = &Placer{
		Preparer: &Preparer{Accounts: e.sessions, Quotes: &Quotes{Now: e.clock}},
		Attempts: e.store, Now: e.clock, PlaceWait: 20 * time.Millisecond, CheckWait: 20 * time.Millisecond, EmptyWait: 20 * time.Millisecond,
	}
	e.p.follow = func(_, key string) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.followed = append(e.followed, key)
	}
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// link links the person as a login and sets their choices again, as linking clears them.
func (e *env) link(session string) {
	e.t.Helper()
	must(e.t, e.sessions.LinkWithCookie(ctx, person, session, session, nil))
	addresses, err := e.sessions.Addresses(ctx, person)
	must(e.t, err)
	limit := kzt(100000)
	e.settings(func(s *accounts.Settings) {
		s.AddressID, s.Ordering, s.Limit = addresses.Addresses[0].ID, true, &limit
	})
}

func (e *env) settings(change func(*accounts.Settings)) {
	e.t.Helper()
	must(e.t, e.store.Update(person, func(r *accounts.Record) error { change(&r.Settings); return nil }))
}

func (e *env) on(f func(w http.ResponseWriter, r *http.Request) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.intercept = f
}

// before runs f ahead of the first request to path that follows, which is then answered as usual.
func (e *env) before(path string, f func(r *http.Request)) {
	var once sync.Once
	e.on(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == path {
			once.Do(func() { f(r) })
		}
		return false
	})
}

// answer replaces the answer to every request of path.
func (e *env) answer(path string, status int, body string) {
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != path {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return true
	})
}

func (e *env) add(slug, item string, quantity int, picks ...yandex.Pick) {
	e.t.Helper()
	out, err := shop.Update(ctx, e.sessions, person, slug, at, []shop.Line{{ItemID: item, Quantity: &quantity, Options: picks}})
	must(e.t, err)
	if r := out.Outcomes[0]; r.Result != "added" && r.Result != "changed" {
		e.t.Fatalf("not added: %+v", r)
	}
}

// quoted is a quote for two cups of tea.
func (e *env) quoted() Quote {
	e.t.Helper()
	e.add(noodles, tea, 5)
	q, err := e.p.Prepare(ctx, person, noodles, false)
	must(e.t, err)
	return q
}

func (e *env) place(q Quote) (Result, error) {
	return e.p.Place(ctx, person, q.Code, q.Store, q.Total)
}

func (e *env) placed(q Quote) Result {
	e.t.Helper()
	res, err := e.place(q)
	must(e.t, err)
	return res
}

func (e *env) posts() int { return e.dev.Count("POST", ordersPath) }

func (e *env) checkouts() int { return e.dev.Count("POST", checkoutPath) }

// rewrite passes the answers of path through change.
func (e *env) rewrite(path string, change func(string) string) {
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != path {
			return false
		}
		rec := httptest.NewRecorder()
		e.dev.ServeHTTP(rec, r)
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(change(rec.Body.String())))
		return true
	})
}

func (e *env) attempts() []accounts.Attempt {
	e.t.Helper()
	r, err := e.store.Get(person)
	must(e.t, err)
	return r.Attempts
}

func (e *env) only() accounts.Attempt {
	e.t.Helper()
	all := e.attempts()
	if len(all) != 1 {
		e.t.Fatalf("attempts: %+v", all)
	}
	return all[0]
}

// put puts an attempt on the record as it stands.
func (e *env) put(a accounts.Attempt) {
	e.t.Helper()
	must(e.t, e.store.Update(person, func(r *accounts.Record) error {
		a.Login = r.LoginKey
		r.Attempts = append(r.Attempts, a)
		return nil
	}))
}

// refused checks that err is a refusal saying each of the words.
func refused(t *testing.T, err error, words ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("not refused")
	}
	if _, ok := IsRefusal(err); !ok && !errors.Is(err, ErrChanged) {
		t.Fatalf("not a refusal: %v", err)
	}
	for _, w := range words {
		if !strings.Contains(err.Error(), w) {
			t.Fatalf("%q does not say %q", err, w)
		}
	}
}

func (e *env) emptyBasket(slug string) error {
	_, err := shop.Empty(ctx, e.sessions, person, at, []string{slug}, false)
	return err
}

// edit changes the one attempt on the record.
func (e *env) edit(change func(*accounts.Attempt)) {
	e.t.Helper()
	must(e.t, e.store.Update(person, func(r *accounts.Record) error { change(&r.Attempts[0]); return nil }))
}

// line is the id of the basket's line of an item.
func (e *env) line(slug, item string) (id string, err error) {
	err = e.sessions.WithSession(ctx, person, func(ctx context.Context, token string) error {
		cart, err := e.sessions.Client().Cart(ctx, token, at, slug)
		for _, l := range cart.Lines {
			if l.ItemID == item {
				id = l.ID
			}
		}
		return err
	})
	return id, err
}
