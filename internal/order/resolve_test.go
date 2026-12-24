package order

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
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

const (
	historyPath  = "/eats/v1/orders-info/v1/orders"
	trackingPath = "/eats/v1/eats-orders-tracking/v1/tracking-for-desktop"
)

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
	refused(t, err, "is not yet paid")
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
	e.lists(nr, store, cost, "", created, slug)
}

// lists is shows with the words the list dates the order by.
func (e *env) lists(nr, store, cost, date, created, slug string) {
	list := `{"orders":[{"order_nr":"` + nr + `","widgets":{"general":{"name":"` + store + `","cost_value":"` + cost +
		`","currency":"KZT","date":"` + date + `"}}}]}`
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

// kazakhstan is a host whose list dates are read, five hours ahead of UTC.
const kazakhstan = "eda.yandex.kz"

// sentAt puts an unclear attempt started then, and moves the clock to after it.
func (e *env) sentAt(started time.Time, after time.Duration) {
	e.t.Helper()
	e.advance(started.Add(after).Sub(e.clock()))
	e.put(accounts.Attempt{Key: "k", Store: noodles, StoreName: "Lantern", Total: kzt(1000), State: accounts.AttemptUnknown, StartedAt: started})
}

// settles asks to record that nothing was ordered, which an order that may be the one refuses.
func (e *env) settles(maybe bool) {
	e.t.Helper()
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "seen")
	if !maybe {
		must(e.t, err)
		return
	}
	refused(e.t, err, "may be that order")
	if e.only().State != accounts.AttemptUnknown {
		e.t.Fatal("settled")
	}
}

// An order from another store for another total is ruled out unless made while the unclear one was sent.
func TestAnOrderOfAnotherStoreAndTotalMayBeItOnlyIfMadeWhileItWasSent(t *testing.T) {
	sent := time.Date(2030, 12, 31, 18, 59, 30, 0, time.UTC) // 23:59:30 on 31 December there
	for name, c := range map[string]struct {
		date, created string
		maybe         bool
	}{
		"the minute it was sent":        {"31 December 23:59", "", true},
		"after midnight":                {"1 January 00:00", "", true},
		"minutes before":                {"31 December 23:50", "", false},
		"after it can have gone":        {"1 January 00:10", "", false},
		"the day alone":                 {"31 December", "", true},
		"the next day alone":            {"1 January", "", true},
		"an earlier day":                {"30 December", "", false},
		"details, with an offset":       {"", "2030-12-31T18:59:40+0000", true},
		"details, long before":          {"", "2030-12-01T12:00:00+0000", false},
		"details, long after":           {"", "2030-12-31T19:12:00Z", false},
		"details, as the list words it": {"", "1 December 12:00", false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnvAt(t, kazakhstan)
			e.sentAt(sent, 16*time.Minute)
			e.lists("1-1", "Other", "5.00", c.date, c.created, "")
			e.settles(c.maybe)
		})
	}
}

// The date alone, which may be read wrongly or be that of the delivery, rules out an order of the same
// store or total only a day away.
func TestAnOrderOfTheStoreOrTotalIsRuledOutByTimeOnlyADayAway(t *testing.T) {
	for name, c := range map[string]struct {
		date, store, cost, slug string
		maybe                   bool
	}{
		"delivered hours later":         {"2 January 21:00", "Lantern", "5.00", noodles, true},
		"a clock eight minutes slow":    {"2 January 16:52", "Other", "1000.00", grocer, true},
		"a clock eight minutes fast":    {"2 January 17:08", "Lantern", "5.00", "", true},
		"nearly a day before":           {"1 January 18:00", "Lantern", "5.00", "", true},
		"nearly a day after":            {"3 January 16:00", "Lantern", "5.00", "", true},
		"more than a day before":        {"1 January 16:00", "Lantern", "1000.00", noodles, false},
		"more than a day after":         {"3 January 18:00", "Lantern", "1000.00", noodles, false},
		"hours later, neither of those": {"2 January 21:00", "Other", "5.00", grocer, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnvAt(t, kazakhstan)
			e.sentAt(noon, 24*time.Hour)
			e.lists("1-1", c.store, c.cost, c.date, "", c.slug)
			e.settles(c.maybe)
		})
	}
}

func TestEveryTimeToldOfAnOrderIsTheStoresWithItsOffset(t *testing.T) {
	e := newEnvAt(t, kazakhstan)
	e.put(accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptUnknown, StartedAt: noon, FinishedAt: noon, Total: kzt(1000)})
	const started = "started 2030-01-02 17:00 UTC+05:00"
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "seen")
	refused(t, err, "no earlier than 17:00:50 UTC+05:00")
	_, err = e.p.Prepare(ctx, person, noodles, false)
	refused(t, err, started)
	e.put(accounts.Attempt{Key: "w", Store: grocer, State: accounts.AttemptPlaced, StartedAt: noon.Add(-time.Hour), Total: kzt(500)})
	warned, err := e.p.Unclear(ctx, person, grocer)
	must(t, err)
	res, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	for said, want := range map[string]string{
		warned[grocer]:               "started 2030-01-02 16:00 UTC+05:00",
		strings.Join(res.Notes, " "): "started 2030-01-02 16:00 UTC+05:00",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("%q does not say %q", said, want)
		}
	}
}

// noon is 12:00 UTC: each host's list words it in its own country's time.
func TestTheListDateIsReadInTheHostsCountry(t *testing.T) {
	const then, before = "2030-01-02T12:00:00Z", "2029-12-01T12:00:00Z"
	for name, c := range map[string]struct {
		host, date, created string
		maybe               bool
	}{
		"Kazakhstan":                        {kazakhstan, "2 January 17:00", before, true},
		"Russia":                            {"eda.yandex.ru", "2 January 15:00", before, true},
		"Belarus":                           {"eda.yandex.by", "2 January 15:00", before, true},
		"Kyrgyzstan":                        {"eda.yandex.kg", "2 January 18:00", before, true},
		"another country, made then":        {"yandex.example.com", "2 January 03:00", then, true},
		"another country, made long before": {"yandex.example.com", "2 January 17:00", before, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnvAt(t, c.host)
			e.sentAt(noon, time.Minute)
			e.lists("1-1", "Other", "5.00", c.date, c.created, "")
			e.settles(c.maybe)
		})
	}
}

func TestTheListDateIsOfTheYearNearestTheAttempt(t *testing.T) {
	newYearsEve := time.Date(2030, 12, 31, 18, 59, 30, 0, time.UTC)
	for name, c := range map[string]struct {
		sent time.Time
		date string
	}{
		"settled thirteen months later": {noon, "2 January 17:00"},
		"sent before the new year":      {newYearsEve, "1 January 00:00"},
		"dated before the new year":     {newYearsEve.Add(2 * time.Minute), "31 December 23:59"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnvAt(t, kazakhstan)
			e.sentAt(c.sent, 396*24*time.Hour)
			e.lists("1-1", "Other", "5.00", c.date, "", "")
			e.settles(true)
		})
	}
}

// history makes Yandex Eats list orders of the given number, store, total and date, newest first, and
// tell nothing more of any. It counts the details asked.
func (e *env) history(asked *int, orders ...[4]string) {
	var list []string
	for _, o := range orders {
		list = append(list, `{"order_nr":"`+o[0]+`","widgets":{"general":{"name":"`+o[1]+`","cost_value":"`+o[2]+
			`","currency":"KZT","date":"`+o[3]+`"}}}`)
	}
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		body, status := `{"code":404,"err":"no"}`, 404
		switch {
		case r.URL.Path == historyPath:
			body, status = `{"orders":[`+strings.Join(list, ",")+`]}`, 200
		case strings.HasSuffix(r.URL.Path, "order-details"):
			*asked++
		case strings.HasSuffix(r.URL.Path, "tracking-for-desktop"):
		default:
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		return true
	})
}

func TestAnOddlyDatedEntryHidesNoneListedAfterIt(t *testing.T) {
	e := newEnvAt(t, kazakhstan)
	e.sentAt(noon, time.Minute)
	asked := 0
	e.history(&asked,
		[4]string{"1-3", "Lantern", "1000.00", "9 February 12:00"},
		[4]string{"1-2", "Lantern", "1000.00", "1 December 12:00"},
		[4]string{"1-1", "Lantern", "1000.00", "2 January 17:00"})
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "seen")
	refused(t, err, "1-1", "may be that order")
	if strings.Contains(err.Error(), "1-2") || strings.Contains(err.Error(), "1-3") || asked != 0 {
		t.Fatalf("%d details asked, refused with %v", asked, err)
	}
}

func TestEveryOrderThatMayBeItIsNamedAndRuledOutByNumberAlone(t *testing.T) {
	e := newEnvAt(t, kazakhstan)
	e.sentAt(noon, time.Minute)
	asked := 0
	e.history(&asked,
		[4]string{"1-2", "Lantern", "5.00", "2 January 17:05"},
		[4]string{"1-1", "Lantern", "1000.00", "2 January 17:00"})
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "seen")
	refused(t, err, "1-2", "KZT 5.00", "1-1", "KZT 1000.00", "2030-01-02 17:00 UTC+05:00", "other_order_numbers 1-2, 1-1")
	_, err = e.p.Resolve(WithOtherOrder(WithPersonChecked(ctx), "1-2", "9-9"), person, noodles, false, "seen")
	refused(t, err, "order 1-1", "may be that order")
	_, err = e.p.Resolve(WithOtherOrder(ctx, "1-2", "1-1"), person, noodles, false, "seen")
	refused(t, err, "bank statement")
	if e.only().State != accounts.AttemptUnknown {
		t.Fatal("settled")
	}
	res, err := e.p.Resolve(WithOtherOrder(WithPersonChecked(ctx), "1-1", "9-9", "1-2"), person, noodles, false, strings.Repeat("seen ", 60))
	must(t, err)
	if res.Status != StatusNotOrdered {
		t.Fatalf("result %+v", res)
	}
	if ev := e.only().Evidence; !strings.HasPrefix(ev, "other orders, as the person says: 1-2, 1-1; seen") || len(ev) > maxEvidence {
		t.Fatalf("evidence %q", ev)
	}
}

func TestNotOrderedIsNotRecordedWhileYandexCannotBeAsked(t *testing.T) {
	for name, c := range map[string]struct {
		path   string
		status int // 0 ends the caller's context instead of answering
	}{
		"details fail":        {"order-details", 500},
		"details are limited": {"order-details", 429},
		"tracking fails":      {"tracking-for-desktop", 500},
		"the caller gives up": {"order-details", 0},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.lost()
			// Another store's, so that a skipped order would let "not ordered" through.
			e.shows("1-1", "Other", "5.00", "", "")
			caller, cancel := context.WithCancel(ctx)
			defer cancel()
			listed := e.intercept
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				if !strings.HasSuffix(r.URL.Path, c.path) {
					return listed(w, r)
				}
				if c.status == 0 {
					// The server sees the caller go only once the body is read.
					_, _ = io.Copy(io.Discard, r.Body)
					cancel()
					<-r.Context().Done()
					return true
				}
				w.WriteHeader(c.status)
				return true
			})
			_, err := e.p.Resolve(WithPersonChecked(caller), person, noodles, false, "seen")
			refused(t, err, "could not be asked")
			if e.only().State != accounts.AttemptUnknown {
				t.Fatal("settled")
			}
		})
	}
}

func TestOrderedUnderAnotherLoginDoesNotSayTheStoreStaysBlocked(t *testing.T) {
	e := newEnv(t)
	e.unclear()
	e.edit(func(a *accounts.Attempt) { a.Login = "other" })
	res, err := e.p.Resolve(ctx, person, noodles, true, "")
	must(t, err)
	if res.Status != StatusPlaced || strings.Contains(strings.Join(res.Notes, " "), "stays blocked") {
		t.Fatalf("result %+v", res)
	}
}

// listed answers the history with pages of one order each, the page after the last given repeating it.
func (e *env) listed(pages ...string) (read *int) {
	read = new(int)
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != historyPath {
			return false
		}
		order := pages[min(*read, len(pages)-1)]
		*read++
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"orders":[%s],"pagination_settings":{"cursor":"c%d","has_more":true}}`, order, *read)
		return true
	})
	return read
}

func listedOrder(nr, date string, tenge int64) string {
	return fmt.Sprintf(`{"order_nr":%q,"widgets":{"general":{"name":"Elsewhere","date":%q,"cost_value":"%d","currency":"KZT"}}}`, nr, date, tenge)
}

func TestNotOrderedReadsTheHistoryBackToTheAttempt(t *testing.T) {
	const newer, atOnce, older = "2030-01-20T12:00:00+00:00", "2030-01-02T12:00:00+00:00", "2029-12-01T12:00:00+00:00"
	for name, c := range map[string]struct {
		pages func(total int64) []string
		says  string
		read  int
	}{
		"the order is on a later page": {func(total int64) []string {
			return []string{listedOrder("1", newer, 1), listedOrder("2", atOnce, total)}
		}, "may be that order", historyPages},
		"an older order ends the reading": {func(int64) []string {
			return []string{listedOrder("1", newer, 1), listedOrder("2", older, 1)}
		}, "", 2},
		"the bound is met first": {func(int64) []string { return []string{listedOrder("1", newer, 1)} }, "cannot be told", historyPages},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.unclear()
			read := e.listed(c.pages(e.only().Total.Amount / 100)...)
			_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "seen")
			state := accounts.AttemptUnknown
			if c.says == "" {
				must(t, err)
				state = accounts.AttemptFailed
			} else {
				refused(t, err, c.says)
			}
			if e.only().State != state || *read != c.read {
				t.Fatalf("state %q after %d pages", e.only().State, *read)
			}
		})
	}
}

func TestAnOrderThatCannotBeAskedAboutIsNamedAndCanBePassedOver(t *testing.T) {
	e := newEnv(t)
	e.unclear()
	history := `{"orders":[` + listedOrder("261202-1", "2030-01-02T12:00:00+00:00", 1) + `]}`
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case historyPath:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, history)
		case trackingPath:
			w.WriteHeader(http.StatusInternalServerError)
		default:
			return false
		}
		return true
	})
	checked := WithPersonChecked(ctx)
	_, err := e.p.Resolve(checked, person, noodles, false, "seen")
	refused(t, err, "order 261202-1", "other_order_numbers 261202-1")
	if e.only().State != accounts.AttemptUnknown {
		t.Fatal("settled")
	}
	_, err = e.p.Resolve(WithOtherOrder(checked, "261202-1"), person, noodles, false, "seen")
	must(t, err)
	if e.only().State != accounts.AttemptFailed {
		t.Fatal("not settled")
	}
}

func TestAnOrderRecordedAsOrderedOnAWordIsNotToldAsPaid(t *testing.T) {
	e := newEnv(t)
	e.unclear()
	res, err := e.p.Resolve(ctx, person, noodles, true, "seen")
	must(t, err)
	later, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	for _, r := range []Result{res, later} {
		if r.Status != StatusPlaced || r.Paid || !slices.Contains(r.Notes, notShownPaid) {
			t.Fatalf("result %+v", r)
		}
	}
}

// The answer to the order was lost, it was paid at once, and the order list does not show it yet.
func TestALostOrderThatWasPaidIsNotRecordedAsNotOrdered(t *testing.T) {
	e := newEnv(t)
	e.dev.SetPayment(devyandex.Payment{Script: devyandex.PaidAtOnce})
	e.dev.LoseOrderAnswer(500, 0)
	e.placed(e.quoted())
	e.advance(time.Minute)
	e.answer(historyPath, 200, `{"orders":[]}`)
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "nothing on the statement")
	refused(t, err, "may be that order", "other_order_numbers")
	if e.only().State != accounts.AttemptUnknown {
		t.Fatal("settled")
	}
}

func TestAnOldLastOrderDoesNotKeepALostOneOpen(t *testing.T) {
	e := newEnv(t)
	e.unclear()
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		body := ""
		switch r.URL.Path {
		case historyPath:
			body = `{"orders":[]}`
		case awaitingPath: // made long before, as its details say
			body = `{"order_nr":"261208-00000001","status":{"id":4},"payment_status":{"id":2},"awaiting_payment":false}`
		default:
			return false
		}
		_, _ = io.WriteString(w, body)
		return true
	})
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "nothing on the statement")
	must(t, err)
	if e.only().State != accounts.AttemptFailed {
		t.Fatal("still open")
	}
}

func TestACancelledOrderWithItsPaymentOverIsRecordedAsPerhapsCharged(t *testing.T) {
	e := newEnv(t)
	e.numbered(devyandex.Payment{Script: devyandex.NeverApproved})
	e.dev.CancelLastOrder()
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, true, "seen")
	must(t, err)
	if a := e.only(); a.State != accounts.AttemptFailed || a.Outcome != cancelledCharged {
		t.Fatalf("%+v", a)
	}
}

func TestALastOrderOfTheSameStoreMayBeTheLostOneWhateverItsNameAndTotal(t *testing.T) {
	e := newEnv(t)
	e.unclear()
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == historyPath:
			_, _ = io.WriteString(w, `{"orders":[]}`)
		case r.URL.Path == awaitingPath:
			_, _ = io.WriteString(w, `{"order_nr":"1-1","status":{"id":1},"payment_status":{"id":2},"awaiting_payment":false,
				"cart":{"place_slug":"`+noodles+`","place":{"name":"Another name"},"decimal_total":"1"}}`)
		case strings.HasSuffix(r.URL.Path, "order-details") || r.URL.Path == trackingPath:
			w.WriteHeader(http.StatusNotFound)
		default:
			return false
		}
		return true
	})
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "nothing on the statement")
	refused(t, err, "may be that order")
}
