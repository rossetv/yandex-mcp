package order

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// told is what check_payment answers once the follower is done, read by a process that did not follow.
func (e *following) told(t *testing.T) Result {
	t.Helper()
	res, err := e.newProcess().CheckPayment(ctx, person)
	must(t, err)
	return res
}

func TestAnUnpaidOrderSaysWhyItWasNotPaid(t *testing.T) {
	for name, c := range map[string]struct {
		script       devyandex.Script
		says, reason string
	}{
		"refused":   {devyandex.ErrorHeld, "refused it, or it was not approved in time", "The bank declined the payment"},
		"late":      {devyandex.NeverApproved, "not approved within 15 minutes", ""},
		"cancelled": {devyandex.Cancelled, "cancelled in Yandex Eats", ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newFollowing(t)
			e.settled(devyandex.Payment{Script: c.script})
			res := e.told(t)
			notes := strings.Join(res.Notes, " ")
			if res.Status != StatusNotOrdered || !strings.Contains(notes, c.says) || res.Reason != c.reason {
				t.Fatalf("%s, reason %q, notes %q", res.Status, res.Reason, notes)
			}
			if advised := strings.Contains(notes, "check the card or choose another"); advised != (name == "refused") {
				t.Fatalf("notes %q", notes)
			}
		})
	}
}

// A record from before the cause was kept must not be told as any one of the causes.
func TestAGivenUpOrderWithNoCauseOnRecordClaimsNone(t *testing.T) {
	e := newFollowing(t)
	e.put(accounts.Attempt{Key: "old", Store: noodles, State: accounts.AttemptFailed, OrderNr: "1-2", Total: kzt(500),
		Outcome: notPaidGiven, StartedAt: noon, FinishedAt: noon})
	res := e.told(t)
	if res.Reason != notPaidGiven || !slices.Equal(res.Notes, []string{givenUpNote}) {
		t.Fatalf("%+v", res)
	}
}

func TestTheBankIsSaidToAskOnlyOnceYandexSaysSo(t *testing.T) {
	e := newEnv(t)
	e.dev.SetPayment(devyandex.Payment{Script: devyandex.BankApproval})
	placed := e.placed(e.quoted())
	said := strings.Join(placed.Notes, " ")
	if placed.BankAsked || strings.Contains(said, "bank is asking") || strings.Contains(said, "verification link") ||
		!strings.Contains(said, "still taking the payment") || !strings.Contains(said, "not to open Yandex Eats' checkout meanwhile") {
		t.Fatalf("before any reading: %+v", placed)
	}
	var res Result
	for range 3 { // pending, pending, then the bank
		var err error
		a := e.only()
		_, _, err = e.p.readPayment(ctx, person, a)
		must(t, err)
		res = e.p.fromAttempt(person, a)
	}
	said = strings.Join(res.Notes, " ")
	if !res.BankAsked || !strings.Contains(said, "bank is asking") || !strings.Contains(said, "verification link") {
		t.Fatalf("after the bank: %+v", res)
	}
}

func TestOnlyAReadingMakesAPlacedOrderPaid(t *testing.T) {
	e := newFollowing(t)
	e.settled(devyandex.Payment{Script: devyandex.PaidAtOnce})
	if res := e.told(t); !res.Paid {
		t.Fatalf("read as paid: %+v", res)
	}
	e.edit(func(a *accounts.Attempt) { a.Outcome = settledOrdered })
	if res := e.told(t); res.Paid {
		t.Fatalf("on the person's word: %+v", res)
	}
}

// A slow emptying must not leave the answer doubting a basket that is about to be gone.
func TestAPlacedAnswerWaitsForTheBasketToBeEmptied(t *testing.T) {
	for _, call := range []string{"place", "check"} {
		t.Run(call, func(t *testing.T) {
			e := newFollowing(t)
			e.keepBasket()
			e.p.PlaceWait, e.p.CheckWait, e.p.EmptyWait = time.Second, time.Second, 5*time.Second
			// Settled at once, and the basket emptied well after the answer would otherwise have gone.
			e.on(func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodDelete {
					time.Sleep(50 * time.Millisecond)
				}
				return false
			})
			e.dev.SetPayment(devyandex.Payment{Script: devyandex.PaidAtOnce})
			q := e.quoted()
			var res Result
			if call == "place" {
				res = e.placed(q)
				if res.JustSettled {
					t.Fatal("place is not a check")
				}
			} else {
				follow := e.p.follow
				e.p.follow, e.p.PlaceWait = nil, time.Millisecond
				e.placed(q)
				e.p.follow = follow
				a := e.only()
				e.on(func(_ http.ResponseWriter, r *http.Request) bool {
					if r.Method == http.MethodDelete {
						time.Sleep(50 * time.Millisecond)
					}
					return false
				})
				go func() {
					time.Sleep(30 * time.Millisecond)
					e.p.Follow(person, a.Key)
				}()
				var err error
				res, err = e.p.CheckPayment(ctx, person)
				must(t, err)
				if !res.JustSettled {
					t.Fatalf("the check saw it settle: %+v", res)
				}
			}
			if res.Status != StatusPlaced || res.BasketLeft {
				t.Fatalf("%+v", res)
			}
		})
	}
}

func TestFailedReadingsAreAskedForLessAndLessOften(t *testing.T) {
	e := newFollowing(t)
	broken := 8
	e.failing(paymentPath, func() bool { broken--; return broken >= 0 })
	want(t, e.settled(devyandex.Payment{Script: devyandex.BankApproval}), accounts.AttemptPlaced, "")
	s := time.Second
	if got, slow := e.waits[:9], []time.Duration{6 * s, 12 * s, 24 * s, 48 * s, 60 * s, 60 * s, 60 * s, 60 * s, 3 * s}; !slices.Equal(got, slow) {
		t.Fatalf("waited %v", got)
	}
}

// The payment is still read during a robot check, so only the growing wait spares Yandex.
func TestARobotCheckIsMetWithFewReadings(t *testing.T) {
	e := newFollowing(t)
	readings := 0
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != paymentPath || !e.clock().Before(noon.Add(30*time.Second)) {
			return false
		}
		readings++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"type":"captcha"}`))
		return true
	})
	want(t, e.settled(devyandex.Payment{Script: devyandex.PaidAtOnce}), accounts.AttemptPlaced, "")
	if readings != 3 { // at once, then 6 s and 18 s in
		t.Fatalf("%d readings in 30 s", readings)
	}
}

func TestFailedReadingsDoNotSleepPastTheDeadline(t *testing.T) {
	e := newFollowing(t)
	var cancelledAt time.Time
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancelledAt = e.clock()
		}
		if r.URL.Path == paymentPath && e.clock().Before(noon.Add(payWithin-time.Second)) {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		return false
	})
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptFailed, notPaidGiven)
	if cancelledAt != noon.Add(payWithin) {
		t.Fatalf("cancelled %v after the order", cancelledAt.Sub(noon))
	}
}

func TestAFailingLookIsMadeLessAndLessOften(t *testing.T) {
	e := newFollowing(t)
	e.lost(devyandex.Payment{Script: devyandex.BankApproval}, sentNoAnswer)
	e.failing(awaitingPath, func() bool { return true })
	e.followAgain()
	s := time.Second
	if got, slow := e.waits[:4], []time.Duration{20 * s, 40 * s, 60 * s, 60 * s}; !slices.Equal(got, slow) {
		t.Fatalf("waited %v", got)
	}
}

// updating runs first before each write of the record.
type updating struct {
	AttemptStore
	first func()
}

func (u updating) Update(id string, fn func(*accounts.Record) error) error {
	u.first()
	return u.AttemptStore.Update(id, fn)
}

// A robot check can come between the pricing of an order and its sending.
func TestAnOrderHeldBackBeforeItLeftIsNotOrdered(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	// Recording the attempt is the last thing before the order goes out.
	e.p.Attempts = updating{AttemptStore: e.store, first: func() {
		e.answer(addressesPath, http.StatusOK, `{"type":"captcha"}`)
		if _, err := e.sessions.Addresses(ctx, person); !errors.Is(err, yandex.ErrCaptcha) {
			t.Errorf("no robot check: %v", err)
		}
	}}
	res := e.placed(q)
	if res.Status != StatusNotOrdered || e.posts() != 0 || !strings.Contains(res.Reason, "never left") {
		t.Fatalf("%d sent, %+v", e.posts(), res)
	}
}

func TestARefusedServerIsNotToldAsASignInNotAccepted(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.answer(ordersPath, http.StatusForbidden, `{}`)
	res := e.placed(q)
	if res.Status != StatusNotOrdered || res.Reason != "Yandex Eats refused this server for the order" {
		t.Fatalf("%+v", res)
	}
}

// tooMany answers path with a 429, naming after as the seconds to wait when it is not empty.
func (e *following) tooMany(path, after string, while func() bool) {
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != path || !while() {
			return false
		}
		if after != "" {
			w.Header().Set("Retry-After", after)
		}
		w.WriteHeader(http.StatusTooManyRequests)
		return true
	})
}

func TestTheNextReadingWaitsAsLongAsA429Asks(t *testing.T) {
	for name, c := range map[string]struct {
		after string
		wait  time.Duration
	}{
		"asked":     {"120", 2 * time.Minute},
		"not asked": {"", 6 * time.Second},
	} {
		t.Run("payment, "+name, func(t *testing.T) {
			e := newFollowing(t)
			limited := 1
			e.tooMany(paymentPath, c.after, func() bool { limited--; return limited >= 0 })
			want(t, e.settled(devyandex.Payment{Script: devyandex.PaidAtOnce}), accounts.AttemptPlaced, "")
			if e.waits[0] != c.wait {
				t.Fatalf("waited %v", e.waits)
			}
		})
	}
	t.Run("the look for an order", func(t *testing.T) {
		e := newFollowing(t)
		e.lost(devyandex.Payment{Script: devyandex.BankApproval}, sentNoAnswer)
		e.tooMany(awaitingPath, "120", func() bool { return true })
		e.followAgain()
		if e.waits[0] != 2*time.Minute {
			t.Fatalf("waited %v", e.waits)
		}
	})
}

func TestALongRetryAfterDoesNotPutOffTheReadingAtTheDeadline(t *testing.T) {
	e := newFollowing(t)
	var cancelledAt time.Time
	// Late enough that the wait asked for ends well after the deadline.
	e.tooMany(paymentPath, "900", func() bool {
		since := e.clock().Sub(noon)
		return since >= 10*time.Minute && since < payWithin-time.Second
	})
	limit := e.intercept
	e.on(func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancelledAt = e.clock()
		}
		return limit(w, r)
	})
	want(t, e.settled(devyandex.Payment{Script: devyandex.NeverApproved}), accounts.AttemptFailed, notPaidGiven)
	if cancelledAt != noon.Add(payWithin) {
		t.Fatalf("cancelled %v after the order", cancelledAt.Sub(noon))
	}
}

func TestALongRetryAfterStillLeavesALastLook(t *testing.T) {
	e := newFollowing(t)
	e.lost(devyandex.Payment{Script: devyandex.BankApproval}, sentNoAnswer)
	e.tooMany(awaitingPath, "900", func() bool { return true })
	e.followAgain()
	if e.waits[0] != lookFor-minPace {
		t.Fatalf("waited %v", e.waits)
	}
}

func TestNoVerificationLinkIsOfferedWhereThereIsNone(t *testing.T) {
	if got := waitingNote(true, ""); strings.Contains(got, "verification link") {
		t.Fatal(got)
	}
}

func TestTheBanksPageIsGivenAtOnce(t *testing.T) {
	got := waitingNote(true, "https://trust-rs.yandex.kz/x")
	link, approve := strings.Index(got, "Give them the verification link now"), strings.Index(got, "Tell the person to approve")
	if link < 0 || approve < link {
		t.Fatal(got)
	}
}
