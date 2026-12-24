package order

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/vault"
)

const paymentPath = "/eats/v1/eats-payments/v1/order/tracking"

// following is an env whose attempts are really followed, on the settable clock: a wait between two
// readings moves it on at once.
type following struct {
	*env
	dir string
	f   *Follower

	// woke, when set, is run after each wait, with how many there were.
	woke  func(n int)
	waits []time.Duration
}

func newFollowing(t *testing.T) *following {
	t.Helper()
	e := &following{env: newEnv(t), dir: t.TempDir()}
	// The same person on a store whose folder the test knows.
	e.open()
	must(t, e.store.Create(person, noon))
	e.link(devyandex.SessionA)
	e.p.Preparer.Accounts, e.p.Attempts = e.sessions, e.store
	e.f = e.follower(e.p)
	return e
}

// open makes a store and sessions over the data folder, as a process does when it starts.
func (e *following) open() {
	e.t.Helper()
	v, err := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	must(e.t, err)
	client := e.sessions.Client()
	e.store = accounts.New(v, e.dir, 5)
	e.sessions = accounts.NewSessions(e.store, client, accounts.Config{Now: e.clock})
}

func (e *following) follower(p *Placer) *Follower {
	f := newFollower(p, e.store, e.dir)
	n := 0
	f.sleep = func(d time.Duration) bool {
		e.advance(d)
		e.mu.Lock()
		e.waits = append(e.waits, d)
		n++
		woke, now := e.woke, n
		e.mu.Unlock()
		if woke != nil {
			woke(now)
		}
		return f.ctx.Err() == nil
	}
	e.t.Cleanup(func() { _ = f.Close(context.Background()) })
	return f
}

// idle waits until the follower has nothing left to follow.
func (e *following) idle(f *Follower) {
	e.t.Helper()
	eventually(e.t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.running) == 0
	})
}

// order places two cups of tea whose payment goes as pay says.
func (e *following) order(pay devyandex.Payment) {
	e.t.Helper()
	e.dev.SetPayment(pay)
	e.placed(e.quoted())
}

// settled places such an order and follows it to the end.
func (e *following) settled(pay devyandex.Payment) accounts.Attempt {
	e.t.Helper()
	e.order(pay)
	e.idle(e.f)
	return e.only()
}

func (e *following) cancels() int {
	n := 0
	for _, c := range e.dev.Calls() {
		if c.Method == http.MethodPost && strings.HasSuffix(c.Path, "/cancel") {
			n++
		}
	}
	return n
}

func (e *following) readings() int { return e.dev.Count("POST", paymentPath) }

// basketKept is whether the ordered basket is still there.
func (e *following) basketKept() bool {
	e.t.Helper()
	id, err := e.line(noodles, tea)
	must(e.t, err)
	return id != ""
}

func (e *following) keepBasket() { e.dev.SetCheckout(devyandex.Checkout{KeepBasket: true}) }

func want(t *testing.T, a accounts.Attempt, state accounts.AttemptState, outcome string) {
	t.Helper()
	if a.State != state || a.Outcome != outcome {
		t.Fatalf("state %q, outcome %q; want %q, %q", a.State, a.Outcome, state, outcome)
	}
}

func TestFollowPaidAfterTheBankPlacesAndEmpties(t *testing.T) {
	e := newFollowing(t)
	e.keepBasket()
	var link string
	e.woke = func(int) {
		if url := e.p.verifyURL(person, e.only().Key); url != "" {
			link = url
		}
	}
	a := e.settled(devyandex.Payment{Script: devyandex.BankApproval})
	want(t, a, accounts.AttemptPlaced, "")
	if a.BasketPending || e.basketKept() || e.cancels() != 0 {
		t.Fatalf("pending %v, kept %v, cancels %d", a.BasketPending, e.basketKept(), e.cancels())
	}
	if !strings.HasPrefix(link, "https://trust-rs.yandex.kz/") || e.p.verifyURL(person, a.Key) != "" {
		t.Fatalf("link while waiting %q", link)
	}
	if slices.Min(e.waits) < 3*time.Second {
		t.Fatalf("read too often: %v", e.waits)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "accounts", person+"."+a.Key+".follow.lock")); !os.IsNotExist(err) {
		t.Fatalf("lease left: %v", err)
	}
}

func TestFollowPaidAtOncePlaces(t *testing.T) {
	e := newFollowing(t)
	want(t, e.settled(devyandex.Payment{Script: devyandex.PaidAtOnce}), accounts.AttemptPlaced, "")
}

func TestFollowLeavesAChangedBasketAlone(t *testing.T) {
	e := newFollowing(t)
	e.keepBasket()
	e.woke = func(n int) {
		if n == 1 {
			e.add(noodles, tea, 7)
		}
	}
	a := e.settled(devyandex.Payment{Script: devyandex.BankApproval})
	want(t, a, accounts.AttemptPlaced, "")
	if !a.BasketPending || !e.basketKept() {
		t.Fatalf("pending %v, kept %v", a.BasketPending, e.basketKept())
	}
}

func TestGiveUpAnOrderNeverApprovedOnlyPastItsDeadline(t *testing.T) {
	e := newFollowing(t)
	e.keepBasket()
	var early bool
	e.woke = func(int) { early = early || e.cancels() > 0 && e.clock().Before(noon.Add(payWithin)) }
	a := e.settled(devyandex.Payment{Script: devyandex.NeverApproved})
	want(t, a, accounts.AttemptFailed, "not paid, given up")
	if early || e.cancels() != 1 || !e.basketKept() {
		t.Fatalf("early %v, cancels %d, basket kept %v", early, e.cancels(), e.basketKept())
	}
}

func TestGiveUpAPaymentRefusedTwiceFiveSecondsApart(t *testing.T) {
	e := newFollowing(t)
	var cancelledAt time.Time
	e.on(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancelledAt = e.clock()
		}
		return false
	})
	want(t, e.settled(devyandex.Payment{Script: devyandex.ErrorHeld}), accounts.AttemptFailed, "not paid, given up")
	// pending, a wait of 3 s, error, 5 s, error again
	if e.cancels() != 1 || cancelledAt != noon.Add(8*time.Second) {
		t.Fatalf("cancels %d at %v after %v", e.cancels(), cancelledAt.Sub(noon), e.waits)
	}
}

func TestFollowPlacesAPaymentRefusedOnceAndThenPaid(t *testing.T) {
	e := newFollowing(t)
	want(t, e.settled(devyandex.Payment{Script: devyandex.ErrorThenDone}), accounts.AttemptPlaced, "")
	if e.cancels() != 0 {
		t.Fatal("cancelled")
	}
}

func TestFollowTellsACancelledOrderAsNotPaid(t *testing.T) {
	e := newFollowing(t)
	want(t, e.settled(devyandex.Payment{Script: devyandex.Cancelled}), accounts.AttemptFailed, "not paid")
	if e.cancels() != 0 {
		t.Fatal("cancelled by us")
	}
}

func TestGiveUpNeverOnAStatusNobodyKnows(t *testing.T) {
	e := newFollowing(t)
	want(t, e.settled(devyandex.Payment{Script: devyandex.UnknownStatus}), accounts.AttemptUnknown, "")
	if e.cancels() != 0 || e.clock().Before(noon.Add(payWithin)) {
		t.Fatalf("cancels %d, left at %v", e.cancels(), e.clock())
	}
}

func TestGiveUpNeverWhenTheReadingFailsAtTheDeadline(t *testing.T) {
	e := newFollowing(t)
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved, FailReadingsAfter: 10 * time.Minute}),
		accounts.AttemptUnknown, "")
	if e.cancels() != 0 {
		t.Fatal("cancelled without knowing")
	}
}

func TestGiveUpAnsweredAndThenPaidIsUnknown(t *testing.T) {
	e := newFollowing(t)
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved, Cancel: devyandex.CancelAcceptedPaid}),
		accounts.AttemptUnknown, paidCancelled)
	if e.cancels() != 1 {
		t.Fatal(e.cancels())
	}
}

func TestGiveUpRefusedAndThenPaidPlaces(t *testing.T) {
	e := newFollowing(t)
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved, Cancel: devyandex.CancelRefusedPaid}),
		accounts.AttemptPlaced, "")
	if e.cancels() != 1 {
		t.Fatal(e.cancels())
	}
}

func TestGiveUpRefusedAndStillUnpaidIsUnknownAfterAMinute(t *testing.T) {
	e := newFollowing(t)
	a := e.settled(devyandex.Payment{Script: devyandex.NeverApproved, Cancel: devyandex.CancelRefused})
	want(t, a, accounts.AttemptUnknown, cancelRefused)
	if e.cancels() != 1 || e.clock().Sub(a.Deadline) < time.Minute {
		t.Fatalf("cancels %d, left %v past the deadline", e.cancels(), e.clock().Sub(a.Deadline))
	}
}

func TestGiveUpWithNoClearAnswerNeverCallsTheOrderPlaced(t *testing.T) {
	e := newFollowing(t)
	// The cancel reaches Yandex, which answers that the order was paid, and the answer is lost.
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/cancel") {
			return false
		}
		e.dev.ServeHTTP(httptest.NewRecorder(), r)
		w.WriteHeader(http.StatusBadGateway)
		return true
	})
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved, Cancel: devyandex.CancelRefusedPaid}),
		accounts.AttemptUnknown, cancelAsked)
}

func TestFollowFindsAnOrderWhoseAnswerWasLost(t *testing.T) {
	e := newFollowing(t)
	e.dev.LoseOrderAnswer(500, 2*time.Minute)
	a := e.settled(devyandex.Payment{Script: devyandex.BankApproval})
	want(t, a, accounts.AttemptPlaced, "")
	if a.OrderNr == "" || e.posts() != 1 {
		t.Fatalf("number %q, orders sent %d", a.OrderNr, e.posts())
	}
}

func TestFollowStopsLookingForAnOrderNeverListed(t *testing.T) {
	e := newFollowing(t)
	e.dev.LoseOrderAnswer(500, devyandex.NeverListed)
	a := e.settled(devyandex.Payment{Script: devyandex.BankApproval})
	want(t, a, accounts.AttemptUnknown, sentNoAnswer)
	if a.OrderNr != "" || e.cancels() != 0 || e.readings() != 0 {
		t.Fatalf("number %q, cancels %d, readings %d", a.OrderNr, e.cancels(), e.readings())
	}
	if d := e.clock().Sub(noon); d < lookFor || d > lookFor+maxPace {
		t.Fatalf("looked for %v", d)
	}
}

func TestFollowTakesNoOrderThatDiffersInBasketOrTotal(t *testing.T) {
	for name, body := range map[string]func(a accounts.Attempt) string{
		"total": func(a accounts.Attempt) string {
			return `{"order_nr":"261223-00000099","cart":{"id":"` + a.BasketID + `","decimal_total":"1"}}`
		},
		"basket": func(a accounts.Attempt) string {
			return `{"order_nr":"261223-00000099","cart":{"id":"another","decimal_total":"` + strconv.FormatInt(a.Total.Amount/100, 10) + `"}}`
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFollowing(t)
			e.dev.LoseOrderAnswer(500, devyandex.NeverListed)
			var listed string
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/api/v1/orders/awaiting-payment" || e.posts() == 0 {
					return false
				}
				if listed == "" {
					listed = body(e.only())
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(listed))
				return true
			})
			a := e.settled(devyandex.Payment{})
			want(t, a, accounts.AttemptUnknown, sentNoAnswer)
			if a.OrderNr != "" {
				t.Fatalf("took %q", a.OrderNr)
			}
		})
	}
}

func TestGiveUpNeverOnceSignedOut(t *testing.T) {
	for name, at := range map[string]int{"early": 2, "as the deadline passes": 300} {
		t.Run(name, func(t *testing.T) {
			e := newFollowing(t)
			e.woke = func(n int) {
				if n == at {
					e.dev.AgeOut(devyandex.SessionA)
				}
			}
			want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptUnknown, "")
			if e.cancels() != 0 {
				t.Fatal("cancelled")
			}
			// Told at once, not only when the deadline comes.
			if late := e.clock().Sub(noon.Add(time.Duration(at) * minPace)); late > maxPace {
				t.Fatalf("left unknown %v after the sign-out", late)
			}
		})
	}
}

func TestFollowReadsNothingOnceAnotherLoginIsLinked(t *testing.T) {
	e := newFollowing(t)
	var before int
	e.woke = func(n int) {
		if n == 2 {
			// An order made with another login than the one linked, and not yet moved.
			e.edit(func(a *accounts.Attempt) { a.Login = "another" })
			before = e.readings()
		}
	}
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptUnknown, "")
	if e.readings() != before || e.cancels() != 0 {
		t.Fatalf("readings %d after %d, cancels %d", e.readings(), before, e.cancels())
	}
}

// interrupted places an order and stops the follower at its second wait, leaving the order waiting.
func (e *following) interrupted(pay devyandex.Payment) {
	e.t.Helper()
	e.woke = func(n int) {
		if n == 2 {
			e.f.stop()
		}
	}
	a := e.settled(pay)
	e.woke = nil
	if a.State != accounts.AttemptWaiting {
		e.t.Fatalf("not left waiting: %+v", a)
	}
}

// restart is a new process over the same data folder.
func (e *following) restart() *Follower {
	e.t.Helper()
	f := e.follower(e.newProcess())
	must(e.t, f.start())
	return f
}

func (e *following) newProcess() *Placer {
	e.open()
	return &Placer{Preparer: &Preparer{Accounts: e.sessions, Quotes: &Quotes{Now: e.clock}}, Attempts: e.store, Now: e.clock}
}

func TestFollowAWaitingOrderAgainAfterARestart(t *testing.T) {
	e := newFollowing(t)
	e.interrupted(devyandex.Payment{Script: devyandex.BankApproval})
	e.idle(e.restart())
	want(t, e.only(), accounts.AttemptPlaced, "")
}

func TestGiveUpAnOrderFoundUnpaidPastItsDeadline(t *testing.T) {
	e := newFollowing(t)
	e.interrupted(devyandex.Payment{Script: devyandex.ErrorHeld})
	e.advance(time.Hour)
	// One reading past the deadline that says error is enough.
	e.idle(e.restart())
	want(t, e.only(), accounts.AttemptFailed, "not paid, given up")
}

func TestFollowReadsFirstAnOrderFoundPastItsDeadline(t *testing.T) {
	e := newFollowing(t)
	e.interrupted(devyandex.Payment{Script: devyandex.BankApproval})
	// The order was paid while nobody followed it.
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != paymentPath {
			return false
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"order":{"payment":{"status":"done"}}}`))
		return true
	})
	e.advance(time.Hour)
	e.idle(e.restart())
	want(t, e.only(), accounts.AttemptPlaced, "")
	if e.cancels() != 0 {
		t.Fatal("a paid order was cancelled")
	}
}

func TestGiveUpSendsNoSecondCancelAfterARestart(t *testing.T) {
	e := newFollowing(t)
	e.woke = func(int) {
		if e.cancels() == 1 {
			e.f.stop()
		}
	}
	a := e.settled(devyandex.Payment{Script: devyandex.NeverApproved, Cancel: devyandex.CancelRefused})
	want(t, a, accounts.AttemptWaiting, cancelRefused)
	e.woke = nil
	e.idle(e.restart())
	want(t, e.only(), accounts.AttemptUnknown, cancelRefused)
	if e.cancels() != 1 {
		t.Fatal(e.cancels())
	}
}

func TestFollowEmptiesAtStartTheBasketOfAPlacedOrder(t *testing.T) {
	e := newFollowing(t)
	e.keepBasket()
	e.woke = func(n int) {
		if n == 1 {
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodDelete {
					return false
				}
				w.WriteHeader(http.StatusInternalServerError)
				return true
			})
		}
	}
	a := e.settled(devyandex.Payment{Script: devyandex.BankApproval})
	if !a.BasketPending {
		t.Fatalf("%+v", a)
	}
	e.woke = nil
	e.on(nil)
	e.idle(e.restart())
	if e.only().BasketPending || e.basketKept() {
		t.Fatal("still there")
	}
}

func TestFollowIsDoneByOneProcessAtATime(t *testing.T) {
	e := newFollowing(t)
	entered, release := make(chan struct{}), make(chan struct{})
	e.woke = func(n int) {
		if n == 1 {
			close(entered)
			<-release
		}
	}
	e.order(devyandex.Payment{Script: devyandex.NeverApproved})
	<-entered
	e.woke = nil
	before := e.readings()
	other := e.restart()
	// Long enough for the second to read, were nothing holding it back.
	time.Sleep(20 * time.Millisecond)
	if e.readings() != before {
		t.Error("the second process read while the first held the order")
	}
	close(release)
	e.idle(e.f)
	e.idle(other)
	want(t, e.only(), accounts.AttemptFailed, "not paid, given up")
	if e.cancels() != 1 {
		t.Fatal(e.cancels())
	}
}

func TestFollowIsTakenOverWhenTheFirstProcessStops(t *testing.T) {
	e := newFollowing(t)
	entered, release := make(chan struct{}), make(chan struct{})
	e.woke = func(n int) {
		if n == 1 {
			close(entered)
			<-release
		}
	}
	e.order(devyandex.Payment{Script: devyandex.BankApproval})
	<-entered
	e.woke = nil
	other := e.restart()
	e.f.stop()
	close(release)
	e.idle(e.f)
	e.idle(other)
	want(t, e.only(), accounts.AttemptPlaced, "")
}

func TestFollowStopsWithTheServerWhileWaiting(t *testing.T) {
	e := newFollowing(t)
	stop := make(chan struct{})
	e.p.Stop = stop
	f := newFollower(e.p, e.store, e.dir) // waits in real time
	e.order(devyandex.Payment{Script: devyandex.NeverApproved})
	close(stop)
	e.idle(f)
	ctx, done := context.WithTimeout(ctx, time.Second)
	defer done()
	must(t, f.Close(ctx))
	want(t, e.only(), accounts.AttemptWaiting, "")
}

// eventually waits, in real time, for what another goroutine is to do.
func eventually(t *testing.T, done func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened")
		}
	}
}

func TestFollowReturnsAtOnce(t *testing.T) {
	e := newFollowing(t)
	a := e.waiting(devyandex.Payment{Script: devyandex.BankApproval})
	release := make(chan struct{})
	e.woke = func(int) { <-release }
	f := e.follower(e.p)
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		e.p.Follow(person, a.Key)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Error("Follow blocked its caller")
	}
	close(release)
	e.idle(f)
}

func TestFollowTakesUpAWaitingOrderWhenAProcessStarts(t *testing.T) {
	e := newFollowing(t)
	e.p.follow = nil // the process that placed it died before following
	e.order(devyandex.Payment{Script: devyandex.PaidAtOnce})
	p := e.newProcess()
	f, err := StartFollowing(p, e.store, e.dir)
	must(t, err)
	eventually(t, func() bool { return e.only().State == accounts.AttemptPlaced })
	must(t, f.Close(ctx))
}

func TestFollowTakesUpAnOrderThatNoProcessWasToldOf(t *testing.T) {
	e := newFollowing(t)
	f := e.follower(e.newProcess())
	f.rescan = 5 * time.Millisecond
	must(t, f.start())
	e.p.follow = nil
	e.order(devyandex.Payment{Script: devyandex.PaidAtOnce})
	eventually(t, func() bool { return e.only().State == accounts.AttemptPlaced })
}

// faulty is a store that fails as the test says.
type faulty struct {
	AttemptStore
	get    func() error
	change func(to accounts.Attempt)
}

func (s faulty) Get(id string) (accounts.Record, error) {
	if s.get != nil {
		if err := s.get(); err != nil {
			return accounts.Record{}, err
		}
	}
	return s.AttemptStore.Get(id)
}

func (s faulty) ChangeAttempt(id, key string, from accounts.AttemptState, nr string, change func(*accounts.Attempt)) (bool, error) {
	if s.change != nil {
		var to accounts.Attempt
		change(&to)
		s.change(to)
	}
	return s.AttemptStore.ChangeAttempt(id, key, from, nr, change)
}

// waiting is an order placed and left waiting, with nobody following it yet.
func (e *following) waiting(pay devyandex.Payment) accounts.Attempt {
	e.t.Helper()
	e.p.follow = nil
	e.order(pay)
	a := e.only()
	if a.State != accounts.AttemptWaiting {
		e.t.Fatalf("not waiting: %+v", a)
	}
	return a
}

func TestFollowGoesOnAfterARecordThatWouldNotOpen(t *testing.T) {
	e := newFollowing(t)
	a := e.waiting(devyandex.Payment{Script: devyandex.BankApproval})
	p := e.newProcess()
	failures := 3
	p.Attempts = faulty{AttemptStore: e.store, get: func() error {
		if failures > 0 {
			failures--
			return accounts.ErrUnreadable
		}
		return nil
	}}
	f := e.follower(p)
	f.follow(person, a.Key)
	e.idle(f)
	want(t, e.only(), accounts.AttemptPlaced, "")
}

func TestFollowGoesOnAfterAPanic(t *testing.T) {
	e := newFollowing(t)
	a := e.waiting(devyandex.Payment{Script: devyandex.PaidAtOnce})
	p := e.newProcess()
	panics := 1
	p.Attempts = faulty{AttemptStore: e.store, change: func(accounts.Attempt) {
		if panics > 0 {
			panics--
			panic("boom")
		}
	}}
	f := e.follower(p)
	f.follow(person, a.Key)
	e.idle(f)
	want(t, e.only(), accounts.AttemptPlaced, "")
}

func TestFollowLeavesUnknownWhatItKeepsFailingOn(t *testing.T) {
	e := newFollowing(t)
	a := e.waiting(devyandex.Payment{Script: devyandex.PaidAtOnce})
	p := e.newProcess()
	p.Attempts = faulty{AttemptStore: e.store, change: func(to accounts.Attempt) {
		if to.State == accounts.AttemptPlaced {
			panic("boom")
		}
	}}
	f := e.follower(p)
	f.follow(person, a.Key)
	e.idle(f)
	want(t, e.only(), accounts.AttemptUnknown, "")
	if e.clock().Before(a.Deadline) || e.cancels() != 0 {
		t.Fatalf("left at %v, cancels %d", e.clock(), e.cancels())
	}
}

func TestFollowLeavesAnOrderBeingSentAloneForFiftySeconds(t *testing.T) {
	e := newFollowing(t)
	e.put(accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptSending, Total: kzt(1200), StartedAt: noon})
	calls := len(e.dev.Calls())
	var held accounts.AttemptState
	var asked int
	e.woke = func(int) {
		if e.clock().Before(noon.Add(50 * time.Second)) {
			held, asked = e.only().State, len(e.dev.Calls())-calls
		}
	}
	e.p.Follow(person, "k")
	e.idle(e.f)
	if held != accounts.AttemptSending || asked != 0 {
		t.Fatalf("before 50 s: %q, asked %d times", held, asked)
	}
	// Then it is looked for like any order of unclear outcome, and never cancelled.
	want(t, e.only(), accounts.AttemptUnknown, "")
	if e.only().FinishedAt != noon.Add(50*time.Second) || len(e.dev.Calls()) == calls || e.cancels() != 0 {
		t.Fatalf("made unknown at %v, asked %d times", e.only().FinishedAt.Sub(noon), len(e.dev.Calls())-calls)
	}
}

func TestFollowEmptiesTheBasketThoughTheEndCouldNotBeReadBack(t *testing.T) {
	e := newFollowing(t)
	e.keepBasket()
	a := e.waiting(devyandex.Payment{Script: devyandex.PaidAtOnce})
	p := e.newProcess()
	var written bool
	p.Attempts = faulty{AttemptStore: e.store,
		change: func(to accounts.Attempt) { written = written || to.State == accounts.AttemptPlaced },
		get: func() error {
			if written {
				written = false
				return accounts.ErrUnreadable
			}
			return nil
		}}
	f := e.follower(p)
	f.follow(person, a.Key)
	e.idle(f)
	want(t, e.only(), accounts.AttemptPlaced, "")
	if e.only().BasketPending || e.basketKept() {
		t.Fatal("basket still there")
	}
}

// failing answers 502 to the requests of path while while says so.
func (e *following) failing(path string, while func() bool) {
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != path || !while() {
			return false
		}
		w.WriteHeader(http.StatusBadGateway)
		return true
	})
}

// lapsed is true from the deadline of the order placed at noon until d after it.
func (e *following) lapsed(d time.Duration) func() bool {
	return func() bool {
		late := e.clock().Sub(noon.Add(payWithin))
		return late >= 0 && late < d
	}
}

func TestGiveUpKeepsTheCancelOnRecordWhenTheReadingsAfterItFail(t *testing.T) {
	e := newFollowing(t)
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/cancel") || r.URL.Path == paymentPath && e.cancels() > 0 {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		return false
	})
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptUnknown, cancelAsked)
}

func TestGiveUpReadsOnWhenReadingsFailAtTheDeadline(t *testing.T) {
	e := newFollowing(t)
	e.failing(paymentPath, e.lapsed(2*time.Minute))
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptFailed, "not paid, given up")
}

func TestGiveUpReadsOnWhenReadingsFailAfterTheCancel(t *testing.T) {
	e := newFollowing(t)
	var cancelledAt time.Time
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancelledAt = e.clock()
		}
		if r.URL.Path == paymentPath && !cancelledAt.IsZero() && e.clock().Sub(cancelledAt) < 2*time.Minute {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		return false
	})
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptFailed, "not paid, given up")
}

func TestGiveUpCancelsOnceTheSignInCanBeCheckedAgain(t *testing.T) {
	e := newFollowing(t)
	failures := 3
	e.failing("/eats/v1/launch/v2/native", func() bool {
		if !e.lapsed(time.Hour)() || failures == 0 {
			return false
		}
		failures--
		return true
	})
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptFailed, "not paid, given up")
	if failures != 0 || e.cancels() != 1 {
		t.Fatalf("%d failures left, cancels %d", failures, e.cancels())
	}
}

func TestGiveUpLeavesUnknownWhatItCannotCancelForFiveMinutes(t *testing.T) {
	e := newFollowing(t)
	e.failing("/eats/v1/launch/v2/native", e.lapsed(time.Hour))
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptUnknown, "")
	if late := e.clock().Sub(noon.Add(payWithin)); late < pastFor || late > pastFor+2*time.Minute || e.cancels() != 0 {
		t.Fatalf("left %v past the deadline, cancels %d", late, e.cancels())
	}
}

func TestFollowSkipsAnOrderStillBeingSentWhenItGoesThroughTheRecords(t *testing.T) {
	e := newFollowing(t)
	e.put(accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptSending, Total: kzt(1200), StartedAt: noon})
	e.woke = func(int) { e.f.stop() }
	followed := func() int {
		must(t, e.f.takeUp(false))
		e.f.mu.Lock()
		defer e.f.mu.Unlock()
		return len(e.f.running)
	}
	if n := followed(); n != 0 {
		t.Fatalf("took up %d while the send may be under way", n)
	}
	e.advance(50 * time.Second)
	if followed() != 1 {
		t.Fatal("left alone after the send is over")
	}
}

func TestFollowRemovesAtStartTheLeasesNobodyNeeds(t *testing.T) {
	e := newFollowing(t)
	e.put(accounts.Attempt{Key: "done", Store: noodles, State: accounts.AttemptFailed, StartedAt: noon, FinishedAt: noon})
	e.put(accounts.Attempt{Key: "open", Store: grocer, State: accounts.AttemptUnknown, OrderNr: "261223-00000099",
		StartedAt: noon, FinishedAt: noon})
	lease := func(account, key string) string {
		return filepath.Join(e.dir, "accounts", account+"."+key+".follow.lock")
	}
	gone := []string{lease(person, "done"), lease(person, "pruned"), lease(stranger, "deleted")}
	for _, path := range append(gone, lease(person, "open")) {
		must(t, os.WriteFile(path, nil, 0o600))
	}
	f := e.follower(e.newProcess())
	must(t, f.start())
	e.idle(f)
	for _, path := range gone {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there", filepath.Base(path))
		}
	}
	if _, err := os.Stat(lease(person, "open")); err != nil {
		t.Error("the lease of an unsettled attempt is gone")
	}
}

// lost places an order whose answer is lost, and leaves it unknown with what outcome says of it.
func (e *following) lost(pay devyandex.Payment, outcome string) {
	e.t.Helper()
	e.p.follow = nil
	e.dev.LoseOrderAnswer(500, 0)
	e.order(pay)
	e.edit(func(a *accounts.Attempt) { a.Outcome = outcome })
}

func (e *following) followAgain() {
	e.t.Helper()
	f := e.follower(e.p)
	f.follow(person, e.only().Key)
	e.idle(f)
}

func TestFollowTakesNoOrderThatAnotherAttemptHolds(t *testing.T) {
	e := newFollowing(t)
	e.lost(devyandex.Payment{Script: devyandex.BankApproval}, sentNoAnswer)
	var listed string
	e.before("/api/v1/orders/awaiting-payment", func(r *http.Request) {
		rec := httptest.NewRecorder()
		e.dev.ServeHTTP(rec, r.Clone(ctx))
		var out struct {
			Number string `json:"order_nr"`
		}
		must(t, json.Unmarshal(rec.Body.Bytes(), &out))
		listed = out.Number
		e.put(accounts.Attempt{Key: "earlier", Store: grocer, State: accounts.AttemptFailed, OrderNr: listed})
	})
	e.followAgain()
	if a := e.attempts()[0]; listed == "" || a.OrderNr != "" {
		t.Fatalf("listed %q, took %q", listed, a.OrderNr)
	}
}

func TestGiveUpAFoundOrderOnlyAtItsDeadline(t *testing.T) {
	e := newFollowing(t)
	e.lost(devyandex.Payment{Script: devyandex.ErrorHeld}, sentNoAnswer)
	var early bool
	e.woke = func(int) { early = early || e.cancels() > 0 && e.clock().Before(noon.Add(payWithin)) }
	e.followAgain()
	want(t, e.only(), accounts.AttemptFailed, "not paid, given up")
	if early || e.cancels() != 1 {
		t.Fatalf("early %v, cancels %d", early, e.cancels())
	}
}

func TestGiveUpNeverAFoundOrderThatMayBeThePersonsOwn(t *testing.T) {
	e := newFollowing(t)
	// Nothing on record says that the order ever left.
	e.lost(devyandex.Payment{Script: devyandex.ErrorHeld}, "")
	e.followAgain()
	want(t, e.only(), accounts.AttemptUnknown, foundUnsure)
	if e.cancels() != 0 || e.only().OrderNr == "" {
		t.Fatalf("cancels %d, number %q", e.cancels(), e.only().OrderNr)
	}
}

func TestFollowRecordsThatALostOrderCertainlyLeft(t *testing.T) {
	e := newFollowing(t)
	e.p.follow = nil
	e.dev.LoseOrderAnswer(500, devyandex.NeverListed)
	e.order(devyandex.Payment{})
	if got := e.only().Outcome; got != sentNoAnswer {
		t.Fatalf("outcome %q", got)
	}
}

func TestGiveUpTellsNobodyToApproveWhileTheCancelIsOnItsWay(t *testing.T) {
	e := newFollowing(t)
	var told []string
	var res Result
	e.on(func(_ http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/cancel") {
			return false
		}
		var err error
		res, err = e.p.CheckPayment(ctx, person)
		must(t, err)
		told = append(told, res.Notes...)
		warned, err := e.p.Unclear(ctx, person, noodles)
		must(t, err)
		_, prepareErr := e.p.Prepare(ctx, person, noodles, false)
		_, resolveErr := e.p.Resolve(ctx, person, noodles, true, "seen")
		refused(t, prepareErr)
		refused(t, resolveErr)
		told = append(told, warned[noodles], prepareErr.Error(), resolveErr.Error())
		return false
	})
	e.settled(devyandex.Payment{Script: devyandex.NeverApproved})
	if res.Status != StatusWaiting || !res.GivingUp || res.VerifyURL != "" {
		t.Fatalf("result %+v", res)
	}
	for _, words := range told {
		if !strings.Contains(words, "not to approve") || strings.Contains(words, "to approve the payment in") ||
			strings.Contains(words, "approves the payment") {
			t.Errorf("told: %s", words)
		}
	}
}

// bankAsks makes every reading say that the bank asks, with its page, and counts them.
func (e *following) bankAsks(read *int) {
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != paymentPath {
			return false
		}
		*read++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"order":{"payment":{"status":"3ds_required","payload":{"url":"https://trust-rs.yandex.kz/web/payment?purchase_token=x"}}}}`))
		return true
	})
}

func TestAWaitingCheckReadsTheBankLinkOnceWhenNoneIsHeld(t *testing.T) {
	e := newFollowing(t)
	e.waiting(devyandex.Payment{Script: devyandex.NeverApproved}) // followed by another process
	read := 0
	e.bankAsks(&read)
	for range 2 {
		res, err := e.p.CheckPayment(ctx, person)
		must(t, err)
		if !strings.HasPrefix(res.VerifyURL, "https://trust-rs.yandex.kz/") {
			t.Fatalf("link %q", res.VerifyURL)
		}
	}
	if read != 1 {
		t.Fatalf("read %d times", read)
	}
}

// cancelledAndPaid leaves an order unknown, its cancel accepted and its payment then taken, with the
// tracking saying status.
func cancelledAndPaid(t *testing.T, status string) *following {
	t.Helper()
	e := newFollowing(t)
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved, Cancel: devyandex.CancelAcceptedPaid}),
		accounts.AttemptUnknown, paidCancelled)
	e.answer("/eats/v1/eats-orders-tracking/v1/tracking-for-desktop", 200,
		`{"tracked_order":{"order_nr":"`+e.only().OrderNr+`"},"analytics":{"order_status":"`+status+`"}}`)
	return e
}

func TestGiveUpThenPaidIsNotSettledAsPlacedOnThePaymentAlone(t *testing.T) {
	for name, c := range map[string]struct {
		status           string
		ordered, checked bool
		state            accounts.AttemptState
		outcome          string
	}{
		"not ordered, unchecked": {status: "created", state: accounts.AttemptUnknown, outcome: paidCancelled},
		"not ordered, checked":   {status: "created", checked: true, state: accounts.AttemptFailed, outcome: cancelledCharged},
		"tracking cancelled":     {status: "cancelled", state: accounts.AttemptFailed, outcome: cancelledCharged},
		"tracking delivered":     {status: "delivered", state: accounts.AttemptPlaced, outcome: "Yandex Eats shows it delivered"},
		"ordered, unchecked":     {status: "created", ordered: true, state: accounts.AttemptUnknown, outcome: paidCancelled},
		"the person finds it":    {status: "created", ordered: true, checked: true, state: accounts.AttemptPlaced, outcome: "settled as ordered"},
	} {
		t.Run(name, func(t *testing.T) {
			e := cancelledAndPaid(t, c.status)
			in := ctx
			if c.checked {
				in = WithPersonChecked(in)
			}
			res, err := e.p.Resolve(in, person, noodles, c.ordered, "seen")
			want(t, e.only(), c.state, c.outcome)
			switch c.state {
			case accounts.AttemptUnknown:
				refused(t, err, "cancel", "charged", "bank", "support")
			case accounts.AttemptFailed:
				must(t, err)
				if !slices.Contains(res.Notes, cancelledCharged) {
					t.Fatalf("notes %q", res.Notes)
				}
			default:
				must(t, err)
				if c.status != "delivered" && !slices.Contains(res.Notes, paidCancelled) {
					t.Fatalf("placed with no word of the cancel: %q", res.Notes)
				}
			}
		})
	}
}

// With the payment unreadable, only the tracking and the person are left to say what came of a cancel.
func TestAfterACancelAnUnreadablePaymentKeepsTheWarning(t *testing.T) {
	for name, c := range map[string]struct {
		status  string
		ordered bool
		checked bool
		state   accounts.AttemptState
		outcome string
	}{
		"not ordered, checked":          {status: "created", checked: true, state: accounts.AttemptFailed, outcome: cancelledCharged},
		"not ordered, unchecked":        {status: "created", state: accounts.AttemptUnknown, outcome: paidCancelled},
		"tracking cancelled":            {status: "cancelled", state: accounts.AttemptFailed, outcome: cancelledCharged},
		"ordered, tracking says little": {status: "created", ordered: true, state: accounts.AttemptUnknown, outcome: paidCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			e := cancelledAndPaid(t, c.status)
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case paymentPath:
					w.WriteHeader(http.StatusInternalServerError)
				case "/eats/v1/eats-orders-tracking/v1/tracking-for-desktop":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"tracked_order":{"order_nr":"` + e.only().OrderNr + `"},"analytics":{"order_status":"` + c.status + `"}}`))
				default:
					return false
				}
				return true
			})
			in := ctx
			if c.checked {
				in = WithPersonChecked(in)
			}
			_, err := e.p.Resolve(in, person, noodles, c.ordered, "seen")
			want(t, e.only(), c.state, c.outcome)
			if c.state == accounts.AttemptUnknown {
				refused(t, err, "cancel", "charged", "bank", "person_checked_app")
			} else {
				must(t, err)
			}
		})
	}
}

func TestAfterACancelNothingIsRecordedAsNotOrderedOnceTheCallHasEnded(t *testing.T) {
	e := cancelledAndPaid(t, "created")
	in, cancel := context.WithCancel(WithPersonChecked(ctx))
	defer cancel()
	e.before(paymentPath, func(*http.Request) { cancel() })
	if _, err := e.p.Resolve(in, person, noodles, false, "seen"); err == nil {
		t.Fatal("recorded")
	}
	want(t, e.only(), accounts.AttemptUnknown, paidCancelled)
}

// These words are on records already written, and what is done about an order turns on them.
func TestTheStoredOutcomesKeepTheirWords(t *testing.T) {
	for got, kept := range map[string]string{
		cancelAsked: "a cancel was sent and not answered, so the order may be cancelled and charged all the same: " +
			"look at the bank, and ask Yandex Eats' support",
		paidCancelled: "the order was cancelled and may have been charged all the same: look at the bank, and ask Yandex Eats' support",
		cancelRefused: "Yandex Eats refused to cancel the order",
		sentNoAnswer:  "the order was sent and no clear answer came back",
		foundSent:     "this order was found by its basket and total after the answer to ours was lost",
		foundUnsure: "an order with the same basket and total was found, and it cannot be told whether it was made here or " +
			"by hand, so it is not cancelled here: look in the Yandex Eats app",
		cancelledCharged: "it was cancelled and may have been charged all the same: look at the bank, and ask Yandex Eats' " +
			"support for the money back",
		notPaid:         "not paid",
		notPaidGiven:    "not paid, given up",
		shownPaid:       "Yandex Eats shows it paid",
		shownDelivered:  "Yandex Eats shows it delivered",
		cancelledSince:  "Yandex Eats shows it cancelled since it was placed",
		causeRefused:    "refused",
		causeUnapproved: "unapproved",
		causeCancelled:  "cancelled",
	} {
		if got != kept {
			t.Errorf("%q is stored as %q", got, kept)
		}
	}
}

// Such words may say that a cancel went out already.
func TestNoCancelIsSentForAnOutcomeThatIsNotKnown(t *testing.T) {
	e := newFollowing(t)
	e.waiting(devyandex.Payment{Script: devyandex.NeverApproved})
	e.edit(func(a *accounts.Attempt) { a.Outcome = "words of another version" })
	e.followAgain()
	want(t, e.only(), accounts.AttemptUnknown, "words of another version")
	if e.cancels() != 0 {
		t.Fatalf("%d cancels", e.cancels())
	}
}

func TestACheckTellsOfACancelThatWentOutWhileItReadTheBank(t *testing.T) {
	e := newFollowing(t)
	e.waiting(devyandex.Payment{Script: devyandex.NeverApproved}) // followed by another process
	e.before(paymentPath, func(*http.Request) {
		e.edit(func(a *accounts.Attempt) { a.Outcome = cancelAsked })
	})
	res, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	if !res.GivingUp || res.VerifyURL != "" {
		t.Fatalf("got %+v", res)
	}
}

func TestFollowForgetsTheBankPageOfAnOrderThatSomebodyElseEnded(t *testing.T) {
	e := newFollowing(t)
	var key string
	var held bool
	e.woke = func(int) {
		if key == "" && e.p.verifyURL(person, e.only().Key) != "" {
			key, held = e.only().Key, true
			must(t, e.store.Update(person, func(r *accounts.Record) error { r.Attempts = nil; return nil }))
		}
	}
	e.order(devyandex.Payment{Script: devyandex.NeverApproved})
	e.idle(e.f)
	if !held || e.p.verifyURL(person, key) != "" {
		t.Fatalf("held %v, still held %q", held, e.p.verifyURL(person, key))
	}
}

func TestFollowKeepsAnOutcomeItDoesNotKnowOnAnOrderLeftUnknown(t *testing.T) {
	e := newFollowing(t)
	const words = "words of another version"
	var once bool
	e.woke = func(int) {
		if !once {
			once = true
			e.edit(func(a *accounts.Attempt) { a.Outcome = words })
			e.failing(paymentPath, func() bool { return true })
		}
	}
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptUnknown, words)
}

func TestAnUnclearAnswerSaysToCheckAgainOnlyWhileTheOrderIsLookedFor(t *testing.T) {
	e := newEnv(t)
	e.unclear()
	for _, want := range []bool{true, false} {
		res, err := e.p.CheckPayment(ctx, person)
		must(t, err)
		if res.Status != StatusUnknown || slices.Contains(res.Notes, lookingNote) != want {
			t.Fatalf("result %+v, want the note %v", res, want)
		}
		e.advance(lookFor)
	}
}

func TestAnUnclearAnswerNamesTheOrderAndWhyItIsUnclear(t *testing.T) {
	e := newFollowing(t)
	e.woke = func(int) { e.dev.AgeOut(devyandex.SessionA) }
	a := e.settled(devyandex.Payment{Script: devyandex.NeverApproved})
	res, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	got := strings.Join(res.Notes, " ")
	for _, words := range []string{"order " + a.OrderNr, "sign-in ended", "resolve_order for this store"} {
		if res.Status != StatusUnknown || !strings.Contains(got, words) {
			t.Fatalf("%s: %q does not say %q", res.Status, got, words)
		}
	}
}

func TestALongRetryAfterDoesNotPutOffWhatIsDueOnAnUnpaidOrder(t *testing.T) {
	for name, c := range map[string]struct {
		// refusing is true of a reading that is answered 429, asking to wait 15 minutes.
		refusing func(e *following, refused int) bool
		state    accounts.AttemptState
	}{
		"the reading at the deadline": {func(e *following, refused int) bool { return refused == 0 && e.lapsed(time.Hour)() }, accounts.AttemptFailed},
		"the readings after a cancel": {func(e *following, _ int) bool { return e.cancels() > 0 }, accounts.AttemptUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFollowing(t)
			refused := 0
			e.on(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != paymentPath || !c.refusing(e, refused) {
					return false
				}
				refused++
				w.Header().Set("Retry-After", "900")
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			})
			a := e.settled(devyandex.Payment{Script: devyandex.NeverApproved})
			late := e.clock().Sub(a.Deadline)
			if a.State != c.state || e.cancels() != 1 || refused == 0 || late > pastFor+time.Minute {
				t.Fatalf("state %q, %d cancels, settled %v past the deadline", a.State, e.cancels(), late)
			}
		})
	}
}

func TestNobodyIsSaidToBeLookingForAnOrderOnceItsLoginIsGone(t *testing.T) {
	for name, gone := range map[string]func(*env){
		"another login is linked": func(e *env) { e.link(devyandex.SessionB) },
		"the account is unlinked": func(e *env) { must(e.t, e.sessions.Unlink(person)) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.unclear()
			gone(e)
			res, err := e.p.CheckPayment(ctx, person)
			must(t, err)
			if res.Status != StatusUnknown || slices.Contains(res.Notes, lookingNote) {
				t.Fatalf("result %+v", res)
			}
		})
	}
}

func TestAnOrderBeingGivenUpIsToldWithNoExpectedDelivery(t *testing.T) {
	for name, givenUp := range map[string]bool{"waiting for the bank": false, "being given up": true} {
		t.Run(name, func(t *testing.T) { expectedDeliveryToldUnlessGivenUp(t, givenUp) })
	}
}

func expectedDeliveryToldUnlessGivenUp(t *testing.T, givenUp bool) {
	e := newEnv(t)
	if givenUp {
		e.p.follow = func(string, string) { e.edit(func(a *accounts.Attempt) { a.Outcome = cancelAsked }) }
	}
	e.dev.SetPayment(devyandex.Payment{Script: devyandex.NeverApproved})
	res := e.placed(e.quoted())
	told := strings.Contains(strings.Join(res.Notes, " "), "expected delivery")
	if res.GivingUp != givenUp || told == givenUp {
		t.Errorf("given up %v: %+v", givenUp, res)
	}
}

// The bank was never answered and the person cancelled the order in the app: Yandex then says done.
func TestFollowDoesNotPlaceAnOrderCancelledBeforeItWasPaid(t *testing.T) {
	e := newFollowing(t)
	e.keepBasket()
	e.woke = func(n int) {
		if n == 3 {
			e.dev.CancelLastOrder()
		}
	}
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptFailed, cancelledCharged)
	if e.cancels() != 0 || !e.basketKept() {
		t.Fatalf("%d cancels, basket kept %v", e.cancels(), e.basketKept())
	}
	res, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	if res.Status != StatusNotOrdered || res.Paid {
		t.Fatalf("%+v", res)
	}
}

func TestGiveUpSaysWhyWhereThePaymentReadsDoneAfterTheCancel(t *testing.T) {
	for name, c := range map[string]struct {
		script       devyandex.Script
		says, reason string
	}{
		"refused": {devyandex.ErrorHeld, "refused the payment", "The bank declined the payment"},
		"late":    {devyandex.NeverApproved, "not approved within 15 minutes", cancelledCharged},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFollowing(t)
			want(t, e.settled(devyandex.Payment{Script: c.script, Cancel: devyandex.CancelAcceptedDone}), accounts.AttemptFailed, cancelledCharged)
			res := e.told(t)
			if notes := strings.Join(res.Notes, " "); res.Status != StatusNotOrdered || res.Reason != c.reason || !strings.Contains(notes, c.says) || !strings.Contains(notes, cancelledCharged) {
				t.Fatalf("%+v", res)
			}
		})
	}
}

func TestFollowFindsALostOrderThatIsPaidAlready(t *testing.T) {
	e := newFollowing(t)
	e.dev.LoseOrderAnswer(500, 0)
	want(t, e.settled(devyandex.Payment{Script: devyandex.PaidAtOnce}), accounts.AttemptPlaced, "")
}

// The same basket was ordered in the app before, and cancelled: Yandex may still give that order as the last.
func TestFollowTakesNoCancelledOrderForALostOne(t *testing.T) {
	e := newFollowing(t)
	q := e.quoted()
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != awaitingPath || e.posts() == 0 {
			return false
		}
		_, _ = io.WriteString(w, `{"order_nr":"261208-00000001","status":{"id":5,"title":"order.status.cancelled"},"awaiting_payment":false,
			"cart":{"id":"`+q.terms.Cart+`","decimal_total":"`+strconv.FormatInt(q.Total.Amount/100, 10)+`","place_slug":"`+noodles+`"}}`)
		return true
	})
	e.dev.LoseOrderAnswer(500, devyandex.NeverListed)
	e.placed(q)
	e.idle(e.f)
	if a := e.only(); a.State != accounts.AttemptUnknown || a.OrderNr != "" {
		t.Fatalf("%+v", a)
	}
	_, err := e.p.Prepare(ctx, person, noodles, false)
	refused(t, err, "may have gone through")
}
