package shop

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const (
	noodles = "paper_lantern_north"
	grocer  = "green_crate"
	tea     = "1001"
	bowl    = "1003"
	milk    = "00000000-0000-4000-8000-000000005001"
	eggs    = "00000000-0000-4000-8000-000000005005"
)

var (
	at    = yandex.Point{Lat: 51.1283, Lon: 71.4305}
	soy   = yandex.Pick{GroupID: "1031", OptionID: "1311", Count: 1}
	penut = yandex.Pick{GroupID: "1031", OptionID: "1312", Count: 1}
	nori  = yandex.Pick{GroupID: "1032", OptionID: "1322", Count: 1}
)

type env struct {
	dev *devyandex.Server
	s   *accounts.Sessions

	mu sync.Mutex
	// intercept answers a request itself, or lets it through by returning false.
	intercept func(w http.ResponseWriter, r *http.Request) bool
}

const person, other = "aa11bb22cc33dd44", "ee55ff66aa77bb88"

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{dev: devyandex.New()}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		f := e.intercept
		e.mu.Unlock()
		if f == nil || !f(w, r) {
			e.dev.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	v, err := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	store := accounts.New(v, t.TempDir(), 5)
	client := yandex.New("eda.yandex.kz", yandex.WithBaseURL(ts.URL), yandex.WithPace(1000, 1000))
	e.s = accounts.NewSessions(store, client, accounts.Config{})
	for id, session := range map[string]string{person: devyandex.SessionA, other: devyandex.SessionB} {
		if err := store.Create(id, time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		if err := e.s.LinkWithCookie(context.Background(), id, session, session, nil); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *env) on(f func(w http.ResponseWriter, r *http.Request) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.intercept = f
}

// once answers the first request of this method under prefix with status, after letting Yandex act on
// it when applied is set.
func (e *env) once(method, prefix string, status int, applied bool) {
	done := false
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if done || r.Method != method || !strings.HasPrefix(r.URL.Path, prefix) {
			return false
		}
		done = true
		if applied {
			e.dev.ServeHTTP(httptest.NewRecorder(), r)
		}
		w.WriteHeader(status)
		return true
	})
}

func (e *env) update(t *testing.T, slug string, req ...Line) Updated {
	t.Helper()
	out, err := Update(context.Background(), e.s, person, slug, at, req)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// writes lists the basket changes that reached the server since the first skip ones.
func (e *env) writes(skip int) []string {
	var out []string
	for _, c := range e.dev.Calls() {
		p := c.Path
		if p == "/api/v1/cart" && c.Method == "POST" || strings.HasPrefix(p, "/api/v1/cart/") || p == "/api/v2/cart" {
			out = append(out, c.Method+" "+p)
		}
	}
	return out[min(skip, len(out)):]
}

func (e *env) lines(t *testing.T, account, slug string) []yandex.CartLine {
	t.Helper()
	bills, _, err := View(context.Background(), e.s, account, at, slug)
	if err != nil {
		t.Fatal(err)
	}
	if len(bills) == 0 {
		return nil
	}
	return bills[0].Lines
}

func n(v int) *int { return &v }

func quantities(lines []yandex.CartLine) []int {
	var out []int
	for _, l := range lines {
		out = append(out, l.Quantity)
	}
	return out
}

func TestOnlyNamedLinesChange(t *testing.T) {
	e := newEnv(t)
	first := e.update(t, grocer, Line{ItemID: milk, Quantity: n(2)}, Line{ItemID: eggs})
	if got := []Result{first.Outcomes[0].Result, first.Outcomes[1].Result}; !slices.Equal(got, []Result{Added, Added}) {
		t.Fatal(got)
	}
	before := len(e.writes(0))
	out := e.update(t, grocer, Line{Line: first.Outcomes[0].Line, Quantity: n(5)}, Line{ItemID: eggs, Quantity: n(1)})
	if out.Outcomes[0].Result != Changed || out.Outcomes[1].Result != Unchanged || len(e.writes(before)) != 1 {
		t.Fatal(out.Outcomes, e.writes(before))
	}
	if got := quantities(out.Bill.Lines); !slices.Equal(got, []int{5, 1}) || *out.Outcomes[0].Quantity != 5 {
		t.Fatal(got)
	}
	out = e.update(t, grocer, Line{ItemID: milk, Quantity: n(0)})
	if out.Outcomes[0].Result != Removed || !slices.Equal(quantities(out.Bill.Lines), []int{1}) {
		t.Fatal(out.Outcomes, out.Bill.Lines)
	}
}

func TestAWriteIsNeverAppliedTwice(t *testing.T) {
	for name, c := range map[string]struct {
		status  int
		applied bool
		want    Result
		held    []int
		posts   int
		failed  bool
	}{
		"the answer is lost after the add":      {500, true, Added, []int{2}, 1, false},
		"the answer is lost and nothing added":  {500, false, Unclear, nil, 0, false},
		"the cookie is refused after the add":   {401, true, Added, []int{2}, 1, true},
		"the cookie is refused before the add":  {401, false, Unclear, nil, 0, true},
		"a definite refusal is passed on as is": {400, false, Refused, nil, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.once("POST", "/api/v1/cart", c.status, c.applied)
			out, err := Update(context.Background(), e.s, person, noodles, at, []Line{{ItemID: tea, Quantity: n(2)}})
			if (err != nil) != c.failed {
				t.Fatal(err)
			}
			if got := out.Outcomes[0].Result; got != c.want {
				t.Errorf("result %s, want %s", got, c.want)
			}
			// Only the requests the server itself got: an unapplied one is answered in front of it.
			if got := len(e.writes(0)); got != c.posts {
				t.Errorf("%d adds reached Yandex, want %d", got, c.posts)
			}
			if got := quantities(e.lines(t, person, noodles)); !slices.Equal(got, c.held) {
				t.Errorf("basket %v, want %v", got, c.held)
			}
		})
	}
}

func TestAnotherPersonsLineIsNotTouched(t *testing.T) {
	e := newEnv(t)
	theirs, err := Update(context.Background(), e.s, other, noodles, at, []Line{{ItemID: tea}})
	if err != nil {
		t.Fatal(err)
	}
	before := len(e.writes(0))
	out := e.update(t, noodles, Line{Line: theirs.Outcomes[0].Line, Quantity: n(0)})
	if out.Outcomes[0].Result != Refused || len(e.writes(before)) != 0 {
		t.Fatal(out.Outcomes, e.writes(before))
	}
	if got := quantities(e.lines(t, other, noodles)); !slices.Equal(got, []int{1}) {
		t.Fatal(got)
	}
}

func TestChoicesOutsideTheMenuAreNeverSent(t *testing.T) {
	egg := yandex.Pick{GroupID: "1032", OptionID: "1321", Count: 3}
	for name, picks := range map[string]yandex.Picks{
		"no options given":       nil,
		"required group missing": {},
		"two where one is taken": {soy, penut},
		"unknown group":          {soy, {GroupID: "9", OptionID: "1311", Count: 1}},
		"unknown option":         {soy, {GroupID: "1032", OptionID: "9", Count: 1}},
		"over its own maximum":   {soy, egg},
		"sold-out option":        {soy, {GroupID: "1032", OptionID: "1323", Count: 1}},
		"a count of nothing":     {soy, {GroupID: "1032", OptionID: "1322"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.dev.SellOutOption(noodles, bowl, 1323)
			out := e.update(t, noodles, Line{ItemID: bowl, Options: picks}, Line{ItemID: tea})
			if got := out.Outcomes[0]; got.Result != Refused || got.Reason == "" {
				t.Fatal(got)
			}
			if picks == nil && len(out.Outcomes[0].Groups) != 3 {
				t.Error("the groups are not given")
			}
			// The other line still goes in, and nothing else does.
			if out.Outcomes[1].Result != Added || len(e.writes(0)) != 1 {
				t.Fatal(out.Outcomes[1], e.writes(0))
			}
		})
	}
}

func TestAnEmptyListOfOptionsIsNotAMissingOne(t *testing.T) {
	var given, absent Line
	if err := errors.Join(json.Unmarshal([]byte(`{"options":[]}`), &given), json.Unmarshal([]byte(`{}`), &absent)); err != nil {
		t.Fatal(err)
	}
	item := yandex.Item{ID: "7", Name: "Toast", Groups: []yandex.OptionGroup{{ID: "1", Name: "Extras",
		Options: []yandex.Option{{ID: "2", MaxEach: 1}}}}}
	u := &update{menu: &menu{kind: yandex.KindRestaurant, items: map[string]yandex.Item{"7": item}}}
	for _, c := range []struct {
		options yandex.Picks
		sent    bool
	}{{given.Options, true}, {absent.Options, false}} {
		u.req, u.lines = []Line{{ItemID: "7", Options: c.options}}, make([]lineState, 1)
		u.plan(yandex.Cart{})
		if l := u.lines[0]; (l.open() != nil) != c.sent {
			t.Errorf("options %#v: outcome %v", c.options, l.out)
		}
	}
}

func TestZeroOfAnItemOnSeveralLinesNamesThem(t *testing.T) {
	e := newEnv(t)
	first := e.update(t, noodles, Line{ItemID: bowl, Options: yandex.Picks{soy}}, Line{ItemID: bowl, Options: yandex.Picks{soy, nori}})
	before := len(e.writes(0))
	got := e.update(t, noodles, Line{ItemID: bowl, Quantity: n(0)}).Outcomes[0]
	if got.Result != Refused || len(e.writes(before)) != 0 {
		t.Fatal(got, e.writes(before))
	}
	for _, o := range first.Outcomes {
		if !strings.Contains(got.Reason, o.Line) {
			t.Errorf("line %s is not named in %q", o.Line, got.Reason)
		}
	}
}

func TestTheBillSaysWhatTheMenuNoLongerAgreesWith(t *testing.T) {
	e := newEnv(t)
	e.update(t, noodles, Line{ItemID: tea}, Line{ItemID: bowl, Options: yandex.Picks{soy, nori}}, Line{ItemID: "1005",
		Options: yandex.Picks{{GroupID: "1051", OptionID: "1511", Count: 1}}})
	bill := func() Bill {
		t.Helper()
		bills, _, err := View(context.Background(), e.s, person, at, "")
		if err != nil || len(bills) != 1 {
			t.Fatal(bills, err)
		}
		return bills[0]
	}
	for _, c := range bill().Checks {
		if c.Unavailable || len(c.Warnings) > 0 {
			t.Fatal("warned of a line as the menu has it:", c)
		}
	}
	e.dev.SellOutOption(noodles, bowl, 1322)
	e.dev.SellOut(noodles, "1005")
	got := bill().Checks
	if !got[1].Unavailable || !got[2].Unavailable {
		t.Error("sold out:", got[1], got[2])
	}
}

func TestAShopsBillSaysWhatWouldMakeDeliveryCheaper(t *testing.T) {
	e := newEnv(t)
	out := e.update(t, grocer, Line{ItemID: milk})
	// A product no search has shown is not known to be gone.
	if c := out.Bill.Checks[0]; c.Unavailable || len(c.Warnings) > 0 {
		t.Error(c)
	}
	got := out.Bill.CheaperWith
	if got == nil || got.DeliveryCost.Amount != 0 || got.Spend.Amount != 800000-out.Bill.Subtotal.Amount {
		t.Fatal(got, out.Bill.Subtotal)
	}
	if out.Bill.ServiceFeeNote == "" {
		t.Error("the shop's words on its service fee are missing")
	}
}

func TestEmptyingSaysWhichBasketsWent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.update(t, noodles, Line{ItemID: tea})
	e.update(t, grocer, Line{ItemID: milk})
	got, err := Empty(ctx, e.s, person, at, []string{grocer, "blue_door"}, false)
	if err != nil || len(got) != 2 || !got[0].Emptied || got[1].Emptied || got[1].Reason != noBasket {
		t.Fatal(got, err)
	}
	if e.lines(t, person, noodles) == nil {
		t.Fatal("a basket not named was emptied")
	}
	// The removal is made and its answer lost: it is seen to be gone, and not sent again.
	before := len(e.writes(0))
	e.once("DELETE", "/api/v2/cart", 500, true)
	got, err = Empty(ctx, e.s, person, at, nil, true)
	if err != nil || len(got) != 1 || !got[0].Emptied || len(e.writes(before)) != 1 {
		t.Fatal(got, err, e.writes(before))
	}
}

func TestAnAgedCookieIsNotBelievedToHaveNoBaskets(t *testing.T) {
	ctx := context.Background()
	for name, call := range map[string]func(*env) error{
		"view": func(e *env) error {
			_, _, err := View(ctx, e.s, person, at, "")
			return err
		},
		"empty": func(e *env) error {
			_, err := Empty(ctx, e.s, person, at, nil, true)
			return err
		},
		"cards": func(e *env) error {
			token := "Session_id=" + devyandex.SessionA
			_, err := Cards(e.s, person)(ctx, token)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.choose(t)
			e.update(t, noodles, Line{ItemID: tea})
			// Only the launch knows the cookie aged: the baskets answer as an anonymous visitor's.
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				if strings.Contains(r.URL.Path, "launch") {
					e.dev.AgeOut(devyandex.SessionA)
				}
				if strings.HasSuffix(r.URL.Path, "multi-carts") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"carts":[]}`))
					return true
				}
				return false
			})
			if err := call(e); err == nil || errors.Is(err, accounts.ErrNeedBasket) {
				t.Fatal(err)
			}
		})
	}
}

func TestCardsComeFromTheFirstBasketYandexPrices(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.choose(t)
	cards := func() (accounts.CardChoices, error) { return e.s.Cards(ctx, person, Cards(e.s, person)) }
	if got, err := cards(); err != nil || !got.NeedsBasket {
		t.Fatal(got, err)
	}
	e.update(t, grocer, Line{ItemID: milk})
	e.update(t, noodles, Line{ItemID: tea})
	e.once("POST", "/api/v2/cart/go-checkout", 400, false)
	got, err := cards()
	if err != nil || len(got.Cards) != 1 || got.Cards[0].ID == "" {
		t.Fatal(got, err)
	}
	if c := e.dev.Count("POST", "/api/v2/cart/go-checkout"); c != 1 {
		t.Fatal("the second basket was not the one that gave the cards:", c)
	}
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "go-checkout") {
			return false
		}
		w.WriteHeader(http.StatusBadRequest)
		return true
	})
	var refusal *yandex.StatusError
	if _, err := cards(); !errors.As(err, &refusal) {
		t.Fatal(err)
	}
}

// Opening a checkout could cancel an order that waits for its payment.
func TestCardsAreNotReadWhileAnOrderAwaitsPayment(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.choose(t)
	e.update(t, noodles, Line{ItemID: tea})
	status, body := http.StatusOK, `{"order_nr":"1-1","cart":{"id":"c"}}`
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/orders/awaiting-payment" {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return true
	})
	_, err := e.s.Cards(ctx, person, Cards(e.s, person))
	if !errors.Is(err, ErrOrderAwaits) || !strings.Contains(err.Error(), "1-1") {
		t.Fatal(err)
	}
	status, body = http.StatusInternalServerError, ""
	if _, err := e.s.Cards(ctx, person, Cards(e.s, person)); err == nil {
		t.Fatal("cards read without knowing of a waiting order")
	}
	if c := e.dev.Count("POST", "/api/v2/cart/go-checkout"); c != 0 {
		t.Fatal("a checkout was opened:", c)
	}
}

// Yandex reprices a basket by itself, so a line at another price than the menu is made up here.
func TestAPriceUnlikeTheMenusIsSaid(t *testing.T) {
	kzt := func(v int64) yandex.Money { return yandex.Money{Amount: v, Currency: "KZT"} }
	m := menu{kind: yandex.KindRestaurant, items: map[string]yandex.Item{"7": {ID: "7", Price: kzt(60000),
		Groups: []yandex.OptionGroup{{ID: "1", Options: []yandex.Option{{ID: "2", Price: kzt(10000), MaxEach: 2}}}}},
		"8": {ID: "8", Price: kzt(45000), Weight: &yandex.Weight{StepGrams: 500, PerKg: kzt(90000)}}}}
	twoExtras := yandex.Picks{{GroupID: "1", OptionID: "2", Count: 2}}
	for name, c := range map[string]struct {
		line yandex.CartLine
		said bool
	}{
		"extras counted in":    {yandex.CartLine{ItemID: "7", Picks: twoExtras, UnitPrice: kzt(80000)}, false},
		"the dish cost less":   {yandex.CartLine{ItemID: "7", Picks: twoExtras, UnitPrice: kzt(75000)}, true},
		"weighed, by the kilo": {yandex.CartLine{ItemID: "8", UnitPrice: kzt(1), Weight: &yandex.Weight{PerKg: kzt(90000)}}, false},
		"weighed, dearer":      {yandex.CartLine{ItemID: "8", UnitPrice: kzt(1), Weight: &yandex.Weight{PerKg: kzt(80000)}}, true},
	} {
		c.line.Available = true
		if got := m.check(c.line, linePrice(c.line)); (len(got.Warnings) == 1) != c.said || got.Unavailable {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestAQuoteDoesNotGoOnToTheShopPageWhenHeldBack(t *testing.T) {
	const search, shopPage = "/api/v1/menu/search", "/eats/v1/retail-catalog/v1/shop"
	e := newEnv(t)
	cart := yandex.Cart{Slug: grocer, Kind: yandex.KindShop, Lines: []yandex.CartLine{{ID: "1", ItemID: milk}}}
	// No time to wait is named, so only the quote itself can hold the next call back.
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != search {
			return false
		}
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	})
	err := e.s.WithSession(context.Background(), person, func(ctx context.Context, token string) error {
		bill, err := Quote(ctx, e.s.Client(), token, at, cart)
		if bill.Unchecked == "" {
			t.Error("the lines pass for checked")
		}
		return err
	})
	if err != nil || e.dev.Count("POST", shopPage) != 0 {
		t.Errorf("err = %v, shop page read %d times", err, e.dev.Count("POST", shopPage))
	}
}

// editCart rewrites the baskets Yandex answers with, until one is emptied where keep is not set.
func (e *env) editCart(keep bool, edit func(cart map[string]any)) {
	emptied := false
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		emptied = emptied || r.Method == "DELETE"
		if r.URL.Path != "/eats/v1/cart/v2/full-carts" || emptied && !keep {
			return false
		}
		rec := httptest.NewRecorder()
		e.dev.ServeHTTP(rec, r)
		var out map[string]map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			panic(err)
		}
		edit(out["cart"])
		_ = json.NewEncoder(w).Encode(out)
		return true
	})
}

func onlyCombos(cart map[string]any) {
	cart["items"], cart["combos"] = []any{}, []any{map[string]any{}}
}

func TestABasketOfCombosAloneIsShownAndEmptied(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.update(t, noodles, Line{ItemID: tea})
	e.editCart(false, onlyCombos)
	if b := e.bill(t, noodles); !b.Combos || b.BelowMinimum() != "" {
		t.Errorf("%+v %q", b, b.BelowMinimum())
	}
	got, err := Empty(context.Background(), e.s, person, at, []string{noodles}, false)
	if err != nil || len(got) != 1 || !got[0].Emptied {
		t.Error(got, err)
	}
}

func TestCombosLeftBehindAreNotAnEmptiedBasket(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.update(t, noodles, Line{ItemID: tea})
	e.editCart(true, onlyCombos)
	combos := e.intercept
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "DELETE" {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		return combos(w, r)
	})
	got, err := Empty(context.Background(), e.s, person, at, []string{noodles}, false)
	if err != nil || len(got) != 1 || got[0].Emptied {
		t.Error(got, err)
	}
}

func TestMoreIsSurelyNeededOnlyWhereYandexCountsTheBasketShort(t *testing.T) {
	t.Parallel()
	kzt := func(n int64) yandex.Money { return yandex.Money{Amount: n, Currency: "KZT"} }
	b := Bill{Cart: yandex.Cart{MinOrder: kzt(200000), Lines: []yandex.CartLine{{Total: kzt(60000)}}}}
	if said := b.BelowMinimum(); !strings.Contains(said, "1400.00 more may be needed") {
		t.Error(said)
	}
	b.UnderMinimum = true
	if said := b.BelowMinimum(); !strings.Contains(said, "1400.00 more is needed") {
		t.Error(said)
	}
}
