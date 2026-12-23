package accounts

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

func TestBeginAttemptRefusesWhileAnOrderIsOpen(t *testing.T) {
	cases := map[string]struct {
		earlier Attempt
		want    error
	}{
		"sending at another store":   {Attempt{Key: "1", Store: "t", State: AttemptSending}, ErrOrderInFlight},
		"waiting at another store":   {Attempt{Key: "1", Store: "t", State: AttemptWaiting}, ErrOrderInFlight},
		"sending at the store":       {Attempt{Key: "1", Store: "s", State: AttemptSending}, ErrOrderInFlight},
		"unknown at the store":       {Attempt{Key: "1", Store: "s", State: AttemptUnknown}, ErrStoreUnsettled},
		"unknown at another store":   {Attempt{Key: "1", Store: "t", State: AttemptUnknown}, nil},
		"basket still to be emptied": {Attempt{Key: "1", Store: "s", State: AttemptPlaced, BasketPending: true}, ErrBasketOrdered},
		"basket ordered elsewhere":   {Attempt{Key: "1", Store: "t", BasketID: "b", State: AttemptPlaced, BasketPending: true}, ErrBasketOrdered},
		"another basket elsewhere":   {Attempt{Key: "1", Store: "t", BasketID: "c", State: AttemptPlaced, BasketPending: true}, nil},
		"ordered basket known gone":  {Attempt{Key: "1", Store: "s", BasketID: "b", State: AttemptPlaced}, nil},
		"failed at the store":        {Attempt{Key: "1", Store: "s", BasketID: "b", State: AttemptFailed}, nil},
		"to empty, by another login": {Attempt{Key: "1", Store: "s", Login: "x", State: AttemptPlaced, BasketPending: true}, nil},
		"to empty, by this login":    {Attempt{Key: "1", Store: "s", Login: "y", State: AttemptPlaced, BasketPending: true}, ErrBasketOrdered},
		"code already used":          {Attempt{Key: "k", Store: "t", State: AttemptFailed}, ErrCodeUsed},
	}
	for name, tc := range cases {
		rec := &Record{Attempts: []Attempt{tc.earlier}}
		err := BeginAttempt(rec, Attempt{Key: "k", Store: "s", BasketID: "b", Login: "y"})
		want := 1
		if tc.want == nil {
			want = 2
		}
		if !errors.Is(err, tc.want) || len(rec.Attempts) != want || tc.want == nil && rec.Attempts[1].State != AttemptSending {
			t.Errorf("%s: err = %v, attempts %+v", name, err, rec.Attempts)
		}
	}
}

func TestTwoOrdersAtOnceGiveOne(t *testing.T) {
	one, dir := newStore(t)
	two := New(one.v, dir, 50)
	for name, stores := range map[string][]*Store{"aa": {one, one}, "bb": {one, two}} {
		if err := one.Create(name, noon); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var begun atomic.Int32
		for i := range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				key := string(rune('a' + i))
				err := stores[i%2].Update(name, func(r *Record) error {
					return BeginAttempt(r, Attempt{Key: key, Store: key})
				})
				switch {
				case err == nil:
					begun.Add(1)
				case !errors.Is(err, ErrOrderInFlight):
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		if r, _ := one.Get(name); begun.Load() != 1 || len(r.Attempts) != 1 {
			t.Errorf("%s: %d begun, %d saved", name, begun.Load(), len(r.Attempts))
		}
	}
}

// with saves one attempt and gives the store to change it through.
func with(t *testing.T, a Attempt) *Store {
	t.Helper()
	s, _ := newStore(t)
	if err := s.Create("aa", noon); err != nil {
		t.Fatal(err)
	}
	if err := s.Update("aa", func(r *Record) error { r.State, r.Attempts = Linked, []Attempt{a}; return nil }); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestChangeAttemptNeedsTheExpectedStateAndNumber(t *testing.T) {
	s := with(t, Attempt{Key: "k", State: AttemptWaiting, OrderNr: "1-1"})
	place := func(a *Attempt) { a.State = AttemptPlaced }
	for name, c := range map[string]struct {
		key  string
		from AttemptState
		nr   string
	}{
		"stale state":  {"k", AttemptSending, "1-1"},
		"other number": {"k", AttemptWaiting, "2-2"},
		"no number":    {"k", AttemptWaiting, ""},
		"no such key":  {"z", AttemptWaiting, "1-1"},
	} {
		applied, err := s.ChangeAttempt("aa", c.key, c.from, c.nr, place)
		if r, _ := s.Get("aa"); applied || err != nil || r.Attempts[0].State != AttemptWaiting {
			t.Errorf("%s: applied=%v err=%v state %v", name, applied, err, r.Attempts[0].State)
		}
	}
	applied, err := s.ChangeAttempt("aa", "k", AttemptWaiting, "1-1", place)
	if r, _ := s.Get("aa"); !applied || err != nil || r.Attempts[0].State != AttemptPlaced {
		t.Fatalf("applied=%v err=%v %+v", applied, err, r.Attempts)
	}
}

func TestOnlyTheAllowedChangesOfStateAreMade(t *testing.T) {
	states := []AttemptState{AttemptSending, AttemptWaiting, AttemptPlaced, AttemptFailed, AttemptUnknown}
	allowed := map[string]bool{
		"sending waiting": true, "sending failed": true, "sending unknown": true,
		"waiting placed": true, "waiting failed": true, "waiting unknown": true,
		"unknown waiting": true, "unknown placed": true, "unknown failed": true,
	}
	for _, from := range states {
		for _, to := range states {
			if from == to {
				continue
			}
			s := with(t, Attempt{Key: "k", State: from})
			applied, err := s.ChangeAttempt("aa", "k", from, "", func(a *Attempt) {
				a.State = to
				if to == AttemptWaiting {
					a.OrderNr, a.Deadline = "1-1", noon.Add(15*time.Minute)
				}
			})
			want := allowed[string(from)+" "+string(to)]
			r, _ := s.Get("aa")
			if applied != want || want == errors.Is(err, ErrBadMove) || (r.Attempts[0].State == to) != want {
				t.Errorf("%s to %s: applied=%v err=%v", from, to, applied, err)
			}
		}
	}
}

func TestAChangeThatWouldLoseOrFakeAnOrderIsRefused(t *testing.T) {
	deadline := noon.Add(time.Minute)
	for name, c := range map[string]struct {
		a      Attempt
		change func(*Attempt)
	}{
		"waiting without a number":     {Attempt{State: AttemptSending}, func(a *Attempt) { a.State, a.Deadline = AttemptWaiting, deadline }},
		"waiting without a deadline":   {Attempt{State: AttemptSending}, func(a *Attempt) { a.State, a.OrderNr = AttemptWaiting, "1-1" }},
		"waiting again after a number": {Attempt{State: AttemptUnknown, OrderNr: "1-1"}, func(a *Attempt) { a.State, a.Deadline = AttemptWaiting, deadline }},
		"number replaced":              {Attempt{State: AttemptUnknown, OrderNr: "1-1"}, func(a *Attempt) { a.OrderNr = "2-2" }},
		"store changed":                {Attempt{State: AttemptUnknown, Store: "s"}, func(a *Attempt) { a.Store = "t" }},
	} {
		c.a.Key = "k"
		s := with(t, c.a)
		applied, err := s.ChangeAttempt("aa", "k", c.a.State, c.a.OrderNr, c.change)
		if r, _ := s.Get("aa"); applied || !errors.Is(err, ErrBadMove) || r.Attempts[0] != c.a {
			t.Errorf("%s: applied=%v err=%v %+v", name, applied, err, r.Attempts[0])
		}
	}
}

func TestAPlacedOrdersBasketCanStillBeMarkedGone(t *testing.T) {
	s := with(t, Attempt{Key: "k", State: AttemptPlaced, BasketPending: true})
	applied, err := s.ChangeAttempt("aa", "k", AttemptPlaced, "", func(a *Attempt) { a.BasketPending = false })
	if r, _ := s.Get("aa"); !applied || err != nil || r.Attempts[0].BasketPending {
		t.Fatalf("applied=%v err=%v", applied, err)
	}
}

func TestAnOrderNobodyCanFollowDoesNotWait(t *testing.T) {
	for name, c := range map[string]struct {
		state State
		login string
		want  AttemptState
	}{
		"the same login":  {Linked, "one", AttemptWaiting},
		"another login":   {Linked, "two", AttemptUnknown},
		"unlinked":        {NotLinked, "one", AttemptUnknown},
		"sign-in expired": {Expired, "one", AttemptUnknown},
	} {
		for _, from := range []AttemptState{AttemptSending, AttemptUnknown} {
			s := with(t, Attempt{Key: "k", State: from, Login: "one"})
			if err := s.Update("aa", func(r *Record) error { r.State, r.LoginKey = c.state, c.login; return nil }); err != nil {
				t.Fatal(err)
			}
			applied, err := s.ChangeAttempt("aa", "k", from, "", func(a *Attempt) {
				a.State, a.OrderNr, a.Deadline = AttemptWaiting, "1-1", noon
			})
			r, _ := s.Get("aa")
			if a := r.Attempts[0]; !applied || err != nil || a.State != c.want || a.OrderNr != "1-1" {
				t.Errorf("%s from %s: applied=%v err=%v %+v", name, from, applied, err, a)
			}
		}
	}
}

func TestOnlyTheOrderedBasketMatchesTheAttempt(t *testing.T) {
	line := func(item string, n int, picks ...yandex.Pick) yandex.CartLine {
		return yandex.CartLine{ItemID: item, Quantity: n, Picks: picks}
	}
	a, b := yandex.Pick{GroupID: "1", OptionID: "a", Count: 1}, yandex.Pick{GroupID: "2", OptionID: "b", Count: 1}
	ordered := []yandex.CartLine{line("x", 1, a, b), line("y", 2)}
	at := Attempt{BasketID: "c", Lines: LinesFingerprint(ordered)}
	for name, c := range map[string]struct {
		cart yandex.Cart
		want bool
	}{
		"as ordered":       {yandex.Cart{ID: "c", Lines: ordered}, true},
		"in another order": {yandex.Cart{ID: "c", Lines: []yandex.CartLine{line("y", 2), line("x", 1, b, a)}}, true},
		"another basket":   {yandex.Cart{ID: "d", Lines: ordered}, false},
		"another quantity": {yandex.Cart{ID: "c", Lines: []yandex.CartLine{ordered[0], line("y", 3)}}, false},
		"another item":     {yandex.Cart{ID: "c", Lines: []yandex.CartLine{ordered[0], line("z", 2)}}, false},
		"another choice":   {yandex.Cart{ID: "c", Lines: []yandex.CartLine{line("x", 1, a), ordered[1]}}, false},
		"a line added":     {yandex.Cart{ID: "c", Lines: append(slices.Clone(ordered), line("y", 2))}, false},
		"a line taken out": {yandex.Cart{ID: "c", Lines: ordered[:1]}, false},
	} {
		if got := at.Ordered(c.cart); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if (Attempt{BasketID: "c"}).Ordered(yandex.Cart{ID: "c"}) {
		t.Error("an attempt that records no lines matched a basket")
	}
}
