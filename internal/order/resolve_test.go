package order

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// unclear places an order whose answer is lost and which awaiting-payment never lists.
func (e *env) unclear() {
	e.t.Helper()
	e.dev.LoseOrderAnswer(500, devyandex.NeverListed)
	if res := e.placed(e.quoted()); res.Status != StatusUnknown {
		e.t.Fatalf("result %+v", res)
	}
	e.advance(time.Minute) // past the time in which it could still be on its way
}

const historyPath = "/eats/v1/orders-info/v1/orders"

func TestNotOrderedWithoutANumber(t *testing.T) {
	checked := WithPersonChecked(ctx)
	t.Run("an empty order list is not enough", func(t *testing.T) {
		e := newEnv(t)
		e.unclear()
		e.answer(historyPath, 200, `{"orders":[]}`)
		_, err := e.p.Resolve(ctx, person, noodles, false, "not in the list")
		refused(t, err, "not recorded", "bank statement")
		if e.only().State != accounts.AttemptUnknown {
			t.Fatal("settled")
		}
		res, err := e.p.Resolve(checked, person, noodles, false, "nothing on the statement")
		must(t, err)
		if a := e.only(); res.Status != StatusNotOrdered || a.State != accounts.AttemptFailed || a.Evidence != "nothing on the statement" || e.posts() != 1 {
			t.Fatalf("result %+v, attempt %+v", res, a)
		}
		e.add(noodles, tea, 5)
		if _, err := e.p.Prepare(ctx, person, noodles, false); err != nil {
			t.Fatal(err)
		}
	})
	for name, c := range map[string]struct {
		arrange  func(*env)
		evidence string
		says     string
	}{
		"without evidence":              {func(e *env) { e.answer(historyPath, 200, `{"orders":[]}`) }, "  ", "no evidence"},
		"an order on its way":           {func(*env) {}, "seen", "may be that order"},
		"the order list cannot be read": {func(e *env) { e.answer(historyPath, 500, ``) }, "seen", "could not be asked"},
		"another login is linked": {func(e *env) {
			must(e.t, e.store.Update(person, func(r *accounts.Record) error { r.Attempts[0].Login = "other"; return nil }))
		}, "seen", "another Yandex login"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.unclear()
			c.arrange(e)
			_, err := e.p.Resolve(checked, person, noodles, false, c.evidence)
			refused(t, err, c.says)
			if e.only().State != accounts.AttemptUnknown {
				t.Fatal("settled")
			}
		})
	}
	t.Run("an order awaiting payment", func(t *testing.T) {
		e := newEnv(t)
		e.dev.LoseOrderAnswer(500, 0)
		e.placed(e.quoted())
		e.advance(time.Minute)
		e.answer(historyPath, 200, `{"orders":[]}`)
		_, err := e.p.Resolve(checked, person, noodles, false, "seen")
		refused(t, err, "awaits payment")
	})
}

func TestOrderedWithoutANumberNeedsNoMoreAndSendsNothing(t *testing.T) {
	e := newEnv(t)
	e.dev.SetCheckout(devyandex.Checkout{KeepBasket: true})
	e.unclear()
	res, err := e.p.Resolve(ctx, person, noodles, true, "")
	must(t, err)
	if a := e.only(); res.Status != StatusPlaced || res.BasketLeft || a.State != accounts.AttemptPlaced || a.BasketPending || e.posts() != 1 {
		t.Fatalf("result %+v, attempt %+v", res, a)
	}
}

// numbered leaves an unclear attempt whose order Yandex named, as where the sign-in ended while it waited.
func (e *env) numbered(pay devyandex.Payment) {
	e.t.Helper()
	e.dev.SetPayment(pay)
	e.placed(e.quoted())
	_, err := e.store.ChangeAttempt(person, e.only().Key, accounts.AttemptWaiting, e.only().OrderNr, func(a *accounts.Attempt) {
		a.State = accounts.AttemptUnknown
	})
	must(e.t, err)
}

func TestAnOrderWithANumberIsSettledByWhatYandexSaysOfIt(t *testing.T) {
	checked := WithPersonChecked(ctx)
	for name, c := range map[string]struct {
		pay     devyandex.Payment
		ordered bool
		state   accounts.AttemptState
		says    string
	}{
		"paid, said not ordered":   {devyandex.Payment{Script: devyandex.PaidAtOnce}, false, accounts.AttemptPlaced, ""},
		"cancelled, said ordered":  {devyandex.Payment{Script: devyandex.Cancelled}, true, accounts.AttemptFailed, ""},
		"unpaid, said ordered":     {devyandex.Payment{Script: devyandex.NeverApproved}, true, accounts.AttemptUnknown, "not paid"},
		"unpaid, said not":         {devyandex.Payment{Script: devyandex.NeverApproved}, false, accounts.AttemptUnknown, "not paid"},
		"unreadable, said not":     {devyandex.Payment{Script: devyandex.UnknownStatus}, false, accounts.AttemptUnknown, "does not show it cancelled"},
		"unreadable, said ordered": {devyandex.Payment{Script: devyandex.UnknownStatus}, true, accounts.AttemptPlaced, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.numbered(c.pay)
			// The first reading of a script that ends is not its end.
			if c.pay.Script == devyandex.Cancelled {
				_, _, err := e.sessionsPayment()
				must(t, err)
			}
			_, err := e.p.Resolve(checked, person, noodles, c.ordered, "seen")
			if c.says != "" {
				refused(t, err, c.says)
			} else {
				must(t, err)
			}
			if a := e.only(); a.State != c.state || e.posts() != 1 {
				t.Fatalf("attempt %+v", a)
			}
		})
	}
}

func TestResolveLeavesWhatIsNotUnclear(t *testing.T) {
	e := newEnv(t)
	_, err := e.p.Resolve(ctx, person, noodles, true, "")
	refused(t, err, "nothing to record")
	e.placed(e.quoted())
	_, err = e.p.Resolve(ctx, person, noodles, true, "")
	refused(t, err, "waits for the bank")
	if e.only().State != accounts.AttemptWaiting {
		t.Fatal("changed")
	}
}

func TestAnOrderStillBeingSentIsNotSettledUntilItsSendingIsOver(t *testing.T) {
	e := newEnv(t)
	e.put(accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptSending, StartedAt: noon, Total: kzt(1000)})
	_, err := e.p.Resolve(ctx, person, noodles, true, "")
	refused(t, err, "still be on its way")
	if !strings.Contains(err.Error(), "12:00:50") || e.only().State != accounts.AttemptSending {
		t.Fatalf("%v", err)
	}
	e.advance(time.Minute)
	res, err := e.p.Resolve(ctx, person, noodles, true, "")
	must(t, err)
	if res.Status != StatusPlaced {
		t.Fatalf("result %+v", res)
	}
}

// sessionsPayment reads the one attempt's payment once, as a follower would.
func (e *env) sessionsPayment() (yandex.Payment, time.Duration, error) {
	var pay yandex.Payment
	var pause time.Duration
	err := e.sessions.WithSession(ctx, person, func(ctx context.Context, token string) (err error) {
		pay, pause, err = e.sessions.Client().PaymentStatus(ctx, token, e.only().OrderNr)
		return err
	})
	return pay, pause, err
}

// lost is an order of unclear outcome with no number, long enough ago to be settled.
func (e *env) lost() {
	e.t.Helper()
	e.put(accounts.Attempt{Key: "k", Store: noodles, StoreName: "Lantern", Total: kzt(1000), State: accounts.AttemptUnknown, StartedAt: noon})
	e.advance(time.Minute)
}

// shows makes Yandex Eats list one delivered order, made when created says and tracked at the store
// of slug; "" leaves either untold.
func (e *env) shows(nr, store, cost, created, slug string) {
	list := `{"orders":[{"order_nr":"` + nr + `","widgets":{"general":{"name":"` + store + `","cost_value":"` + cost + `","currency":"KZT"}}}]}`
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		body, status := "", 200
		switch {
		case r.URL.Path == historyPath:
			body = list
		case strings.HasSuffix(r.URL.Path, "order-details") && created != "":
			body = `{"order":{"order_nr":"` + nr + `","header":{"created_at":"` + created + `"}}}`
		case strings.HasSuffix(r.URL.Path, "tracking-for-desktop") && slug != "":
			body = `{"tracked_order":{"order_nr":"` + nr + `"},"analytics":{"place_slug":"` + slug + `"}}`
		case strings.HasSuffix(r.URL.Path, "order-details"), strings.HasSuffix(r.URL.Path, "tracking-for-desktop"):
			body, status = `{"code":404,"err":"no"}`, 404
		default:
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return true
	})
}

func TestAnOrderInTheHistoryThatMayBeItKeepsItFromBeingCalledNotOrdered(t *testing.T) {
	const after, before = "2030-01-02T12:00:30Z", "2029-12-01T12:00:00Z"
	for name, c := range map[string]struct {
		nr, store, cost, created, slug string
		maybe                          bool
	}{
		"delivered, from the store":                 {"1-1", "Lantern", "5.00", "", "", true},
		"with no number":                            {"", "Lantern", "5.00", "", "", true},
		"another name, the same total":              {"1-1", "Other", "1000.00", "", "", true},
		"another name, made since":                  {"1-1", "Other", "5.00", after, "", true},
		"another name and total, no time":           {"1-1", "Other", "5.00", "", "", false},
		"the same store by its slug":                {"1-1", "Other", "5.00", "", noodles, true},
		"another store by its slug":                 {"1-1", "Lantern", "5.00", after, grocer, false},
		"another store by slug, the same total":     {"1-1", "Other", "1000.00", after, grocer, true},
		"from the store and total, but made before": {"1-1", "Lantern", "1000.00", before, noodles, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.lost()
			e.shows(c.nr, c.store, c.cost, c.created, c.slug)
			_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "seen")
			if !c.maybe {
				must(t, err)
				return
			}
			refused(t, err, c.nr, "may be that order", "with ordered")
			if e.only().State != accounts.AttemptUnknown {
				t.Fatal("settled")
			}
		})
	}
}

func TestAnAwaitingOrderOfNoNamedStoreMayBeTheUnclearOne(t *testing.T) {
	e := newEnv(t)
	e.lost()
	e.answer(awaitingPath, 200, `{"order_nr":"1-1","cart":{"id":"another"}}`)
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "seen")
	refused(t, err, "1-1", "awaits payment")
}

// A second process takes an order that another is still sending for one left behind.
func TestAnUnclearOrderWithNoNumberIsNotSettledWhileItMayStillBeSent(t *testing.T) {
	e := newEnv(t)
	e.put(accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptUnknown, StartedAt: noon, FinishedAt: noon, Total: kzt(1000)})
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "seen")
	refused(t, err, "still be on its way", "12:00:50")
	if e.only().State != accounts.AttemptUnknown {
		t.Fatal("settled")
	}
}
