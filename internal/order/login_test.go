//go:build unported

package order

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const secondUser = "5d2f6b7c8091a2b3c4d5e6f7"

// twoLogins is a world whose person has two Yandex logins, each with baskets and orders of its own. The
// first is linked.
type twoLogins struct {
	*world
	other      *devwolt.Server // the second login's Yandex Eats
	one, two   string          // an access token of each
	anotherOne string          // another access token of the first login, as linking it again gives
}

func newTwoLogins(t *testing.T) *twoLogins {
	t.Helper()
	l := &twoLogins{other: devwolt.New(devwolt.Options{UserID: secondUser})}
	signIn := false // the second login is signing in
	l.world = newWorldVia(t, func(first http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if signIn || (l.two != "" && r.Header.Get("Authorization") == "Bearer "+l.two) {
				l.other.ServeHTTP(w, r)
				return
			}
			first.ServeHTTP(w, r)
		})
	})
	refresh := func() string {
		tk, err := l.c.Refresh(context.Background(), devwolt.DevRefreshToken)
		if err != nil {
			t.Fatal(err)
		}
		return tk.Access
	}
	l.one, l.anotherOne = l.acc.tok, refresh()
	signIn = true
	// The stand-ins count their tokens, baskets and orders alike, and Yandex Eats never gives one id twice.
	for range 5 {
		l.two = refresh()
		l.fake.AddOrder(cornerID, map[string]int{beer: 1}, devwolt.StatusDelivered, noon.Add(-30*24*time.Hour))
	}
	signIn = false
	for range 5 {
		l.fill(t, cornerID, shop.Line{ItemID: beer, Quantity: 6})
		l.clear(t, cornerID)
	}
	return l
}

func (l *twoLogins) link(tok string) { l.acc.tok = tok }

func (l *twoLogins) prepareErr() error {
	_, err := l.p.Prepare(context.Background(), "acct", shop.Venue{ID: northside})
	return err
}

// leaveBasket places an order with the first login whose basket cannot be removed.
func (l *twoLogins) leaveBasket(t *testing.T) Quote {
	t.Helper()
	q := l.milkOrder(t)
	l.deleteFails = true
	if res, err := l.place(q); err != nil || res.Status != StatusPlaced || !res.BasketLeft {
		t.Fatalf("result = %+v, %v", res, err)
	}
	l.deleteFails = false
	return q
}

// loseAnswer sends an order with the first login that goes through or not, and whose answer is unclear.
func (l *twoLogins) loseAnswer(t *testing.T, named bool) string {
	t.Helper()
	q := l.milkOrder(t)
	if named {
		return l.unclearOrder(t, q)
	}
	l.fake.SetPurchaseMode(devwolt.PurchaseCut)
	if res, err := l.place(q); err != nil || res.Status != StatusUnknown {
		t.Fatalf("result = %+v, %v", res, err)
	}
	l.fake.SetPurchaseMode(devwolt.PurchaseOK)
	return ""
}

// forgetLogin makes the record one from before attempts kept their login.
func (l *twoLogins) forgetLogin() {
	for i := range l.acc.rec.Attempts {
		l.acc.rec.Attempts[i].Login = ""
	}
}

// nameless is a Yandex Eats whose addresses do not say whose they are, or that does not give them.
type nameless struct {
	Wolt
	err error
}

func (n nameless) DeliveryInfo(ctx context.Context, tok string) ([]wolt.Address, error) {
	if n.err != nil {
		return nil, n.err
	}
	addrs, err := n.Wolt.DeliveryInfo(ctx, tok)
	for i := range addrs {
		addrs[i].UserID = ""
	}
	return addrs, err
}

func TestAPendingBasketOutlivesAnotherLoginAndDoesNotStopItsOrders(t *testing.T) {
	t.Parallel()
	l := newTwoLogins(t)
	l.leaveBasket(t)
	a := l.acc.attempts()[0]
	if a.Login == "" || a.Login == secondUser || a.Login != accounts.LoginKey(l.userID(t)) {
		t.Fatalf("login = %q", a.Login)
	}

	l.link(l.two)
	q := l.milkOrder(t)
	if a := l.acc.attempts()[0]; !a.BasketPending {
		t.Fatal("the other login's baskets cleared the guard on the first one's")
	}
	if res, err := l.place(q); err != nil || res.Status != StatusPlaced || res.BasketLeft {
		t.Fatalf("the second login's own order: %+v, %v", res, err)
	}
	as := l.acc.attempts()
	if len(as) != 2 || !as[0].BasketPending || as[1].BasketPending || as[1].Login != accounts.LoginKey(secondUser) {
		t.Fatalf("attempts = %+v", as)
	}

	l.link(l.anotherOne)
	l.deleteFails = true
	refusedAs(t, l.prepareErr(), VerbPrepare, "its basket at this store is still there")
	l.deleteFails = false
	refusedAs(t, l.prepareErr(), VerbPrepare, noBasket)
	if as := l.acc.attempts(); as[0].BasketPending || l.basketLeft(t, northside) {
		t.Fatalf("the login that made the order, linked again, did not settle its basket: %+v", as)
	}
	if one, two := len(l.fake.Purchases()), len(l.other.Purchases()); one != 1 || two != 1 {
		t.Fatalf("%d and %d purchases", one, two)
	}
}

func (l *twoLogins) userID(t *testing.T) string {
	t.Helper()
	addrs, err := l.c.DeliveryInfo(context.Background(), l.acc.tok)
	if err != nil {
		t.Fatal(err)
	}
	return addrs[0].UserID
}

func TestTheSameBasketIsRefusedWhicheverLoginListsIt(t *testing.T) {
	t.Parallel()
	l := newTwoLogins(t)
	l.link(l.two)
	l.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
	bs, err := l.c.Baskets(context.Background(), l.two)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := shop.FindBasket(bs, northside)
	l.acc.rec.Attempts = []accounts.Attempt{{Key: "k", Store: northside, BasketID: b.ID, BasketPending: true, Login: "another",
		State: accounts.AttemptPlaced, StartedAt: noon, FinishedAt: noon}}
	refusedAs(t, l.prepareErr(), VerbPrepare, "already placed from this basket")
}

func TestAnUnclearOrderIsSettledOnlyUnderTheLoginThatMadeIt(t *testing.T) {
	t.Parallel()
	for name, named := range map[string]bool{"named by Yandex Eats": true, "not named": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newTwoLogins(t)
			l.loseAnswer(t, named)
			l.now = noon.Add(time.Hour)

			l.link(l.two)
			l.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
			refusedAs(t, l.prepareErr(), VerbPrepare, "may have gone through", "another Yandex login", "link the Yandex login that made")
			_, err := l.resolve(false)
			refusedAs(t, err, VerbResolve, "another Yandex login", "link the Yandex login that made")
			if a := l.acc.attempts(); len(a) != 1 || a[0].State != accounts.AttemptUnknown {
				t.Fatalf("attempts = %+v", a)
			}

			l.link(l.anotherOne)
			if named {
				refusedAs(t, l.prepareErr(), VerbPrepare, noBasket)
				if a := l.acc.attempts(); a[0].State != accounts.AttemptPlaced || a[0].BasketPending {
					t.Fatalf("attempts = %+v", a)
				}
				return
			}
			if _, err := l.resolve(false); err != nil {
				t.Fatalf("under the login that made it: %v", err)
			}
		})
	}
}

func TestRecordingAnOrderUnderAnotherLoginLeavesItsBasketPending(t *testing.T) {
	t.Parallel()
	l := newTwoLogins(t)
	l.loseAnswer(t, false)
	l.link(l.two)
	l.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
	res, err := l.resolve(true)
	if err != nil || res.Status != StatusPlaced || !res.BasketLeft || !strings.Contains(strings.Join(res.Notes, " "), "another Yandex login") {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if a := l.acc.attempts()[0]; a.State != accounts.AttemptPlaced || !a.BasketPending || !l.basketLeft(t, northside) {
		t.Fatalf("attempt = %+v", a)
	}
	l.link(l.one)
	refusedAs(t, l.prepareErr(), VerbPrepare, noBasket)
	if l.acc.attempts()[0].BasketPending || l.basketLeft(t, northside) {
		t.Fatal("the basket was not settled under its own login")
	}
}

func TestALoginThatCannotBeToldSettlesNothing(t *testing.T) {
	t.Parallel()
	for name, fails := range map[string]error{"Yandex Eats does not say whose": nil, "Yandex Eats does not answer": &wolt.TransientError{Reason: "status 503"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			forget := func(l *twoLogins) {
				l.now = noon.Add(time.Hour)
				l.restart()
				l.p.Preparer.Wolt = nameless{l.c, fails}
			}
			l := newTwoLogins(t)
			l.leaveBasket(t)
			l.clear(t, northside)
			forget(l)
			refusedAs(t, l.prepareErr(), VerbPrepare, "is placed")
			if !l.acc.attempts()[0].BasketPending {
				t.Error("the basket was taken as gone")
			}

			l = newTwoLogins(t)
			l.loseAnswer(t, true)
			forget(l)
			refusedAs(t, l.prepareErr(), VerbPrepare, "may have gone through")
			_, err := l.resolve(false)
			refusedAs(t, err, VerbResolve)
			if a := l.acc.attempts()[0]; a.State != accounts.AttemptUnknown {
				t.Errorf("attempt = %+v", a)
			}
			if res, err := l.resolve(true); err != nil || !res.BasketLeft || !l.acc.attempts()[0].BasketPending {
				t.Errorf("recorded as ordered: %+v, %v", res, err)
			}
		})
	}
}

func TestAnAttemptWithoutALoginIsSettledByWhicheverIsLinked(t *testing.T) {
	t.Parallel()
	l := newTwoLogins(t)
	l.leaveBasket(t)
	l.forgetLogin()
	l.link(l.two)
	refusedAs(t, l.prepareErr(), VerbPrepare, noBasket)
	if l.acc.attempts()[0].BasketPending {
		t.Fatal("the basket is still pending")
	}

	l = newTwoLogins(t)
	l.loseAnswer(t, false)
	l.forgetLogin()
	l.link(l.two)
	l.now = noon.Add(time.Hour)
	if _, err := l.resolve(false); err != nil {
		t.Fatal(err)
	}
}

func TestACodeIsNotSentUnderAnotherLogin(t *testing.T) {
	t.Parallel()
	l := newTwoLogins(t)
	l.link(l.two)
	l.fill(t, northside, shop.Line{ItemID: milk, Quantity: 8})
	l.link(l.one)
	q := l.milkOrder(t)
	l.link(l.two)
	if _, err := l.place(q); !errors.Is(err, ErrChanged) {
		t.Fatalf("err = %v", err)
	}
	if n := len(l.fake.Purchases()) + len(l.other.Purchases()); n != 0 {
		t.Fatalf("%d purchases", n)
	}
}

func TestLinkingAnotherLoginDuringAPlaceDoesNotMixTheTwo(t *testing.T) {
	t.Parallel()
	t.Run("before the order is sent", func(t *testing.T) {
		t.Parallel()
		l := newTwoLogins(t)
		q := l.milkOrder(t)
		l.p.Attempts = &aroundSend{AttemptStore: l.acc, onUpdate: func() { l.link(l.two) }}
		res, err := l.place(q)
		if err != nil || res.Status != StatusNeedsApp || !strings.Contains(res.Reason, "another Yandex login") {
			t.Fatalf("result = %+v, %v", res, err)
		}
		if n := len(l.fake.Purchases()) + len(l.other.Purchases()); n != 0 {
			t.Fatalf("%d purchases", n)
		}
		if a := l.acc.attempts(); a[0].State != accounts.AttemptFailed {
			t.Fatalf("attempts = %+v", a)
		}
	})
	t.Run("the same one, before the order is sent", func(t *testing.T) {
		t.Parallel()
		l := newTwoLogins(t)
		q := l.milkOrder(t)
		l.p.Attempts = &aroundSend{AttemptStore: l.acc, onUpdate: func() { l.link(l.anotherOne) }}
		if res, err := l.place(q); err != nil || res.Status != StatusPlaced || res.BasketLeft {
			t.Fatalf("result = %+v, %v", res, err)
		}
	})
	t.Run("while the order is sent", func(t *testing.T) {
		t.Parallel()
		l := newTwoLogins(t)
		q := l.milkOrder(t)
		l.beforeSend = func() { l.link(l.two) }
		if res, err := l.place(q); err != nil || res.Status != StatusPlaced || !res.BasketLeft {
			t.Fatalf("result = %+v, %v", res, err)
		}
		if a := l.acc.attempts()[0]; !a.BasketPending {
			t.Fatal("the other login's baskets cleared the guard")
		}
	})
}

func TestOnlyABasketKnownToBeAnotherLoginsIsPassedOverWhenAnOrderIsSent(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		made, now string
		over      bool
	}{
		"another login's":       {"one", "two", true},
		"this login's":          {"one", "one", false},
		"the record says none":  {"", "two", false},
		"the login is not told": {"one", "", false},
	} {
		r := &accounts.Record{Attempts: []accounts.Attempt{{Key: "k", Store: northside, State: accounts.AttemptPlaced, BasketPending: true, Login: tc.made}}}
		if got := overWhenSeen(r, r, northside, tc.now); got != tc.over {
			t.Errorf("%s: over = %v", name, got)
		}
	}
}

func TestTheWarningOnAnUnclearOrderSaysWhoseHistoryToRead(t *testing.T) {
	t.Parallel()
	for _, off := range []bool{false, true} {
		p := &Placer{OrderingOff: off, Attempts: &memAccounts{rec: accounts.Record{Attempts: []accounts.Attempt{
			{Store: "known", State: accounts.AttemptUnknown, StartedAt: noon, Login: "somebody"},
			{Store: "not known", State: accounts.AttemptUnknown, StartedAt: noon},
		}}}}
		got, err := p.Unclear(context.Background(), "acct", "known", "not known")
		if err != nil || !strings.Contains(got["known"], "the Yandex login linked now") || strings.Contains(got["not known"], "login") ||
			strings.Contains(got["known"], "somebody") {
			t.Errorf("ordering off %v: %q, %v", off, got, err)
		}
	}
}
