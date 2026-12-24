package order

import (
	"context"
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
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

func TestPlaceSavesTheAttemptThenSendsOneOrder(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	var atSend accounts.Attempt
	e.before(ordersPath, func(*http.Request) { atSend = e.only() })
	res := e.placed(q)
	if atSend.State != accounts.AttemptSending {
		t.Fatalf("when the order left: %+v", atSend)
	}
	a := e.only()
	if res.Status != StatusWaiting || res.OrderNr == "" || res.Total != q.Total || res.StoreName != q.StoreName {
		t.Fatalf("result: %+v", res)
	}
	if a.State != accounts.AttemptWaiting || a.OrderNr != res.OrderNr || !a.Deadline.Equal(noon.Add(15*time.Minute)) ||
		a.Lines == "" || a.BasketID == "" || a.Login == "" || a.CardLabel == "" || a.CardLabel != q.Offer.CardLabel || e.posts() != 1 {
		t.Fatalf("attempt: %+v", a)
	}
	if len(e.followed) != 1 || e.followed[0] != a.Key {
		t.Fatalf("followed: %v", e.followed)
	}
}

func TestPlaceWaitsOnTheRecordAndHoldsNoLockMeanwhile(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.p.PlaceWait = 10 * time.Second
	done := make(chan error, 1)
	e.p.follow = func(account, key string) {
		// The store's lock is still held here, so the settling has to wait for it to be let go.
		go func() {
			done <- e.p.EmptyOrdered(ctx, account, key) // takes the lock
			a, err := e.p.attempt(account, key)
			if err == nil {
				_, _, err = e.p.Settle(account, a, accounts.AttemptPlaced, "", "")
			}
			done <- err
		}()
	}
	res := e.placed(q)
	must(t, <-done)
	must(t, <-done)
	if res.Status != StatusPlaced || !res.BasketLeft {
		t.Fatalf("result: %+v", res)
	}
}

func TestAWaitingAnswerCarriesTheBankLink(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.p.follow = func(account, key string) { e.p.SetVerifyURL(account, key, "https://trust-rs.yandex.kz/x") }
	res := e.placed(q)
	if res.VerifyURL != "https://trust-rs.yandex.kz/x" {
		t.Fatalf("result: %+v", res)
	}
	if res, err := e.p.CheckPayment(ctx, person); err != nil || res.VerifyURL == "" || res.Status != StatusWaiting {
		t.Fatalf("check: %+v %v", res, err)
	}
}

func TestOneCodeSendsOneOrder(t *testing.T) {
	t.Run("one after the other", func(t *testing.T) {
		e := newEnv(t)
		q := e.quoted()
		first := e.placed(q)
		again := e.placed(q)
		if e.posts() != 1 || !again.Reused || again.Status != first.Status || again.OrderNr != first.OrderNr {
			t.Fatalf("posts %d, again %+v", e.posts(), again)
		}
		_, err := e.p.Place(ctx, person, q.Code, grocer, q.Total)
		if !errors.Is(err, ErrMismatch) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("at once", func(t *testing.T) {
		e := newEnv(t)
		q := e.quoted()
		var wg sync.WaitGroup
		results := make([]Result, 4)
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := e.place(q)
				if err != nil {
					t.Error(err)
				}
				results[i] = res
			}()
		}
		wg.Wait()
		for _, r := range results {
			if r.OrderNr == "" || r.OrderNr != results[0].OrderNr {
				t.Errorf("result: %+v", r)
			}
		}
		if e.posts() != 1 {
			t.Fatalf("%d orders sent", e.posts())
		}
	})
}

func TestARefusedCodeAnswersTheSameAgain(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.add(noodles, tea, 6)
	_, first := e.place(q)
	e.add(noodles, tea, 5)
	_, again := e.place(q)
	refused(t, first, "changed")
	refused(t, again, "the basket's lines or choices")
	if e.posts() != 0 {
		t.Fatal("sent")
	}
}

func TestWhatCameOfTheOrder(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(*env)
		status  string
		state   accounts.AttemptState
		says    string
	}{
		"refused with words":        {func(e *env) { e.dev.RefuseOrder(400, "No couriers") }, StatusNotOrdered, accounts.AttemptFailed, "No couriers"},
		"401":                       {func(e *env) { e.dev.FailNext(ordersPath, 401) }, StatusNotOrdered, accounts.AttemptFailed, "sign-in"},
		"403":                       {func(e *env) { e.answer(ordersPath, 403, ``) }, StatusNotOrdered, accounts.AttemptFailed, "refused this server"},
		"connection cut":            {func(e *env) { e.dev.LoseOrderAnswer(0, 0) }, StatusUnknown, accounts.AttemptUnknown, ""},
		"500 after it was made":     {func(e *env) { e.dev.LoseOrderAnswer(500, 0) }, StatusUnknown, accounts.AttemptUnknown, ""},
		"502":                       {func(e *env) { e.answer(ordersPath, 502, `{"code":502,"err":"x"}`) }, StatusUnknown, accounts.AttemptUnknown, ""},
		"408":                       {func(e *env) { e.answer(ordersPath, 408, `{"code":408,"err":"x"}`) }, StatusUnknown, accounts.AttemptUnknown, ""},
		"409":                       {func(e *env) { e.answer(ordersPath, 409, `{"code":409,"err":"x"}`) }, StatusUnknown, accounts.AttemptUnknown, ""},
		"423":                       {func(e *env) { e.answer(ordersPath, 423, `{"code":423,"err":"x"}`) }, StatusUnknown, accounts.AttemptUnknown, ""},
		"429":                       {func(e *env) { e.answer(ordersPath, 429, `{"code":429,"err":"x"}`) }, StatusUnknown, accounts.AttemptUnknown, ""},
		"captcha":                   {func(e *env) { e.dev.CaptchaOrder() }, StatusUnknown, accounts.AttemptUnknown, ""},
		"success without number":    {func(e *env) { e.answer(ordersPath, 200, `{}`) }, StatusUnknown, accounts.AttemptUnknown, ""},
		"4xx without an error body": {func(e *env) { e.answer(ordersPath, 400, `<html>`) }, StatusUnknown, accounts.AttemptUnknown, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			q := e.quoted()
			sends := 0
			c.arrange(e)
			// Counted here, since an answer made up above never reaches the made-up Yandex.
			e.mu.Lock()
			inner := e.intercept
			e.mu.Unlock()
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path == ordersPath {
					sends++
				}
				return inner != nil && inner(w, r)
			})
			res := e.placed(q)
			a := e.only()
			if res.Status != c.status || a.State != c.state || !strings.Contains(res.Reason, c.says) || sends != 1 {
				t.Fatalf("result %+v, attempt %+v, %d sends", res, a, sends)
			}
			if len(e.followed) != 1 {
				t.Fatalf("followed: %v", e.followed)
			}
			again := e.placed(q)
			if again.Status != c.status || !again.Reused || sends != 1 {
				t.Fatalf("again: %+v, %d sends", again, sends)
			}
		})
	}
}

func TestTheOrderIsSentEvenWhenTheCallerGivesUp(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	caller, cancel := context.WithCancel(ctx)
	e.before(ordersPath, func(*http.Request) { cancel() })
	res, err := e.p.Place(caller, person, q.Code, q.Store, q.Total)
	must(t, err)
	if res.Status != StatusWaiting || res.OrderNr == "" || e.only().State != accounts.AttemptWaiting {
		t.Fatalf("result %+v", res)
	}
}

func TestAnOrderThatCannotBeFollowedOrWasTakenForAbandonedKeepsItsNumber(t *testing.T) {
	for name, c := range map[string]struct {
		meanwhile func(*env)
		state     accounts.AttemptState
		status    string
	}{
		"another login is linked": {func(e *env) { e.link(devyandex.SessionB) }, accounts.AttemptUnknown, StatusUnknown},
		"the account is unlinked": {func(e *env) { must(e.t, e.sessions.Unlink(person)) }, accounts.AttemptUnknown, StatusUnknown},
		"another process started": {func(e *env) { must(e.t, e.store.MarkStaleSending(noon)) }, accounts.AttemptWaiting, StatusWaiting},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			q := e.quoted()
			e.before(ordersPath, func(*http.Request) { c.meanwhile(e) })
			res := e.placed(q)
			a := e.only()
			if res.Status != c.status || res.OrderNr == "" || a.State != c.state || a.OrderNr != res.OrderNr || e.posts() != 1 {
				t.Fatalf("result %+v, attempt %+v", res, a)
			}
		})
	}
}

// A refusal met after the order, here by the session's own look at the sign-in, must not turn a sent
// order into a refused one.
func TestOnlyTheOrdersOwnAnswerIsSorted(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != ordersPath {
			return false
		}
		e.dev.ServeHTTP(httptest.NewRecorder(), r)
		e.dev.AgeOut(devyandex.SessionA)
		w.WriteHeader(500)
		return true
	})
	res := e.placed(q)
	if res.Status != StatusUnknown || e.only().State != accounts.AttemptUnknown {
		t.Fatalf("result %+v", res)
	}
}

func TestAnythingChangedSincePreparingSendsNothing(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*env)
		says   string
	}{
		"another quantity": {func(e *env) { e.add(noodles, tea, 6) }, "lines or choices"},
		"another line":     {func(e *env) { e.add(noodles, bowl, 1, soy) }, "lines or choices"},
		"a price":          {func(e *env) { e.dev.SetPrice(noodles, tea, 601) }, "the total"},
		"the card": {func(e *env) {
			e.dev.SetCards(devyandex.SessionA, 2)
			e.settings(func(s *accounts.Settings) { s.CardID = "card-dev-4000000001-2" })
		}, "the card"},
		"the address":  {func(e *env) { e.settings(func(s *accounts.Settings) { s.AddressID = "102" }) }, "delivery address"},
		"an agreement": {func(e *env) { e.dev.SetCheckout(devyandex.Checkout{Agreement: true}) }, "accepted"},
		"the hold":     {func(e *env) { e.dev.SetCheckout(devyandex.Checkout{HoldExtra: 5}) }, "bank is to hold"},
		"the offer":    {func(e *env) { e.dev.SetCheckout(devyandex.Checkout{NoPoints: true}) }, "Yandex's offer"},
		"the basket": {func(e *env) {
			must(e.t, e.emptyBasket(noodles))
			e.add(noodles, tea, 5)
		}, "the basket"},
		"an empty basket": {func(e *env) { must(e.t, e.emptyBasket(noodles)) }, noBasket},
		"sold out":        {func(e *env) { e.dev.SellOut(noodles, tea) }, "item 1001"},
		"ordering off":    {func(e *env) { e.settings(func(s *accounts.Settings) { s.Ordering = false }) }, "turned off"},
		"the limit": {func(e *env) {
			l := kzt(1)
			e.settings(func(s *accounts.Settings) { s.Limit = &l })
		}, "above the spending limit"},
		"another login": {func(e *env) {
			e.link(devyandex.SessionB)
			e.add(noodles, tea, 5)
		}, "the Yandex login"},
		"the login, while pricing": {func(e *env) {
			e.before(checkoutPath, func(*http.Request) { e.link(devyandex.SessionB) })
		}, "another Yandex login"},
		"the limit, while pricing": {func(e *env) {
			l := kzt(1)
			e.before(checkoutPath, func(*http.Request) { e.settings(func(s *accounts.Settings) { s.Limit = &l }) })
		}, "above the spending limit"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			q := e.quoted()
			c.change(e)
			_, err := e.place(q)
			refused(t, err, "not placed", c.says)
			if e.posts() != 0 || len(e.attempts()) != 0 {
				t.Fatalf("%d sent, %+v", e.posts(), e.attempts())
			}
		})
	}
}

func TestASpeedNoLongerOfferedSendsNothing(t *testing.T) {
	e := newEnv(t)
	e.add(noodles, tea, 5)
	q, err := e.p.Prepare(ctx, person, noodles, true)
	must(t, err)
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != checkoutPath {
			return false
		}
		rec := httptest.NewRecorder()
		e.dev.ServeHTTP(rec, r)
		w.WriteHeader(rec.Code)
		_, _ = w.Write([]byte(strings.ReplaceAll(rec.Body.String(), `"priority_delivery"`, `"delivery"`)))
		return true
	})
	_, err = e.place(q)
	refused(t, err, "speed")
	if e.posts() != 0 {
		t.Fatal("sent")
	}
}

func TestAWrongStoreOrTotalSendsNothingAndKeepsTheCode(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	other := q.Total
	other.Amount++
	for _, c := range []struct {
		account, store string
		total          yandex.Money
		want           error
	}{
		{person, grocer, q.Total, ErrMismatch},
		{person, noodles, other, ErrMismatch},
		{person, noodles, yandex.Money{Amount: q.Total.Amount, Currency: "EUR"}, ErrMismatch},
		{stranger, noodles, q.Total, ErrUnknown},
	} {
		if c.account == stranger {
			must(t, e.store.Create(stranger, noon))
			must(t, e.sessions.LinkWithCookie(ctx, stranger, devyandex.SessionB, devyandex.SessionB, nil))
		}
		if _, err := e.p.Place(ctx, c.account, q.Code, c.store, c.total); !errors.Is(err, c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if e.posts() != 0 {
		t.Fatal("sent")
	}
	if res := e.placed(q); res.Status != StatusWaiting {
		t.Fatalf("result %+v", res)
	}
}

func TestAnExpiredCodeSendsNothing(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.advance(DefaultTTL)
	if _, err := e.place(q); !errors.Is(err, ErrUnknown) || e.posts() != 0 {
		t.Fatalf("err = %v", err)
	}
}

func TestNoCheckoutIsOpenedWhileAnOrderAwaitsPayment(t *testing.T) {
	e := newEnv(t)
	e.dev.SetCheckout(devyandex.Checkout{KeepBasket: true})
	e.add(noodles, tea, 5)
	one, err := e.p.Prepare(ctx, person, noodles, false)
	must(t, err)
	two, err := e.p.Prepare(ctx, person, noodles, false)
	must(t, err)
	first := e.placed(one)
	// As where the order was made by another program, or its record was lost.
	must(t, e.store.Update(person, func(r *accounts.Record) error { r.Attempts = nil; return nil }))
	checkouts := e.checkouts()
	_, err = e.place(two)
	refused(t, err, "not placed", first.OrderNr, "awaits payment")
	_, err = e.p.Prepare(ctx, person, noodles, false)
	refused(t, err, "not prepared", first.OrderNr, "awaits payment")
	if e.posts() != 1 || e.checkouts() != checkouts {
		t.Fatalf("%d sent, %d more checkouts", e.posts(), e.checkouts()-checkouts)
	}
}

func TestNoCheckoutIsOpenedWhenTheAwaitedOrderCannotBeRead(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	checkouts := e.checkouts()
	e.answer(awaitingPath, 500, ``)
	for name, call := range map[string]func() error{
		"prepare": func() error { _, err := e.p.Prepare(ctx, person, noodles, false); return err },
		"place":   func() error { _, err := e.place(q); return err },
	} {
		var step *StepError
		if err := call(); !errors.As(err, &step) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if e.posts() != 0 || e.checkouts() != checkouts {
		t.Fatalf("%d sent, %d more checkouts", e.posts(), e.checkouts()-checkouts)
	}
}

func TestNothingIsSentOnceTheServerIsStopping(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	stop := make(chan struct{})
	close(stop)
	e.p.Stop = stop
	_, err := e.place(q)
	refused(t, err, "stopping")
	if e.posts() != 0 || len(e.attempts()) != 0 {
		t.Fatal("sent")
	}
}

// Another process keeps its own codes, and may place an order between this one's last check and its send.
func TestACodeMadeBeforeAnotherOrderWentThroughSendsNothing(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.before(checkoutPath, func(*http.Request) {
		e.put(accounts.Attempt{Key: "other", Store: noodles, State: accounts.AttemptPlaced, StartedAt: noon, FinishedAt: noon})
	})
	_, err := e.place(q)
	refused(t, err, "earlier order")
	if e.posts() != 0 {
		t.Fatal("sent")
	}
}

func TestAnOrderLeftSendingByARestartIsUnclearAndNotSentAgain(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.put(accounts.Attempt{Key: accounts.AttemptKey(q.Code), Store: noodles, State: accounts.AttemptSending, StartedAt: noon})
	must(t, e.store.MarkStaleSending(noon))
	res := e.placed(q)
	if res.Status != StatusUnknown || e.posts() != 0 {
		t.Fatalf("result %+v", res)
	}
	_, err := e.p.Prepare(ctx, person, noodles, false)
	refused(t, err, "may have gone through")
}

func TestTheOrderedBasketIsEmptiedOnlyWhileItHoldsWhatWasOrdered(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(*env)
		emptied bool
	}{
		"as ordered":        {func(*env) {}, true},
		"changed since":     {func(e *env) { e.add(noodles, tea, 6) }, false},
		"no record of it":   {func(e *env) { e.edit(func(a *accounts.Attempt) { a.Lines = "" }) }, false},
		"by another login":  {func(e *env) { e.edit(func(a *accounts.Attempt) { a.Login = "other" }) }, false},
		"gone already":      {func(e *env) { must(e.t, e.emptyBasket(noodles)) }, true},
		"a new basket here": {func(e *env) { e.edit(func(a *accounts.Attempt) { a.BasketID = "old" }) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.dev.SetCheckout(devyandex.Checkout{KeepBasket: true})
			e.dev.SetPayment(devyandex.Payment{Script: devyandex.PaidAtOnce})
			e.placed(e.quoted())
			a := e.only()
			_, _, err := e.p.Settle(person, a, accounts.AttemptPlaced, "", "")
			must(t, err)
			c.change(e)
			removals := e.dev.Count("DELETE", "/api/v2/cart")
			err = e.p.EmptyOrdered(ctx, person, a.Key)
			if got := !e.only().BasketPending; got != c.emptied || (err == nil) != c.emptied {
				t.Fatalf("emptied %v, err %v", got, err)
			}
			if !c.emptied && e.dev.Count("DELETE", "/api/v2/cart") != removals {
				t.Fatal("a basket was removed that is not the one ordered")
			}
			// What is still pending blocks the store, except where another login made it.
			q, err := e.p.Prepare(ctx, person, noodles, false)
			if blocked := err != nil && strings.Contains(err.Error(), "is placed and its basket"); blocked != (!c.emptied && name != "by another login") {
				t.Fatalf("prepare: %v", err)
			}
			if name == "by another login" {
				e.placed(q)
			}
		})
	}
}

func TestCheckPaymentTellsTheWaitingOrderThenTheLastSettledOne(t *testing.T) {
	e := newEnv(t)
	check := func(status, nr string) {
		t.Helper()
		res, err := e.p.CheckPayment(ctx, person)
		must(t, err)
		if res.Status != status || res.OrderNr != nr {
			t.Fatalf("got %+v, want %s %s", res, status, nr)
		}
	}
	check(StatusNone, "")
	res := e.placed(e.quoted())
	before := e.only()
	calls := len(e.dev.Calls())
	check(StatusWaiting, res.OrderNr)
	// No link is held, so the payment is read once for it: nothing else is asked.
	made := e.dev.Calls()[calls:]
	if e.only() != before || len(made) != 1 || made[0].Path != "/eats/v1/eats-payments/v1/order/tracking" {
		t.Fatalf("checking changed something or asked too much: %+v", made)
	}
	_, _, err := e.p.Settle(person, before, accounts.AttemptFailed, "not paid", "")
	must(t, err)
	check(StatusNotOrdered, res.OrderNr)
	e.advance(25 * time.Hour)
	check(StatusNone, "")
}

func TestAnOrderThatWaitsIsWarnedOfAtItsStore(t *testing.T) {
	e := newEnv(t)
	e.placed(e.quoted())
	got, err := e.p.Unclear(ctx, person, noodles, grocer)
	must(t, err)
	if !strings.Contains(got[noodles], "is not yet paid") || !strings.Contains(got[noodles], "checkout") || got[grocer] != "" {
		t.Fatalf("warnings: %v", got)
	}
}

func TestWhatAPaymentReadingSays(t *testing.T) {
	for state, want := range map[yandex.PaymentState]Reading{
		yandex.PaymentWaiting: ReadingUnpaid, yandex.PaymentBank: ReadingUnpaid, yandex.PaymentRefused: ReadingUnpaid,
		yandex.PaymentDone: ReadingPaid, yandex.PaymentCancelled: ReadingNeither, yandex.PaymentUnclear: ReadingNeither, "": ReadingNeither,
	} {
		if got := ReadingOf(yandex.Payment{State: state}, nil); got != want {
			t.Errorf("%q: %v", state, got)
		}
		if ReadingOf(yandex.Payment{State: state}, errors.New("failed")) != ReadingNeither {
			t.Errorf("%q with an error says something", state)
		}
	}
}

func TestAChangedChoiceSendsNothing(t *testing.T) {
	e := newEnv(t)
	e.add(noodles, bowl, 1, soy)
	q := e.quoted()
	cart, err := e.line(noodles, "1003")
	must(t, err)
	_, err = shop.Update(ctx, e.sessions, person, noodles, at, []shop.Line{{Line: cart, Options: yandex.Picks{penut}}})
	must(t, err)
	_, err = e.place(q)
	refused(t, err, "lines or choices")
	if e.posts() != 0 {
		t.Fatal("sent")
	}
}

// twice runs the function it is given again, as a session may.
type twice struct{ *accounts.Sessions }

func (s twice) WithFreshSession(ctx context.Context, id string, fn func(context.Context, string) error) error {
	return s.Sessions.WithFreshSession(ctx, id, func(ctx context.Context, token string) error {
		if err := fn(ctx, token); err != nil {
			return err
		}
		return fn(ctx, token)
	})
}

func TestASessionThatRunsTheOrderTwiceSendsItOnce(t *testing.T) {
	e := newEnv(t)
	// Paid at once and the basket kept, so that nothing but the first send stands in the way of a second.
	e.dev.SetCheckout(devyandex.Checkout{KeepBasket: true})
	e.dev.SetPayment(devyandex.Payment{Script: devyandex.PaidAtOnce})
	q := e.quoted()
	e.p.Preparer.Accounts = twice{e.sessions}
	checkouts := e.checkouts()
	res, err := e.place(q)
	must(t, err)
	if res.Status != StatusWaiting || e.posts() != 1 || e.checkouts() != checkouts+1 {
		t.Fatalf("%d sent, %d checkouts, %+v", e.posts(), e.checkouts()-checkouts, res)
	}
}

// flaky is a record that cannot be written, or cannot be read once it was written.
type flaky struct {
	AttemptStore
	changes, updates int // how many of the next writes fail
	lostAfterChange  bool
	lost             bool
}

var errDisk = errors.New("the disk is full")

func (f *flaky) Get(id string) (accounts.Record, error) {
	if f.lost {
		return accounts.Record{}, errDisk
	}
	return f.AttemptStore.Get(id)
}

func (f *flaky) Update(id string, fn func(*accounts.Record) error) error {
	if f.updates > 0 {
		f.updates--
		return errDisk
	}
	return f.AttemptStore.Update(id, fn)
}

func (f *flaky) ChangeAttempt(id, key string, from accounts.AttemptState, nr string, change func(*accounts.Attempt)) (bool, error) {
	if f.changes > 0 {
		f.changes--
		return false, errDisk
	}
	applied, err := f.AttemptStore.ChangeAttempt(id, key, from, nr, change)
	f.lost = f.lostAfterChange
	return applied, err
}

func TestAnOrderThatCannotBeRecordedIsStillToldWithItsNumber(t *testing.T) {
	for name, c := range map[string]struct {
		failing  int
		recorded bool
	}{"for a moment": {2, true}, "for good": {1000, false}} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			q := e.quoted()
			e.p.recordPause = time.Millisecond
			e.p.Attempts = &flaky{AttemptStore: e.store, changes: c.failing}
			res := e.placed(q)
			a := e.only()
			said := strings.Join(res.Notes, " ")
			if res.Status != StatusWaiting || res.OrderNr == "" || e.posts() != 1 || len(e.followed) != 1 {
				t.Fatalf("result %+v, followed %v", res, e.followed)
			}
			if (a.OrderNr == res.OrderNr) != c.recorded || strings.Contains(said, "could not be recorded here") == c.recorded {
				t.Fatalf("result %+v, attempt %+v", res, a)
			}
		})
	}
}

func TestARefusedOrderThatCannotBeRecordedIsNotToldAsNotOrdered(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.p.recordPause = time.Millisecond
	e.p.Attempts = &flaky{AttemptStore: e.store, changes: 1000}
	e.dev.RefuseOrder(400, "No couriers")
	res := e.placed(q)
	if res.Status != StatusUnknown || !strings.Contains(strings.Join(res.Notes, " "), "could not be recorded here") {
		t.Fatalf("result %+v", res)
	}
}

func TestACodeSpentOnAnUnrecordedAttemptAsksForANewOne(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.p.Attempts = &flaky{AttemptStore: e.store, updates: 1}
	_, err := e.place(q)
	refused(t, err, "could not be recorded", prepareAgain)
	if strings.Contains(err.Error(), "Try again") || e.posts() != 0 {
		t.Fatalf("%v", err)
	}
}

func TestAnOrderThatNeverLeftIsNotToldAsRefusedByYandex(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	// A client that may not order stops the request before it leaves.
	client := yandex.New("yandex.example.com", yandex.WithBaseURL(e.url), yandex.WithPace(10000, 10000), yandex.WithClock(e.clock))
	e.p.Preparer.Accounts = accounts.NewSessions(e.store, client, accounts.Config{Now: e.clock})
	res := e.placed(q)
	if res.Status != StatusNotOrdered || strings.Contains(res.Reason, "Yandex Eats refused") || !strings.Contains(res.Reason, "never left") {
		t.Fatalf("result %+v", res)
	}
}

func TestAWriteThatCannotBeReadBackIsNotToldAsUnrecorded(t *testing.T) {
	e := newEnv(t)
	e.unclear()
	e.p.Attempts = &flaky{AttemptStore: e.store, lostAfterChange: true}
	res, err := e.p.Resolve(ctx, person, noodles, true, "seen")
	must(t, err)
	if res.Status != StatusPlaced || e.only().State != accounts.AttemptPlaced {
		t.Fatalf("result %+v", res)
	}
}

// The follower leaves why it could not tell, such as a cancel that was followed by a payment.
func TestAnUnclearOrderIsToldWithWhatIsKnownOfIt(t *testing.T) {
	e := newEnv(t)
	e.put(accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptUnknown, StartedAt: noon, Outcome: paidCancelled})
	res, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	if res.Status != StatusUnknown || !slices.Contains(res.Notes, paidCancelled) {
		t.Fatalf("got %+v", res)
	}
}

// An old unclear order must not be taken for what became of a newer one.
func TestCheckPaymentTellsTheLastSettledOrderAndNamesTheUnclearOne(t *testing.T) {
	e := newEnv(t)
	e.put(accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptUnknown, StartedAt: noon, FinishedAt: noon, Total: kzt(1000)})
	e.advance(72 * time.Hour)
	check := func(status, store string) Result {
		t.Helper()
		res, err := e.p.CheckPayment(ctx, person)
		must(t, err)
		if res.Status != status || res.Store != store {
			t.Fatalf("got %+v", res)
		}
		return res
	}
	check(StatusUnknown, noodles)
	e.put(accounts.Attempt{Key: "l", Store: grocer, State: accounts.AttemptFailed, StartedAt: e.clock(), FinishedAt: e.clock()})
	said := strings.Join(check(StatusNotOrdered, grocer).Notes, " ")
	for _, want := range []string{noodles, "2030-01-02 12:00 UTC", "KZT 1000.00", "resolve_order"} {
		if !strings.Contains(said, want) {
			t.Errorf("%q does not say %q", said, want)
		}
	}
	e.advance(25 * time.Hour)
	check(StatusUnknown, noodles)
}

// An old order settled after a newer one was placed is not the last one on record.
func TestCheckPaymentTellsTheSettledOrderStartedLast(t *testing.T) {
	e := newEnv(t)
	e.put(accounts.Attempt{Key: "new", Store: grocer, State: accounts.AttemptPlaced, StartedAt: noon.Add(time.Hour), FinishedAt: noon.Add(time.Hour)})
	e.put(accounts.Attempt{Key: "old", Store: noodles, State: accounts.AttemptFailed, StartedAt: noon, FinishedAt: noon.Add(48 * time.Hour)})
	e.advance(48 * time.Hour)
	res, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	if res.Status != StatusPlaced || res.Store != grocer {
		t.Fatalf("got %+v", res)
	}
}

func TestTheUnclearNoteSaysACardTransactionMayBeOfACancelledOrder(t *testing.T) {
	if !strings.Contains(unknownNote, "cancelled but charged") {
		t.Error(unknownNote)
	}
}

func TestCheckPaymentLeadsWithTheUnclearOrderStartedLast(t *testing.T) {
	e := newEnv(t)
	e.put(accounts.Attempt{Key: "l", Store: grocer, State: accounts.AttemptPlaced, StartedAt: noon, FinishedAt: noon, Total: kzt(500), BasketPending: true})
	e.advance(6 * time.Hour)
	e.put(accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptUnknown, StartedAt: e.clock(), Total: kzt(1000)})
	res, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	if res.Status != StatusUnknown || res.Store != noodles {
		t.Fatalf("got %+v", res)
	}
	said := strings.Join(res.Notes, " ")
	for _, want := range []string{grocer, "2030-01-02 12:00 UTC", "KZT 500.00", "was placed", "not known to be emptied"} {
		if !strings.Contains(said, want) {
			t.Errorf("%q does not say %q", said, want)
		}
	}
}

func TestAnExpiredSignInIsNotToldAsALeftoverBasket(t *testing.T) {
	e := newEnv(t)
	e.dev.SetCheckout(devyandex.Checkout{KeepBasket: true})
	e.dev.SetPayment(devyandex.Payment{Script: devyandex.PaidAtOnce})
	e.placed(e.quoted())
	_, _, err := e.p.Settle(person, e.only(), accounts.AttemptPlaced, "", "")
	must(t, err)
	e.dev.AgeOut(devyandex.SessionA)
	_, err = e.p.Prepare(ctx, person, noodles, false)
	if _, ok := IsRefusal(err); ok || !errors.Is(err, accounts.ErrExpired) {
		t.Fatalf("err = %v", err)
	}
}

func TestPlaceSaysTheDeliveryTimeExpectedAsTheOrderWasSent(t *testing.T) {
	for status, followed := range map[string]bool{StatusPlaced: true, StatusWaiting: false} {
		t.Run(status, func(t *testing.T) {
			var e *env
			if followed {
				e = newFollowing(t).env
				e.p.PlaceWait = 5 * time.Second
			} else {
				e = newEnv(t)
			}
			q := e.quoted()
			e.rewrite(checkoutPath, func(s string) string { return strings.ReplaceAll(s, `"max":45,"min":35`, `"max":120,"min":90`) })
			res := e.placed(q)
			if got := strings.Join(res.Notes, " "); res.Status != status || !strings.Contains(got, "90-120 minutes") {
				t.Fatalf("%s: %q", res.Status, got)
			}
		})
	}
}

func TestCheckPaymentReadsNothingWhileYandexHoldsTheLoginBack(t *testing.T) {
	e := newEnv(t)
	e.dev.SetPayment(devyandex.Payment{Script: devyandex.NeverApproved})
	e.placed(e.quoted())
	read := 0
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != paymentPath {
			return false
		}
		read++
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	})
	check := func(want int) {
		t.Helper()
		res, err := e.p.CheckPayment(ctx, person)
		must(t, err)
		if res.Status != StatusWaiting || read != want {
			t.Fatalf("status %s after %d readings, want %d", res.Status, read, want)
		}
	}
	check(1)
	check(1)
	e.advance(2 * time.Minute)
	check(2)
}

func TestAPlacedOrderCancelledSinceIsToldSoAndBlocksNothing(t *testing.T) {
	e := newEnv(t)
	e.dev.SetPayment(devyandex.Payment{Script: devyandex.PaidAtOnce})
	res := e.placed(e.quoted())
	_, _, err := e.p.Settle(person, e.only(), accounts.AttemptPlaced, "", "")
	must(t, err)
	still, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	if still.Status != StatusPlaced {
		t.Fatalf("before the cancel: %+v", still)
	}
	e.dev.CancelLastOrder()
	gone, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	if gone.Status != StatusCancelled || gone.OrderNr != res.OrderNr || gone.Paid || strings.Contains(strings.Join(gone.Notes, " "), "is placed") {
		t.Fatalf("after the cancel: %+v", gone)
	}
	if a := e.only(); a.Outcome != cancelledSince || a.BasketPending {
		t.Fatalf("recorded %+v", a)
	}
	e.add(noodles, tea, 5)
	q, err := e.p.Prepare(ctx, person, noodles, false)
	must(t, err)
	if q.Earlier != "" {
		t.Fatalf("warned of a cancelled order: %q", q.Earlier)
	}
}

func TestPrepareItselfSeesThatTheLastOrderWasCancelled(t *testing.T) {
	e := newEnv(t)
	e.dev.SetPayment(devyandex.Payment{Script: devyandex.PaidAtOnce})
	e.placed(e.quoted())
	_, _, err := e.p.Settle(person, e.only(), accounts.AttemptPlaced, "", "")
	must(t, err)
	e.dev.CancelLastOrder()
	e.add(noodles, tea, 5)
	q, err := e.p.Prepare(ctx, person, noodles, false)
	must(t, err)
	if q.Earlier != "" || len(q.Bill.Lines) != 1 {
		t.Fatalf("%+v", q)
	}
}

func TestAPlacedOrderStaysPlacedWhereYandexCannotBeAsked(t *testing.T) {
	e := newEnv(t)
	e.dev.SetPayment(devyandex.Payment{Script: devyandex.PaidAtOnce})
	nr := e.placed(e.quoted()).OrderNr
	_, _, err := e.p.Settle(person, e.only(), accounts.AttemptPlaced, "", "")
	must(t, err)
	e.answer(ordersPath+"/"+nr, http.StatusInternalServerError, "")
	res, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	if res.Status != StatusPlaced || e.only().Outcome != "" {
		t.Fatalf("%+v", res)
	}
}
