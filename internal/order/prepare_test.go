package order

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

func TestPreparePricesBothSpeedsAndOrdersNothing(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	if q.Code == "" || q.Offer.Speed != yandex.SpeedStandard || q.Total != q.Offer.Total || q.Offer.CardLabel == "" ||
		q.Other == nil || q.Other.Speed != yandex.SpeedPriority || q.Other.Total.Amount != q.Total.Amount+40000 || q.StoreName == "" {
		t.Fatalf("quote: %+v", q)
	}
	faster, err := e.p.Prepare(ctx, person, noodles, true)
	must(t, err)
	if faster.Offer.Speed != yandex.SpeedPriority || faster.Total != q.Other.Total || faster.Other.Total != q.Total {
		t.Fatalf("faster: %+v", faster.Offer)
	}
	if e.posts() != 0 || len(e.attempts()) != 0 {
		t.Fatal("preparing ordered")
	}
}

// The points offer is the cheaper one, so taking it shows in the total.
func TestAPointsOfferIsNeverTaken(t *testing.T) {
	for name, normalFirst := range map[string]bool{"listed first": false, "listed after": true} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.dev.SetCheckout(devyandex.Checkout{NormalFirst: normalFirst})
			q := e.quoted()
			e.dev.SetCheckout(devyandex.Checkout{NormalFirst: normalFirst, NoPoints: true})
			plain, err := e.p.Prepare(ctx, person, noodles, false)
			must(t, err)
			if q.Total != plain.Total || q.Offer.Hold != plain.Offer.Hold {
				t.Errorf("%v, without points %v", q.Total, plain.Total)
			}
		})
	}
}

func TestPrepareShowsWhatHasToBeAccepted(t *testing.T) {
	e := newEnv(t)
	e.dev.SetCheckout(devyandex.Checkout{Agreement: true})
	e.add(noodles, "1007", 3)
	q, err := e.p.Prepare(ctx, person, noodles, false)
	must(t, err)
	got := strings.Join(q.Acknowledgments, "|")
	if !strings.Contains(got, "made-up terms of sale") || !strings.Contains(got, "age-restricted") {
		t.Fatalf("acknowledgments: %q", q.Acknowledgments)
	}
}

func TestPrepareRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(*env)
		says    string
	}{
		"ordering off": {func(e *env) { e.settings(func(s *accounts.Settings) { s.Ordering = false }) }, "turned off"},
		"no limit":     {func(e *env) { e.settings(func(s *accounts.Settings) { s.Limit = nil }) }, "no spending limit"},
		"above limit": {func(e *env) {
			l := kzt(1)
			e.settings(func(s *accounts.Settings) { s.Limit = &l })
		}, "above the spending limit"},
		"limit in another currency": {func(e *env) {
			l := yandex.Money{Amount: 1, Currency: "EUR"}
			e.settings(func(s *accounts.Settings) { s.Limit = &l })
		}, "limit is in EUR"},
		"no address chosen among several": {func(e *env) { e.settings(func(s *accounts.Settings) { s.AddressID = "" }) }, "several are saved and none is chosen"},
		"two cards and none chosen":       {func(e *env) { e.dev.SetCards(devyandex.SessionA, 2) }, "several saved cards"},
		"no card":                         {func(e *env) { e.dev.SetCards(devyandex.SessionA, 0) }, "card"},
		"sold out":                        {func(e *env) { e.dev.SellOut(noodles, tea) }, "item 1001"},
		"store closed":                    {func(e *env) { e.dev.CloseStore(noodles) }, "does not take this basket"},
		"not now":                         {func(e *env) { e.dev.SetCheckout(devyandex.Checkout{NotNow: true}) }, "no order for delivery now"},
		"promo code":                      {func(e *env) { e.dev.SetCheckout(devyandex.Checkout{PromoCode: true}) }, "promo code"},
		"another login": {func(e *env) {
			e.on(func(_ http.ResponseWriter, r *http.Request) bool {
				r.Header.Set("Cookie", strings.ReplaceAll(r.Header.Get("Cookie"), devyandex.SessionA, devyandex.SessionB))
				return false
			})
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.add(noodles, tea, 5)
			c.arrange(e)
			_, err := e.p.Prepare(ctx, person, noodles, false)
			if c.says == "" {
				if err == nil {
					t.Fatal("prepared under another login")
				}
				return
			}
			refused(t, err, "not prepared", c.says)
			if e.p.Preparer.Quotes.Len() != 0 {
				t.Fatal("a code was kept")
			}
		})
	}
}

func TestABasketUnderTheMinimumIsToldTheAmountMissing(t *testing.T) {
	e := newEnv(t)
	e.add(noodles, tea, 1)
	_, err := e.p.Prepare(ctx, person, noodles, false)
	refused(t, err, "not prepared", "this store's minimum is "+moneyText(kzt(2000)), "more is needed")
	var r *Refusal
	if !errors.As(err, &r) || !strings.Contains(r.Quoted, "more") || !strings.Contains(r.Advice, "ask what they want to add") || e.p.Preparer.Quotes.Len() != 0 {
		t.Fatalf("%+v, %d codes", r, e.p.Preparer.Quotes.Len())
	}
}

// Which sum Yandex counts towards the minimum is not known, so only its violation refuses.
func TestABasketUnderTheMinimumThatYandexDoesNotObjectToIsPrepared(t *testing.T) {
	e := newEnv(t)
	e.add(noodles, tea, 1)
	e.rewrite("/eats/v1/cart/v2/full-carts", func(body string) string {
		return strings.Replace(body, `"violated_constraints"`, `"ignored"`, 1)
	})
	_, err := e.p.Prepare(ctx, person, noodles, false)
	must(t, err)
}

func TestTheLimitCountsWhatTheBankIsToHold(t *testing.T) {
	e := newEnv(t)
	q := e.quoted()
	e.dev.SetCheckout(devyandex.Checkout{HoldExtra: 1})
	e.settings(func(s *accounts.Settings) { s.Limit = &q.Total })
	_, err := e.p.Prepare(ctx, person, noodles, false)
	refused(t, err, moneyText(q.Total), "to hold", "above the spending limit")
}

func TestPrepareRefusesAnEmptyBasketAndGoodsThatNeedADocument(t *testing.T) {
	e := newEnv(t)
	_, err := e.p.Prepare(ctx, person, noodles, false)
	refused(t, err, noBasket)
	e.add(grocer, "00000000-0000-4000-8000-000000005008", 1)
	_, err = e.p.Prepare(ctx, person, grocer, false)
	refused(t, err, "document")
}

func TestPrepareRefusesWhileAnEarlierOrderIsOpen(t *testing.T) {
	for name, c := range map[string]struct {
		a    accounts.Attempt
		says string
	}{
		"sending elsewhere":     {accounts.Attempt{Key: "k", Store: grocer, State: accounts.AttemptSending}, "still being sent"},
		"waiting elsewhere":     {accounts.Attempt{Key: "k", Store: grocer, State: accounts.AttemptWaiting, OrderNr: "1-1"}, "is not yet paid"},
		"unknown here":          {accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptUnknown}, "may have gone through"},
		"unknown elsewhere":     {accounts.Attempt{Key: "k", Store: grocer, State: accounts.AttemptUnknown}, ""},
		"not ordered, anywhere": {accounts.Attempt{Key: "k", Store: noodles, State: accounts.AttemptFailed}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.add(noodles, tea, 5)
			e.put(c.a)
			_, err := e.p.Prepare(ctx, person, noodles, false)
			if c.says == "" {
				must(t, err)
				return
			}
			refused(t, err, c.says)
		})
	}
}

func TestPrepareChecksEachLineAgainstTodaysMenu(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*env)
		says   string
	}{
		"a choice sold out":  {func(e *env) { e.dev.SellOutOption(noodles, bowl, 1311) }, "item 1003"},
		"the menu not there": {func(e *env) { e.answer("/api/v2/menu/retrieve/"+noodles, 500, ``) }, "could not be read"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.add(noodles, bowl, 1, soy)
			e.add(noodles, tea, 5)
			c.change(e)
			_, err := e.p.Prepare(ctx, person, noodles, false)
			refused(t, err, c.says)
		})
	}
}

func TestPrepareRefusesACheckoutWithNoPhone(t *testing.T) {
	e := newEnv(t)
	e.add(noodles, tea, 5)
	e.rewrite(checkoutPath, func(body string) string { return strings.ReplaceAll(body, `"phone":"`, `"phone":"","was":"`) })
	_, err := e.p.Prepare(ctx, person, noodles, false)
	refused(t, err, "phone", "Yandex Eats")
}

// Without an id, another dish at the same price would pass for the one agreed to.
func TestPrepareRefusesALineWithNoItemID(t *testing.T) {
	e := newEnv(t)
	e.add(grocer, "00000000-0000-4000-8000-000000005001", 3)
	e.rewrite("/eats/v1/cart/v2/full-carts", func(body string) string { return strings.ReplaceAll(body, `"public_id"`, `"was"`) })
	_, err := e.p.Prepare(ctx, person, grocer, false)
	refused(t, err, "no usable id", "basket line")
}

func TestEachTermThatChangesIsNamed(t *testing.T) {
	for want, change := range map[string]func(*yandex.Cart, *yandex.Offer){
		"the phone number":     func(_ *yandex.Cart, o *yandex.Offer) { o.Phone = "+70000000001" },
		"the delivery options": func(_ *yandex.Cart, o *yandex.Offer) { o.LeaveAtDoorVisible = true },
		"the delivery speed":   func(_ *yandex.Cart, o *yandex.Offer) { o.Speed = yandex.SpeedPriority },
		// The sum stays, so that only the lines' own prices tell.
		"a line's price": func(c *yandex.Cart, _ *yandex.Offer) { c.Lines[0].Total, c.Lines[1].Total = kzt(2), kzt(8) },
	} {
		cart := func() yandex.Cart {
			return yandex.Cart{ID: "c", Lines: []yandex.CartLine{{Total: kzt(3)}, {Total: kzt(7)}}}
		}
		offer := yandex.Offer{Phone: "+70000000000", Speed: yandex.SpeedStandard}
		before := termsOf(cart(), offer, yandex.Address{})
		now := cart()
		change(&now, &offer)
		if got := before.changes(termsOf(now, offer, yandex.Address{})); len(got) != 1 || got[0] != want {
			t.Errorf("%s: %q", want, got)
		}
	}
}

func TestTheOverLimitRefusalForbidsPickingAnAmount(t *testing.T) {
	e := newEnv(t)
	e.add(noodles, tea, 5)
	limit := kzt(1)
	e.settings(func(s *accounts.Settings) { s.Limit = &limit })
	_, err := e.p.Prepare(ctx, person, noodles, false)
	ref, ok := IsRefusal(err)
	if !ok || !strings.Contains(ref.Reason, "above the spending limit") || !strings.Contains(ref.Advice, "never pick or suggest an amount") {
		t.Fatalf("%v", err)
	}
}

func TestAnOrdersStartIsGivenInTheStoresTime(t *testing.T) {
	e := newEnvAt(t, "eda.yandex.kz")
	e.placed(e.quoted())
	res, err := e.p.CheckPayment(ctx, person)
	must(t, err)
	if _, east := res.Started.Zone(); !res.Started.Equal(noon) || east != 5*60*60 {
		t.Fatalf("started %v", res.Started)
	}
}

func TestARefusalKeepsWhatYandexWroteApartFromItsOwnWords(t *testing.T) {
	const words = "made-up words of a store"
	e := newEnv(t)
	e.add(noodles, tea, 5)
	e.rewrite("/eats/v1/cart/v2/full-carts", func(body string) string {
		return strings.Replace(body, `"violated_constraints":[]`, `"violated_constraints":[{"type":"x","violation_message":"`+words+`"}]`, 1)
	})
	_, err := e.p.Prepare(ctx, person, noodles, false)
	ref, ok := IsRefusal(err)
	if !ok || ref.Quoted != words || strings.Contains(err.Error(), words) {
		t.Fatalf("%v", err)
	}
}

func TestAStoresNameInTheHistoryIsQuotedApart(t *testing.T) {
	e := newEnv(t)
	e.lost()
	e.shows("1-1", "made-up words of a store", "1000.00", "", noodles)
	_, err := e.p.Resolve(WithPersonChecked(ctx), person, noodles, false, "seen")
	ref, ok := IsRefusal(err)
	if !ok || !strings.Contains(ref.Quoted, "made-up words") || strings.Contains(err.Error(), "made-up words") {
		t.Fatalf("%v", err)
	}
}

func TestAnAgreementTooLongToShowIsSaidToBeCutAndHeldToItsEnd(t *testing.T) {
	e := newEnv(t)
	e.dev.SetCheckout(devyandex.Checkout{Agreement: true})
	ending := func(end string) {
		e.rewrite(checkoutPath, func(s string) string {
			return strings.ReplaceAll(s, "made-up terms of sale", strings.Repeat("terms ", 100)+end)
		})
	}
	ending("first")
	q := e.quoted()
	if got := strings.Join(q.Acknowledgments, "|"); !strings.Contains(got, cutNote) {
		t.Fatalf("acknowledgments: %q", got)
	}
	ending("second")
	if _, err := e.place(q); !errors.Is(err, ErrChanged) || e.posts() != 0 {
		t.Fatalf("placed %d times, error %v", e.posts(), err)
	}
}

func TestPrepareSaysWhetherAnAddressIsGoneOrNoneIsSaved(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(*env)
		says    string
	}{
		"the chosen one is gone": {func(e *env) {
			e.settings(func(s *accounts.Settings) { s.AddressID = "gone" })
		}, "no longer in Yandex Eats"},
		"none is saved": {func(e *env) { e.answer(addressesPath, 200, `[]`) }, "no delivery address is saved"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			c.arrange(e)
			_, err := e.p.Prepare(ctx, person, noodles, false)
			refused(t, err, c.says)
		})
	}
}

func TestPrepareDoesNotAskForMoreAtAStoreThatIsClosedToo(t *testing.T) {
	// Which sum Yandex counts is not known: it can say only that the store is closed of goods that look short.
	minimum := regexp.MustCompile(`\{"title":"Minimum order"[^}]*\},|"sum_to_min_order":\d+,`)
	for name, counted := range map[string]bool{"Yandex says both": true, "Yandex says only closed": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.add(noodles, tea, 1)
			e.dev.CloseStore(noodles)
			if !counted {
				e.on(func(w http.ResponseWriter, r *http.Request) bool {
					rec := httptest.NewRecorder()
					e.dev.ServeHTTP(rec, r)
					w.WriteHeader(rec.Code)
					_, _ = w.Write(minimum.ReplaceAll(rec.Body.Bytes(), nil))
					return true
				})
			}
			_, err := e.p.Prepare(ctx, person, noodles, false)
			refused(t, err, "does not take this basket")
		})
	}
}
