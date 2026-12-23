package shop

import (
	"encoding/json"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/wolt"
)

func eur(a int64) wolt.Money { return wolt.Money{Amount: a, Currency: "EUR"} }

var catalogue = map[string]wolt.Item{
	"milk":  {ID: "milk", Name: "Milk", Price: eur(149), InStock: true, MaxQuantity: 10},
	"bread": {ID: "bread", Name: "Bread", Price: eur(275), InStock: true},
	"juice": {ID: "juice", Name: "Juice", Price: eur(249), InStock: false},
	"bowl":  {ID: "bowl", Name: "Bowl", Price: eur(790), InStock: true, NeedsOptions: true},
	"apple": {ID: "apple", Name: "Apples", Price: eur(329), InStock: true, ByWeight: true, GramsPerStep: 100, PricePerKg: &wolt.Money{Amount: 329, Currency: "EUR"}},
}

func results(o []Outcome) map[string]Result {
	m := map[string]Result{}
	for _, x := range o {
		m[x.ItemID] = x.Result
	}
	return m
}

func TestMergeLeavesUnnamedLinesExactlyAsTheyWere(t *testing.T) {
	cur := []wolt.BasketItem{{ID: "bread", Name: "Rye", Count: 2, Price: 999, Options: json.RawMessage(`[{"x":1}]`),
		Substitution: &wolt.SubstitutionSettings{Allowed: true}, Weighted: &wolt.WeightedInfo{Count: 1, PurchasedGrams: 5}}}
	lines, _ := Merge(cur, catalogue, []Line{{ItemID: "milk", Quantity: 1}})
	if len(lines) != 2 {
		t.Fatalf("lines = %d", len(lines))
	}
	want := cur[0].WriteLine()
	got := lines[0]
	if got.ID != want.ID || got.Name != "Rye" || got.Count != 2 || got.Price != 999 ||
		string(got.Options) != `[{"x":1}]` || got.Substitution != want.Substitution || got.Weighted != want.Weighted {
		t.Fatalf("untouched line changed: %+v", got)
	}
}

func TestMergeAddsUpdatesAndRemoves(t *testing.T) {
	cur := []wolt.BasketItem{
		{ID: "milk", Name: "Milk", Count: 1, Price: 149, Substitution: &wolt.SubstitutionSettings{Allowed: true}},
		{ID: "bread", Name: "Bread", Count: 1, Price: 275},
	}
	lines, out := Merge(cur, catalogue, []Line{
		{ItemID: "milk", Quantity: 3}, {ItemID: "bread", Quantity: 0}, {ItemID: "apple", Grams: 700},
	})
	r := results(out)
	if r["milk"] != Updated || r["bread"] != Removed || r["apple"] != Added {
		t.Fatalf("outcomes = %v", r)
	}
	if len(lines) != 2 || lines[0].ID != "milk" || lines[0].Count != 3 || lines[0].Price != 447 || lines[0].Substitution == nil {
		t.Fatalf("lines = %+v", lines)
	}
}

func TestMergeWeightedLineIsCountOneWithPriceForTheWeight(t *testing.T) {
	lines, _ := Merge(nil, catalogue, []Line{{ItemID: "apple", Grams: 700}})
	l := lines[0]
	if l.Count != 1 || l.Price != wolt.WeightedPrice(329, 700) || l.Weighted == nil || l.Weighted.Count != 1 || l.Weighted.PurchasedGrams != 700 {
		t.Fatalf("line = %+v", l)
	}
	if l.Price != 230 {
		t.Fatalf("price = %d, want 230", l.Price)
	}
}

func TestMergeCapsAtTheMaximumQuantity(t *testing.T) {
	lines, out := Merge(nil, catalogue, []Line{{ItemID: "milk", Quantity: 50}})
	if out[0].Result != Capped || lines[0].Count != 10 || lines[0].Price != 1490 {
		t.Fatalf("%v %+v", out, lines)
	}
}

func TestMergeBadLinesDoNotStopTheOthers(t *testing.T) {
	cur := []wolt.BasketItem{{ID: "juice", Name: "Juice", Count: 1, Price: 249}}
	lines, out := Merge(cur, catalogue, []Line{
		{ItemID: "juice", Quantity: 2}, {ItemID: "ghost", Quantity: 1}, {ItemID: "bowl", Quantity: 1},
		{ItemID: "milk", Quantity: -1}, {ItemID: "bread", Quantity: 1},
	})
	r := results(out)
	if r["juice"] != Unavailable || r["ghost"] != NotFound || r["bowl"] != NeedsOptions || r["milk"] != Invalid || r["bread"] != Added {
		t.Fatalf("outcomes = %v", r)
	}
	if len(lines) != 2 || lines[0].Count != 1 || lines[1].ID != "bread" {
		t.Fatalf("lines = %+v", lines)
	}
}

func TestMergeRemovesALineWoltNoLongerSells(t *testing.T) {
	cur := []wolt.BasketItem{{ID: "gone", Name: "Gone", Count: 1, Price: 100}}
	lines, out := Merge(cur, catalogue, []Line{{ItemID: "gone"}})
	if out[0].Result != Removed || len(lines) != 0 {
		t.Fatalf("%v %+v", out, lines)
	}
}

func TestMergeRefusesAmountsThatCouldOverflowAPrice(t *testing.T) {
	lines, out := Merge(nil, catalogue, []Line{
		{ItemID: "bread", Quantity: 100_000_000_000_000_000},
		{ItemID: "apple", Grams: 1 << 60},
		{ItemID: "apple", Quantity: 1 << 50},
	})
	for _, o := range out {
		if o.Result != Invalid {
			t.Fatalf("outcomes = %v", out)
		}
	}
	if len(lines) != 0 {
		t.Fatalf("lines = %+v", lines)
	}
}

func TestMergeRemovingALineThatIsNotThereChangesNothing(t *testing.T) {
	_, out := Merge(nil, catalogue, []Line{{ItemID: "bread"}})
	if out[0].Result != NotFound || out[0].Result.Changed() {
		t.Fatalf("%v", out)
	}
}

func TestMergeRefusesACountForAnItemSoldByWeightAndLeavesTheBasketAlone(t *testing.T) {
	cur := []wolt.BasketItem{{ID: "bread", Name: "Bread", Count: 1, Price: 275}}
	lines, out := Merge(cur, catalogue, []Line{{ItemID: "apple", Quantity: 3}})
	if out[0].Result != NeedsGrams || len(lines) != 1 || lines[0].ID != "bread" {
		t.Fatalf("%v %+v", out, lines)
	}
}

func TestMergeTakesPiecesOrTheirWeightForAnItemBoughtByThePiece(t *testing.T) {
	cat := map[string]wolt.Item{"hen": {ID: "hen", Name: "Hen", InStock: true, ByWeight: true, WeightInput: wolt.ByPiece, GramsPerStep: 900,
		MaxQuantity: 4, PricePerKg: &wolt.Money{Amount: 695, Currency: "EUR"}}}
	for name, tc := range map[string]struct {
		ask    Line
		res    Result
		pieces int
	}{
		"pieces":        {Line{ItemID: "hen", Quantity: 2}, Added, 2},
		"their weight":  {Line{ItemID: "hen", Grams: 2700}, Added, 3},
		"over the most": {Line{ItemID: "hen", Quantity: 9}, Capped, 4},
	} {
		lines, out := Merge(nil, cat, []Line{tc.ask})
		if out[0].Result != tc.res || len(lines) != 1 {
			t.Errorf("%s: %+v, %+v", name, out, lines)
			continue
		}
		l, grams := lines[0], tc.pieces*900
		if l.Count != 1 || *l.Weighted != (wolt.WeightedInfo{Count: tc.pieces, PurchasedGrams: grams}) || l.Price != wolt.WeightedPrice(695, grams) {
			t.Errorf("%s: %+v, weight %+v", name, l, l.Weighted)
		}
	}
}

func TestMergeLeavesALineAloneWhenTheWeightIsBetweenTwoSteps(t *testing.T) {
	cur := []wolt.BasketItem{{ID: "apple", Name: "Apples", Count: 1, Price: 99, Weighted: &wolt.WeightedInfo{Count: 1, PurchasedGrams: 300}}}
	lines, out := Merge(cur, catalogue, []Line{{ItemID: "apple", Grams: 250}})
	if out[0].Result != BetweenSteps || out[0].Result.Changed() || out[0].GramsPerStep != 100 || len(lines) != 1 || lines[0].Weighted.PurchasedGrams != 300 {
		t.Fatalf("%+v, %+v", out, lines)
	}
}

func TestMergeCapsAWeighedItemAtItsMaximumSteps(t *testing.T) {
	cat := map[string]wolt.Item{"ham": {ID: "ham", Name: "Ham", InStock: true, ByWeight: true, GramsPerStep: 100,
		MaxQuantity: 5, PricePerKg: &wolt.Money{Amount: 1000, Currency: "EUR"}}}
	lines, out := Merge(nil, cat, []Line{{ItemID: "ham", Grams: 2000}})
	if out[0].Result != Capped || lines[0].Weighted.PurchasedGrams != 500 || lines[0].Price != wolt.WeightedPrice(1000, 500) {
		t.Fatalf("%v %+v", out, lines)
	}
}

func TestMergeRemovingAnItemRemovesEveryLineOfIt(t *testing.T) {
	cur := []wolt.BasketItem{
		{ID: "milk", Count: 1, Price: 149},
		{ID: "bread", Count: 1, Price: 275},
		{ID: "milk", Count: 2, Price: 298, Options: json.RawMessage(`[{"x":1}]`)},
	}
	lines, out := Merge(cur, catalogue, []Line{{ItemID: "milk"}})
	if out[0].Result != Removed || len(lines) != 1 || lines[0].ID != "bread" {
		t.Fatalf("%v %+v", out, lines)
	}
}

func TestMergeLeavesAnItemWithChosenOptionsAloneUnlessRemovingIt(t *testing.T) {
	cur := []wolt.BasketItem{
		{ID: "milk", Count: 2, Price: 300, Options: json.RawMessage(`[{"x":1}]`)},
		{ID: "milk", Count: 1, Price: 149},
		{ID: "apple", Count: 1, Price: 100, Options: json.RawMessage(`[{"x":1}]`)},
	}
	lines, out := Merge(cur, catalogue, []Line{{ItemID: "milk", Quantity: 3}, {ItemID: "apple", Grams: 700}, {ItemID: "bread", Quantity: 1}})
	r := results(out)
	if r["milk"] != HasOptions || r["apple"] != HasOptions || r["bread"] != Added || r["milk"].Changed() {
		t.Fatalf("outcomes = %v", r)
	}
	if len(lines) != 4 || lines[0].Count != 2 || lines[1].Count != 1 || lines[2].Price != 100 || lines[3].ID != "bread" {
		t.Fatalf("lines = %+v", lines)
	}
}

func TestMergeSettingAQuantityLeavesOnePlainLine(t *testing.T) {
	cur := []wolt.BasketItem{
		{ID: "milk", Count: 1, Price: 149, Options: json.RawMessage(`[]`)},
		{ID: "bread", Count: 1, Price: 275},
		{ID: "milk", Count: 4, Price: 596},
	}
	lines, out := Merge(cur, catalogue, []Line{{ItemID: "milk", Quantity: 3}})
	if out[0].Result != Updated || len(lines) != 2 || lines[0].Count != 3 || lines[1].ID != "bread" {
		t.Fatalf("%v %+v", out, lines)
	}
}
