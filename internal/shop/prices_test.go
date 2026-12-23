package shop

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

func (e *env) bill(t *testing.T, slug string) Bill {
	t.Helper()
	bills, err := View(context.Background(), e.s, person, at, slug)
	if err != nil || len(bills) != 1 {
		t.Fatal(bills, err)
	}
	return bills[0]
}

// priceWords are the warnings of a bill that speak of a price.
func priceWords(b Bill) []string {
	var out []string
	for _, c := range b.Checks {
		for _, w := range c.Warnings {
			if strings.Contains(w, "cost") || strings.Contains(w, "price") {
				out = append(out, w)
			}
		}
	}
	return out
}

func TestADishRepricedSinceItWasFirstSeenIsSaid(t *testing.T) {
	e := newEnv(t)
	id := e.update(t, noodles, Line{ItemID: bowl, Options: pNori}).Outcomes[0].Line
	before := e.bill(t, noodles)
	if got := priceWords(before); len(got) != 0 {
		t.Fatal("warned of a price nobody changed:", got)
	}
	e.dev.SetPrice(noodles, bowl, 9000)
	after := e.bill(t, noodles)
	was, now := moneyText(before.Lines[0].UnitPrice), moneyText(after.Lines[0].UnitPrice)
	got := priceWords(after)
	if was == now || len(got) != 2 || !strings.Contains(got[0], "was "+was) || !strings.Contains(got[0], "is "+now) {
		t.Fatalf("was %s, is %s: %q", was, now, got)
	}
	if !strings.Contains(got[1], "Yandex reports updated prices") {
		t.Error("Yandex's own word is not passed on:", got)
	}
	e.update(t, noodles, Line{Line: id, Quantity: n(2)})
	if again := priceWords(e.bill(t, noodles)); len(again) == 0 || again[0] != got[0] {
		t.Errorf("after a change of quantity %q, want %q", again, got[0])
	}
	// Other choices are another price, which nobody has seen before.
	e.update(t, noodles, Line{Line: id, Options: pSoy})
	if got := priceWords(e.bill(t, noodles)); len(got) != 0 {
		t.Error("the old choices' price is held against the new ones:", got)
	}
}

func TestARepricedShopProductIsToldOnceAndTheRightWayRound(t *testing.T) {
	for name, c := range map[string]struct {
		addedFirst bool
		want       func(old, now string) string
	}{
		"repriced before it was added": {false, func(old, now string) string {
			return fmt.Sprintf("cost %s when it was searched and costs %s in the basket now", old, now)
		}},
		"repriced after it was added": {true, func(old, now string) string {
			return fmt.Sprintf("was %s and is %s now", old, now)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			var old yandex.Money
			var shown []yandex.Item
			err := e.s.WithSession(context.Background(), person, func(ctx context.Context, token string) error {
				_, items, err := e.s.Client().SearchStore(ctx, token, grocer, "milk", at)
				shown = items
				if i := slices.IndexFunc(items, func(it yandex.Item) bool { return it.ID == milk }); i >= 0 {
					old = items[i].Price
				}
				return err
			})
			// As a search answered to the person does, which is what a bill's check goes by.
			e.s.Client().RememberShown(grocer, shown, true)
			if err != nil || old.Amount == 0 {
				t.Fatal(old, err)
			}
			reprice := func() { e.dev.SetPrice(grocer, milk, 9000) }
			if !c.addedFirst {
				reprice()
			}
			e.update(t, grocer, Line{ItemID: milk})
			if c.addedFirst {
				reprice()
			}
			b := e.bill(t, grocer)
			want := c.want(moneyText(old), moneyText(b.Lines[0].UnitPrice))
			got := slices.DeleteFunc(priceWords(b), func(w string) bool { return strings.Contains(w, "Yandex reports") })
			if len(got) != 1 || !strings.Contains(got[0], want) {
				t.Errorf("%q, want one saying %q", got, want)
			}
		})
	}
}

func TestOnlySoManyPricesAreRemembered(t *testing.T) {
	m := &priceMemory{}
	at := func(i int) priceKey { return priceKey{line: fmt.Sprint(i)} }
	kzt := func(v int64) yandex.Money { return yandex.Money{Amount: v, Currency: "KZT"} }
	for i := range maxPrices + 1 {
		m.first(at(i), "g", kzt(1))
	}
	// The oldest was dropped, so it starts afresh; the next oldest is still held.
	if got := m.first(at(1), "g", kzt(2)); got != kzt(1) {
		t.Error("a price still in bounds is forgotten:", got)
	}
	if got := m.first(at(0), "g", kzt(2)); got != kzt(2) || len(m.seen) != maxPrices {
		t.Error(got, len(m.seen))
	}
}

func TestTheStoresMinimumIsHeldAgainstTheGoodsAlone(t *testing.T) {
	t.Parallel()
	kzt := func(n int64) yandex.Money { return yandex.Money{Amount: n, Currency: "KZT"} }
	for name, tc := range map[string]struct {
		minimum, total, goods int64
		want                  bool
	}{
		"the charges do not count": {minimum: 200000, total: 300000, goods: 150000, want: true},
		"reached":                  {minimum: 200000, total: 300000, goods: 200000},
		"not known":                {total: 300000, goods: 100},
	} {
		b := Bill{Cart: yandex.Cart{MinOrder: kzt(tc.minimum), Total: kzt(tc.total), Lines: []yandex.CartLine{{Total: kzt(tc.goods)}}}}
		if got := b.BelowMinimum(); (got != "") != tc.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestAPriceThatMovedIsSaidByTheChangeOfChoicesThatFollows(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.update(t, noodles, Line{ItemID: bowl, Options: pNori}).Outcomes[0].Line
	e.dev.SetPrice(noodles, bowl, 9000)
	out := e.update(t, noodles, Line{Line: id, Options: pSoy})
	if got := priceWords(*out.Bill); len(got) == 0 || !strings.Contains(got[0], "changed since it was first seen") {
		t.Errorf("%q", got)
	}
}
