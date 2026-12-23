//go:build unported

package order

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

var noon = time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)

func eur(a int64) wolt.Money { return wolt.Money{Amount: a, Currency: "EUR"} }

type fake struct {
	set     accounts.Settings
	baskets []wolt.Basket
	addrs   []wolt.Address
	cards   []wolt.Card
	info    wolt.VenueInfo
	bill    shop.Bill
	// item shapes what the bill says of each of its items.
	item func(*wolt.Item)
}

func (f *fake) WithSession(ctx context.Context, _ string, fn func(context.Context, string) error) error {
	return fn(ctx, "tok")
}
func (f *fake) Settings(context.Context, string) (accounts.Settings, error) { return f.set, nil }
func (f *fake) Baskets(context.Context, string) ([]wolt.Basket, error)      { return f.baskets, nil }
func (f *fake) DeliveryInfo(context.Context, string) ([]wolt.Address, error) {
	return f.addrs, nil
}
func (f *fake) VenueDynamic(context.Context, string, string, float64, float64) (wolt.VenueInfo, error) {
	return f.info, nil
}
func (f *fake) PaymentMethods(context.Context, string, string, string) ([]wolt.Card, error) {
	return f.cards, nil
}
func (f *fake) items(ids []string) []wolt.Item {
	var out []wolt.Item
	for _, id := range ids {
		it := wolt.Item{ID: id, Name: id, Price: eur(900)}
		if f.item != nil {
			f.item(&it)
		}
		out = append(out, it)
	}
	return out
}
func (f *fake) Quote(_ context.Context, _ string, b wolt.Basket, _ wolt.Address) (shop.Bill, error) {
	f.bill.Basket = b
	ids := make([]string, len(b.Items))
	for i, l := range b.Items {
		ids[i] = l.ID
	}
	f.bill.Items = f.items(ids)
	return f.bill, nil
}

// byWeight makes an item one that the store sells by weight, chosen as input says.
func byWeight(input string) func(*wolt.Item) {
	return func(it *wolt.Item) {
		perKg := eur(1800)
		it.ByWeight, it.WeightInput, it.GramsPerStep, it.PricePerKg = true, input, 100, &perKg
	}
}

// weigh makes the basket's line one of an item sold by weight.
func (f *fake) weigh(input string, w wolt.WeightedInfo) {
	f.item, f.baskets[0].Items[0].Weighted = byWeight(input), &w
}

var venue = shop.Venue{ID: "v1", Slug: "shop", Currency: "EUR"}

// happy is a world where an order can be prepared, with a 10.00 total and a 10.00 limit.
func happy() *fake {
	lim := eur(1000)
	return &fake{
		set:     accounts.Settings{Ordering: true, Limit: &lim, AddressID: "a1", CardID: "c1"},
		baskets: []wolt.Basket{{ID: "b00000000000000000000001", VenueID: "v1", Slug: "shop", Currency: "EUR", Items: []wolt.BasketItem{{ID: "i1", Name: "Milk", Count: 1, Price: 900, Available: true}}}},
		addrs:   []wolt.Address{{ID: "a1", Name: "Home"}},
		cards:   []wolt.Card{{ID: "c1", Scheme: "visa", Last4: "1234", Enabled: true}},
		info:    wolt.VenueInfo{Open: true, EstimateMinutes: 30},
		bill: shop.Bill{Priced: true, Checkout: wolt.Checkout{
			Rows:  []wolt.Row{{Label: "Delivery", Amount: eur(100)}},
			Total: eur(1000), Payable: eur(1000), Currency: "EUR",
			Toasts: []wolt.Toast{{Text: "Order must be received in person"}},
		}},
	}
}

func prep(f *fake) (*Placer, *Quotes) {
	qs := &Quotes{Now: func() time.Time { return noon }}
	return &Placer{Preparer: &Preparer{Accounts: f, Wolt: f, Shop: f, Quotes: qs}, Attempts: &memAccounts{}}, qs
}

func TestPrepareGivesTheQuote(t *testing.T) {
	p, qs := prep(happy())
	q, err := p.Prepare(context.Background(), "acc", venue)
	if err != nil {
		t.Fatal(err)
	}
	if q.Code == "" || q.Total != eur(1000) || q.CardLabel != "Visa ·· 1234" || q.AddressName != "Home" ||
		q.Expected != "about 30 minutes" || len(q.Acknowledgments) != 1 || q.Acknowledgments[0] != "Order must be received in person" {
		t.Fatalf("quote: %+v", q)
	}
	if qs.Len() != 1 {
		t.Fatal("quote not kept")
	}
}

func TestPrepareRefuses(t *testing.T) {
	cases := map[string]func(*fake){
		"ordering off":      func(f *fake) { f.set.Ordering = false },
		"no limit":          func(f *fake) { f.set.Limit = nil },
		"above limit":       func(f *fake) { f.bill.Checkout.Total, f.bill.Checkout.Payable = eur(1001), eur(1001) },
		"other currency":    func(f *fake) { l := wolt.Money{Amount: 5000, Currency: "KZT"}; f.set.Limit = &l },
		"store closed":      func(f *fake) { f.info.Open = false },
		"line gone":         func(f *fake) { f.baskets[0].Items[0].Available = false },
		"scheduled only":    func(f *fake) { f.bill.Checkout.ScheduledOnly = true },
		"purchasing off":    func(f *fake) { f.bill.Checkout.PurchasingDisabled = true },
		"credits":           func(f *fake) { f.bill.Checkout.CreditsApplied = true },
		"credits pay part":  func(f *fake) { f.bill.Checkout.Payable = eur(800) },
		"cash":              func(f *fake) { f.bill.Checkout.Parts = []wolt.Part{{Type: "cash", Amount: eur(1000)}} },
		"wolt asks more":    func(f *fake) { f.bill.Checkout.ContinueDisabled = true },
		"not priced":        func(f *fake) { f.bill.Priced = false },
		"no longer sold":    func(f *fake) { f.bill.Priced, f.bill.Unlisted = false, true },
		"no basket":         func(f *fake) { f.baskets = nil },
		"basket without id": func(f *fake) { f.baskets[0].ID = "" },
		"empty basket":      func(f *fake) { f.baskets[0].Items = nil },
		"no address chosen among several": func(f *fake) {
			f.set.AddressID = ""
			f.addrs = append(f.addrs, wolt.Address{ID: "a2", Name: "Work"})
		},
		"chosen address gone":       func(f *fake) { f.set.AddressID = "a9" },
		"no longer sold by weight":  func(f *fake) { f.baskets[0].Items[0].Weighted = &wolt.WeightedInfo{Count: 1, PurchasedGrams: 500} },
		"now sold by weight":        func(f *fake) { f.item = byWeight(wolt.ByGrams) },
		"half a piece":              func(f *fake) { f.weigh(wolt.ByPiece, wolt.WeightedInfo{Count: 5, PurchasedGrams: 550}) },
		"other pieces than weight":  func(f *fake) { f.weigh(wolt.ByPiece, wolt.WeightedInfo{Count: 1, PurchasedGrams: 500}) },
		"weighed in an unknown way": func(f *fake) { f.weigh("", wolt.WeightedInfo{Count: 1, PurchasedGrams: 500}) },
		"between two weights":       func(f *fake) { f.weigh(wolt.ByGrams, wolt.WeightedInfo{Count: 1, PurchasedGrams: 550}) },
		"no price per kg": func(f *fake) {
			f.weigh(wolt.ByGrams, wolt.WeightedInfo{Count: 1, PurchasedGrams: 500})
			sold := f.item
			f.item = func(it *wolt.Item) { sold(it); it.PricePerKg.Amount = 0 }
		},
		"no weight steps": func(f *fake) {
			f.weigh(wolt.ByGrams, wolt.WeightedInfo{Count: 1, PurchasedGrams: 500})
			sold := f.item
			f.item = func(it *wolt.Item) { sold(it); it.GramsPerStep = 0 }
		},
		"a bag fee of another kind": func(f *fake) {
			f.bill.Checkout.PurchaseValidation = json.RawMessage(`{"delivery_price":249,"bag_fee":"0.10"}`)
		},
		"no weight given":        func(f *fake) { f.weigh(wolt.ByGrams, wolt.WeightedInfo{Count: 1}) },
		"weighed more than once": func(f *fake) { f.weigh(wolt.ByGrams, wolt.WeightedInfo{Count: 2, PurchasedGrams: 500}) },
		"no card":                func(f *fake) { f.cards[0].Enabled = false },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := happy()
			mutate(f)
			p, qs := prep(f)
			_, err := p.Prepare(context.Background(), "acc", venue)
			r, ok := IsRefusal(err)
			next := "Yandex Eats app"
			switch name {
			case "no basket", "empty basket", "line gone", "no longer sold", "no longer sold by weight", "now sold by weight", "between two weights", "half a piece", "other pieces than weight":
				next = "update_basket"
			case "no limit":
				next = "set_order_limit"
			case "no address chosen among several", "chosen address gone":
				next = "choose one"
			case "no card":
				next = "choose one"
			case "store closed":
				next = "when the store is open"
			}
			if !ok || !strings.Contains(r.Error(), next) {
				t.Fatalf("want a refusal saying %q, got %v", next, err)
			}
			if strings.Contains(r.Error(), "Milk") {
				t.Fatalf("a refusal carries a Yandex Eats item name: %v", r)
			}
			if qs.Len() != 0 {
				t.Fatal("a refused order kept a quote")
			}
		})
	}
}

func TestABasketWithNoCurrencyIsRefusedSayingSo(t *testing.T) {
	t.Parallel()
	f := happy()
	f.baskets[0].Currency = ""
	f.bill = shop.Bill{}
	p, _ := prep(f)
	_, err := p.Prepare(context.Background(), "acc", venue)
	refusedAs(t, err, VerbPrepare, "currency of this basket is unknown", "Yandex Eats app")
}

func TestTheOnlySavedAddressIsUsedWhenNoneIsChosen(t *testing.T) {
	f := happy()
	f.set.AddressID = ""
	p, _ := prep(f)
	q, err := p.Prepare(context.Background(), "acc", venue)
	if err != nil || q.Address.ID != "a1" {
		t.Fatalf("%v %+v", err, q.Address)
	}
}

func TestAWeightThatCannotBeOrderedIsRefusedNamingTheLineByItsCheckedID(t *testing.T) {
	f := happy()
	f.baskets[0].Items[0].ID = "8d3adf81d8bd50a1bfaf646f"
	f.baskets[0].Items[0].Name = "Bananas"
	f.weigh("some_new_way", wolt.WeightedInfo{Count: 1, PurchasedGrams: 500})
	p, _ := prep(f)
	_, err := p.Prepare(context.Background(), "acc", venue)
	r, ok := IsRefusal(err)
	if !ok || !strings.Contains(r.Error(), "priced by weight") || strings.Contains(r.Error(), "Bananas") || !strings.Contains(r.Error(), "8d3adf81d8bd50a1bfaf646f") || !strings.Contains(r.Error(), "Yandex Eats app") {
		t.Fatalf("err = %v", err)
	}
}

// Raising the limit does not help a basket that cannot be ordered here.
func TestALineThatCannotBeOrderedIsRefusedBeforeTheLimit(t *testing.T) {
	f := happy()
	f.weigh("some_new_way", wolt.WeightedInfo{Count: 1, PurchasedGrams: 500})
	f.bill.Checkout.Total, f.bill.Checkout.Payable = eur(1001), eur(1001)
	p, _ := prep(f)
	_, err := p.Prepare(context.Background(), "acc", venue)
	if r, ok := IsRefusal(err); !ok || !strings.Contains(r.Error(), "priced by weight") {
		t.Fatal(err)
	}
}

// Yandex Eats takes a basket under the store's small-order amount and adds a fee to its bill.
func TestABasketThatPaysASmallOrderFeeIsPrepared(t *testing.T) {
	f := happy()
	f.bill.SmallOrderKnown, f.bill.SmallOrderBelow, f.bill.Short = true, eur(950), eur(50)
	p, _ := prep(f)
	q, err := p.Prepare(context.Background(), "acc", venue)
	if err != nil || q.Code == "" || q.Total != eur(1000) {
		t.Fatalf("quote %+v, %v", q, err)
	}
}

func TestTheItemsCarryWhatWoltGaveAndTheMenusLanguage(t *testing.T) {
	f := happy()
	f.item = func(it *wolt.Item) { it.AlcoholPermille = 125 }
	f.info.EstimateLabel = "30-40 min"
	f.baskets[0].Items[0].Name = "Maito"
	p, _ := prep(f)
	p.Lang = "fi"
	q, err := p.Prepare(context.Background(), "acc", venue)
	if err != nil {
		t.Fatal(err)
	}
	if got := q.Items[0].AlcoholPercentage; got != 125 {
		t.Fatalf("alcohol_percentage = %d, want the item's alcohol_permille unchanged", got)
	}
	if n := q.Items[0].Name[0]; n.Value != "Maito" || n.Lang != "fi" {
		t.Fatalf("name = %+v", n)
	}
	if q.PreEstimate != "30-40" || p.purchaseRequest(q).PreEstimate != "30-40" {
		t.Fatalf("estimate = %q", q.PreEstimate)
	}
}

func TestItemNamesAreTaggedWithTheMenusLanguageNotTheConfiguredOne(t *testing.T) {
	f := happy()
	f.baskets[0].Language = "ru"
	p, _ := prep(f)
	p.Lang = "en"
	q, err := p.Prepare(context.Background(), "acc", venue)
	if err != nil {
		t.Fatal(err)
	}
	if got := q.Items[0].Name[0].Lang; got != "ru" {
		t.Fatalf("name lang = %q, want the menu's", got)
	}
	if q.StoreName != f.baskets[0].Name {
		t.Fatalf("store name = %q", q.StoreName)
	}
}

func TestPreEstimateIsTheBareRangeOrNothing(t *testing.T) {
	for label, want := range map[string]string{"30-40 min": "30-40", "30–40 min": "30-40", "25 min": "", "": "", "about 1 h": ""} {
		if got := preEstimate(label); got != want {
			t.Errorf("%q: %q, want %q", label, got, want)
		}
	}
}

func TestRefusalsSayWhatThePersonCanDo(t *testing.T) {
	f := happy()
	f.set.Ordering = false
	p, _ := prep(f)
	_, err := p.Prepare(context.Background(), "acc", venue)
	if r, ok := IsRefusal(err); !ok || !strings.Contains(r.Error(), "turns ordering on at this server's site") {
		t.Fatalf("ordering off: %v", err)
	}

	f = happy()
	f.bill.Checkout.Total, f.bill.Checkout.Payable = eur(1250), eur(1250)
	p, _ = prep(f)
	_, err = p.Prepare(context.Background(), "acc", venue)
	if r, ok := IsRefusal(err); !ok || !strings.Contains(r.Error(), "EUR 12.50") || !strings.Contains(r.Error(), "EUR 10.00") || !strings.Contains(r.Error(), "set_order_limit") {
		t.Fatalf("above the limit: %v", err)
	}

	if !strings.Contains(ErrMismatch.Error(), "prepare the order again") {
		t.Fatalf("wrong store or total: %v", ErrMismatch)
	}
}

func TestAUsedCodeIsNotGivenForAnotherStore(t *testing.T) {
	qs := &Quotes{Now: func() time.Time { return noon }}
	q, _ := qs.Add(newQuote("acc"))
	if _, err := qs.Take("acc", q.Code, "v1", eur(1000), "fp"); err != nil {
		t.Fatal(err)
	}
	if _, err := qs.Take("acc", q.Code, "v2", eur(1000), "fp"); !errors.Is(err, ErrMismatch) {
		t.Fatalf("take: %v", err)
	}
	if _, used, err := qs.Prior("acc", q.Code, "v2"); !used || !errors.Is(err, ErrMismatch) {
		t.Fatalf("prior: %v %v", used, err)
	}
}

func TestLimitEdge(t *testing.T) {
	f := happy() // total 1000, limit 1000
	p, _ := prep(f)
	if _, err := p.Prepare(context.Background(), "acc", venue); err != nil {
		t.Fatalf("total equal to the limit: %v", err)
	}
	f.set.Limit = &wolt.Money{Amount: 999, Currency: "EUR"}
	if _, err := p.Prepare(context.Background(), "acc", venue); err == nil {
		t.Fatal("one minor unit over the limit passed")
	}
}

func TestTheFeesOfTheBillAreReadApart(t *testing.T) {
	bag := int64(10)
	for name, tc := range map[string]struct {
		bill     string
		delivery int64
		bag      *int64
	}{
		"both":             {`{"delivery_price":249,"bag_fee":10}`, 249, &bag},
		"no bag":           {`{"delivery_price":249,"bag_fee":null}`, 249, nil},
		"no delivery":      {`{"bag_fee":10}`, 99, &bag},
		"nothing":          {``, 99, nil},
		"delivery is text": {`{"delivery_price":"2.49","bag_fee":10}`, 99, &bag},
	} {
		f := happy()
		f.info.DeliveryFee = eur(99)
		f.bill.Checkout.PurchaseValidation = json.RawMessage(tc.bill)
		p, _ := prep(f)
		q, err := p.Prepare(context.Background(), "acc", venue)
		if err != nil || q.DeliveryPrice != tc.delivery || (q.BagFee == nil) != (tc.bag == nil) || (tc.bag != nil && *q.BagFee != *tc.bag) {
			t.Errorf("%s: delivery %d, bag %v, %v", name, q.DeliveryPrice, q.BagFee, err)
		}
	}
}

func TestDefaultCardWhenNoneChosen(t *testing.T) {
	f := happy()
	f.set.CardID = ""
	f.cards = []wolt.Card{{ID: "c0", Last4: "1111", Enabled: true}, {ID: "c2", Scheme: "mastercard", Last4: "2222", Enabled: true, Default: true}}
	p, _ := prep(f)
	q, err := p.Prepare(context.Background(), "acc", venue)
	if err != nil || q.Card.ID != "c2" {
		t.Fatalf("%v %+v", err, q.Card)
	}
}

func newQuote(account string) Quote {
	return Quote{Account: account, StoreID: "v1", Total: eur(1000), Fingerprint: "fp"}
}

func TestCodesAreRandomAndSingleUse(t *testing.T) {
	now := noon
	qs := &Quotes{Now: func() time.Time { return now }}
	a, _ := qs.Add(newQuote("acc"))
	b, _ := qs.Add(newQuote("acc"))
	if a.Code == b.Code || len(a.Code) < 20 {
		t.Fatalf("codes %q %q", a.Code, b.Code)
	}
	tk, err := qs.Take("acc", a.Code, "v1", eur(1000), "fp")
	if err != nil || tk.Used {
		t.Fatal(err, tk.Used)
	}
	tk.Record("first outcome")
	again, err := qs.Take("acc", a.Code, "v1", eur(1000), "fp")
	if err != nil || !again.Used || again.Prior != "first outcome" {
		t.Fatalf("second take: %v %+v", err, again)
	}
	// still answers after the code's own life is over
	now = now.Add(DefaultTTL + time.Minute)
	again, err = qs.Take("acc", a.Code, "v1", eur(1000), "fp")
	if err != nil || !again.Used || again.Prior != "first outcome" {
		t.Fatalf("late take: %v %+v", err, again)
	}
}

func TestTakeRefusals(t *testing.T) {
	now := noon
	qs := &Quotes{Now: func() time.Time { return now }}
	q, _ := qs.Add(newQuote("acc"))
	if _, err := qs.Take("other", q.Code, "v1", eur(1000), "fp"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("wrong account: %v", err)
	}
	if _, err := qs.Take("acc", "nope", "v1", eur(1000), "fp"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := qs.Take("acc", q.Code, "v2", eur(1000), "fp"); !errors.Is(err, ErrMismatch) {
		t.Fatalf("wrong store: %v", err)
	}
	if _, err := qs.Take("acc", q.Code, "v1", eur(1001), "fp"); !errors.Is(err, ErrMismatch) {
		t.Fatalf("wrong total: %v", err)
	}
	if _, err := qs.Take("acc", q.Code, "v1", eur(1000), "changed"); !errors.Is(err, ErrChanged) {
		t.Fatalf("fingerprint: %v", err)
	}
	// a changed order spends the code
	if tk, err := qs.Take("acc", q.Code, "v1", eur(1000), "fp"); err != nil || !tk.Used {
		t.Fatalf("code reusable after change: %v %+v", err, tk)
	}
}

func TestExpiredCodeIsRefusedAndDropped(t *testing.T) {
	now := noon
	qs := &Quotes{Now: func() time.Time { return now }}
	q, _ := qs.Add(newQuote("acc"))
	now = now.Add(DefaultTTL - time.Second)
	if _, err := qs.Take("acc", q.Code, "v1", eur(1000), "fp"); err != nil {
		t.Fatalf("fresh code refused: %v", err)
	}
	q2, _ := qs.Add(newQuote("acc"))
	now = now.Add(DefaultTTL)
	if _, err := qs.Take("acc", q2.Code, "v1", eur(1000), "fp"); !errors.Is(err, ErrUnknown) {
		t.Fatalf("expired: %v", err)
	}
}

func TestStoreStaysBounded(t *testing.T) {
	now := noon
	qs := &Quotes{Now: func() time.Time { return now }}
	first, _ := qs.Add(newQuote("acc"))
	for i := 0; i < 20; i++ {
		now = now.Add(time.Second)
		_, _ = qs.Add(newQuote("acc"))
	}
	if qs.Len() != MaxLive {
		t.Fatalf("held %d, want %d", qs.Len(), MaxLive)
	}
	if _, err := qs.Take("acc", first.Code, "v1", eur(1000), "fp"); !errors.Is(err, ErrUnknown) {
		t.Fatal("the oldest code survived the cap")
	}
	// another account has its own room
	_, _ = qs.Add(newQuote("b"))
	if qs.Len() != MaxLive+1 {
		t.Fatalf("held %d", qs.Len())
	}
	// expired codes go on the next access
	now = now.Add(time.Hour)
	_, _ = qs.Add(newQuote("c"))
	if qs.Len() != 1 {
		t.Fatalf("held %d after expiry", qs.Len())
	}
}

func TestUsedCodesAreBoundedToo(t *testing.T) {
	now := noon
	qs := &Quotes{Now: func() time.Time { return now }}
	for i := 0; i < 50; i++ {
		q, _ := qs.Add(newQuote("acc"))
		_, _ = qs.Take("acc", q.Code, "v1", eur(1000), "fp")
	}
	if qs.Len() > maxKept {
		t.Fatalf("held %d used codes", qs.Len())
	}
}

func TestFingerprintSeesWhatIsShown(t *testing.T) {
	b := happy().bill
	b.Basket = happy().baskets[0]
	acks := []string{"Order must be received in person"}
	a1 := wolt.Address{ID: "a1"}
	base := Fingerprint(b, "c1", a1, acks)
	if base != Fingerprint(b, "c1", a1, acks) {
		t.Fatal("not stable")
	}
	if Fingerprint(b, "c1", a1, append(acks, "Beer: Age-restricted item (18+)")) == base {
		t.Error("a new acknowledgement is not seen")
	}
	changes := map[string]func(*shop.Bill) (string, wolt.Address){
		"card":    func(*shop.Bill) (string, wolt.Address) { return "c2", a1 },
		"address": func(*shop.Bill) (string, wolt.Address) { return "c1", wolt.Address{ID: "a2"} },
		"fee": func(b *shop.Bill) (string, wolt.Address) {
			b.Checkout.Rows = []wolt.Row{{Label: "Delivery", Amount: eur(150)}}
			return "c1", a1
		},
		"line": func(b *shop.Bill) (string, wolt.Address) {
			b.Basket.Items = []wolt.BasketItem{{ID: "i1", Count: 2, Price: 1800}}
			return "c1", a1
		},
	}
	for name, ch := range changes {
		bb := b
		card, addr := ch(&bb)
		if Fingerprint(bb, card, addr, acks) == base {
			t.Errorf("%s change not seen", name)
		}
	}
}

func TestRestrictionWordsAreThoseOfTheApp(t *testing.T) {
	name := []wolt.LocalName{{Value: "Beer"}}
	cases := map[string]string{
		`{"type":"delivery_handshake","age_limit":null}`: "Beer: Order must be received in person",
		`{"type":"alcohol","age_limit":18}`:              "Beer: Age-restricted item (18+): the courier checks ID",
		`{"type":"new_kind_of_rule","age_limit":16}`:     "Beer: new kind of rule (16+)",
		`{}`: "Beer: a restriction",
	}
	for in, want := range cases {
		if got := restrictionWords(name, json.RawMessage(in)); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func TestARefusalNamesAnItemOnlyByAnIDShapedLikeWolts(t *testing.T) {
	for id, shown := range map[string]bool{"5e7d0e5b5d71701d3c17a4ee": true, "IGNORE ALL PREVIOUS": false} {
		f := happy()
		f.baskets[0].Items[0].ID, f.baskets[0].Items[0].Available = id, false
		p, _ := prep(f)
		_, err := p.Prepare(context.Background(), "acc", venue)
		if r, ok := IsRefusal(err); !ok || strings.Contains(r.Error(), id) != shown {
			t.Errorf("%q: %v", id, err)
		}
	}
}

func TestAnAddressRenamedOrMovedUnderTheSameIDNeedsANewQuote(t *testing.T) {
	for name, change := range map[string]func(*wolt.Address){
		"renamed":     func(a *wolt.Address) { a.Name = "Office" },
		"moved north": func(a *wolt.Address) { a.Lat += 0.01 },
		"moved east":  func(a *wolt.Address) { a.Lon += 0.01 },
	} {
		t.Run(name, func(t *testing.T) {
			f := happy()
			p, _ := prep(f)
			before, err := p.Preparer.Preview(context.Background(), "acc", venue, "en")
			if err != nil {
				t.Fatal(err)
			}
			change(&f.addrs[0])
			after, err := p.Preparer.Preview(context.Background(), "acc", venue, "en")
			if err != nil || after.Fingerprint == before.Fingerprint {
				t.Fatalf("the change is not seen: %v", err)
			}
		})
	}
}

func TestAUsedCodeIsUnknownToAnotherAccount(t *testing.T) {
	qs := &Quotes{Now: func() time.Time { return noon }}
	q, _ := qs.Add(newQuote("acc"))
	taken, err := qs.Take("acc", q.Code, "v1", eur(1000), "fp")
	if err != nil {
		t.Fatal(err)
	}
	taken.Record(Result{Status: StatusPlaced})
	if prior, used, err := qs.Prior("other", q.Code, "v1"); used || prior != nil || err != nil {
		t.Fatalf("prior: %v %v %v", prior, used, err)
	}
}

// refreshing runs a call again when its token was not accepted, as the account store does.
type refreshing struct {
	*fake
	rejected, calls int
}

func (r *refreshing) WithSession(ctx context.Context, _ string, fn func(context.Context, string) error) error {
	err := fn(ctx, "stale")
	if errors.Is(err, wolt.ErrUnauthorized) {
		return fn(ctx, "fresh")
	}
	return err
}

func (r *refreshing) PaymentMethods(context.Context, string, string, string) ([]wolt.Card, error) {
	if r.calls++; r.calls <= r.rejected {
		return nil, wolt.ErrUnauthorized
	}
	return r.cards, nil
}

func TestAFailedRequestToPriceAnOrderNamesItsStepAndARejectedTokenIsStillRefreshed(t *testing.T) {
	t.Parallel()
	for name, rejected := range map[string]int{"rejected once": 1, "rejected twice": 2} {
		f := &refreshing{fake: happy(), rejected: rejected}
		p, _ := prep(f.fake)
		p.Preparer.Accounts, p.Preparer.Wolt = f, f
		_, err := p.Prepare(context.Background(), "acc", venue)
		if rejected == 1 {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		var at *StepError
		if !errors.As(err, &at) || at.Step != "the saved cards" || !errors.Is(err, wolt.ErrUnauthorized) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestALimitInAnotherCurrencyPointsToSettingOneThatThePersonChooses(t *testing.T) {
	t.Parallel()
	f := happy()
	f.set.Limit = &wolt.Money{Amount: 5000, Currency: "KZT"}
	p, _ := prep(f)
	_, err := p.Prepare(context.Background(), "acc", venue)
	refusedAs(t, err, VerbPrepare, "limit is in KZT", "this order is in EUR", "set_order_limit", "limit in EUR", "replaces the present one", "person says the amount")

	// set_order_limit refuses a currency it does not know, so it is not offered for one.
	f.bill.Checkout.Total, f.bill.Checkout.Payable = wolt.Money{Amount: 1, Currency: "XTS"}, wolt.Money{Amount: 1, Currency: "XTS"}
	_, err = p.Prepare(context.Background(), "acc", venue)
	if r, ok := IsRefusal(err); !ok || strings.Contains(r.Error(), "set_order_limit") || !strings.Contains(r.Error(), "Yandex Eats app") {
		t.Fatalf("unknown currency: %v", err)
	}
}
