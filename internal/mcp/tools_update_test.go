package mcp

import (
	"strconv"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/shop"
)

const (
	north = "paper_lantern_north"
	milk  = "00000000-0000-4000-8000-000000005001"
)

// bowl is a line of the build-your-bowl dish with its required sauce, and whatever else.
func bowl(more string) string {
	return `{"store":"` + north + `","lines":[{"item_id":"1003","options":[{"group":"1031","option":"1311","count":1}` + more + `]}]}`
}

// addMilk fills ann's basket at green_crate: the search is what makes the product known.
func addMilk(t *testing.T, r *shopRig, quantity int) updateOut {
	t.Helper()
	ask[searchItemsOut](t, r, "search_items", `{"store":"green_crate","searches":["milk"]}`)
	out, _ := ask[updateOut](t, r, "update_basket",
		`{"store":"green_crate","lines":[{"item_id":"`+milk+`","quantity":`+strconv.Itoa(quantity)+`}]}`)
	return out
}

func TestADishAddedWithoutItsRequiredChoiceIsRefusedWithWhatToAsk(t *testing.T) {
	t.Parallel()
	for name, args := range map[string]string{
		"no options": `{"store":"` + north + `","lines":[{"item_id":"1003"}]}`,
		"none taken": `{"store":"` + north + `","lines":[{"item_id":"1003","options":[]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newShopRig(t)
			out, got := ask[updateOut](t, r, "update_basket", args)
			res := out.Results[0]
			if res.Result != shop.Refused || res.Untrusted.Reason == "" || len(res.Groups) != 3 || res.Groups[0].ID != "1031" || len(res.Groups[0].Options) != 2 {
				t.Fatalf("%+v", res)
			}
			if !strings.Contains(got.said, "REFUSED") || !strings.Contains(got.said, "ask the person") || r.yandex.Count("POST", "/api/v1/cart") != 0 {
				t.Errorf("said %q", got.said)
			}
			wantUnmarked(t, got, "Sauce", "Peanut")
		})
	}
}

func TestADishesChoicesAreChangedOnItsOwnLineAndOtherChoicesMakeAnotherLine(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	first, _ := ask[updateOut](t, r, "update_basket", bowl(`,{"group":"1032","option":"1321","count":2}`))
	res := first.Results[0]
	if res.Result != shop.Added || res.Quantity == nil || *res.Quantity != 1 || len(res.Options) != 2 || res.Options[1].Adds.Amount != "400.00" {
		t.Fatalf("%+v", res)
	}
	second, _ := ask[updateOut](t, r, "update_basket", bowl(""))
	if second.Results[0].Result != shop.Added || len(second.Basket.Lines) != 2 {
		t.Fatalf("%+v", second.Basket)
	}
	changed, got := ask[updateOut](t, r, "update_basket",
		`{"store":"`+north+`","lines":[{"line":"`+res.Line+`","options":[{"group":"1031","option":"1312","count":1}]}]}`)
	if c := changed.Results[0]; c.Result != shop.Changed || c.Line != res.Line || len(c.Options) != 1 || c.Options[0].Untrusted.Name != "Peanut" {
		t.Errorf("%+v", c)
	}
	if was := changed.Results[0].OptionsBefore; len(was) != 2 || was[1].Option != "1321" || was[1].Untrusted.Name == "" {
		t.Errorf("the choices it had: %+v", was)
	}
	if want := "Request 1: CHANGED, the line's choices are now those in options, and before were those in options_before, the line holds 1"; !strings.Contains(got.said, want) {
		t.Errorf("said %q, want %q in it", got.said, want)
	}
	bare, said := ask[updateOut](t, r, "update_basket",
		`{"store":"`+north+`","lines":[{"line":"`+res.Line+`","quantity":2}]}`)
	if bare.Results[0].OptionsBefore != nil || strings.Contains(said.said, "options_before") {
		t.Errorf("only the count changed: %q", said.said)
	}
	if len(changed.Basket.Lines) != 2 || changed.Basket.Total == nil || !strings.Contains(got.said, changed.Basket.Total.String()) {
		t.Errorf("%q %+v", got.said, changed.Basket)
	}
	wantUnmarked(t, got, "Build your bowl", "Peanut")
}

func TestEachLineAddedOrChangedIsToldWithItsOwnPriceApartFromTheWholeTotal(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	ask[updateOut](t, r, "update_basket", bowl(""))
	out, got := ask[updateOut](t, r, "update_basket", bowl(`,{"group":"1032","option":"1321","count":2}`))
	line := out.Basket.Lines[1]
	if line.Total.Amount == out.Basket.Lines[0].Total.Amount || line.Total.Amount == out.Basket.Total.Amount {
		t.Fatalf("the prices do not tell the lines apart: %+v", out.Basket)
	}
	for _, want := range []string{
		"Line 2 of basket.lines, with its choices, comes to " + line.Total.String() + ".",
		"whole basket comes to " + out.Basket.Total.String() + ", with delivery and fees.",
	} {
		if !strings.Contains(got.said, want) {
			t.Errorf("said lacks %q: %q", want, got.said)
		}
	}
	wantUnmarked(t, got, "Build your bowl")
}

func TestAnUnclearChangeIsNeverToldAsDoneAndAnUnknownQuantityIsNotZero(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	r.lost.Store(true)
	out, got := ask[updateOut](t, r, "update_basket", bowl(""))
	res := out.Results[0]
	if res.Result != shop.Unclear || res.Quantity != nil || out.Basket != nil || out.Problem != "" {
		t.Fatalf("%+v", out)
	}
	for _, want := range []string{"UNCLEAR", "unknown", "do not say it is done", "view_baskets"} {
		if !strings.Contains(got.said, want) {
			t.Errorf("said lacks %q: %q", want, got.said)
		}
	}
	if strings.Contains(got.said, "ADDED") || strings.Contains(got.said, "holds 0") || !strings.Contains(string(got.raw), `"quantity":null`) {
		t.Errorf("%q %s", got.said, got.raw)
	}
}

func TestARefusedLineSaysWhyAndASoldOutLineIsWarnedOf(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	addMilk(t, r, 1)
	ask[searchItemsOut](t, r, "search_items", `{"store":"green_crate","searches":["eggs"]}`)
	out, got := ask[updateOut](t, r, "update_basket",
		`{"store":"green_crate","lines":[{"item_id":"00000000-0000-4000-8000-000000005005","quantity":50}]}`)
	if res := out.Results[0]; res.Result != shop.Refused || res.Untrusted.Reason == "" || *res.Quantity != 0 {
		t.Errorf("%+v", res)
	}
	if !strings.Contains(got.said, "REFUSED") {
		t.Errorf("said %q", got.said)
	}
	ask[updateOut](t, r, "update_basket", bowl(""))
	r.yandex.SellOut(north, "1003")
	view, said := ask[viewOut](t, r, "view_baskets", `{"store":"`+north+`"}`)
	line := view.Baskets[0].Lines[0]
	if line.Available || !line.HasWarnings || len(line.Untrusted.Warnings) == 0 || !strings.Contains(said.said, "tell the person") {
		t.Errorf("%q %+v", said.said, line)
	}
}

func TestUpdateRefusesTooManyLinesAtOnce(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	lines := `{"item_id":"1001"}` + strings.Repeat(`,{"item_id":"1001"}`, maxUpdateLines)
	if got := r.tool(t, ann, "update_basket", `{"store":"`+north+`","lines":[`+lines+`]}`); !got.isError {
		t.Errorf("too many: %q", got.said)
	}
}

func TestAChangeThatStopsPartwayStillAnswersForEachLine(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	r.yandex.FailNext("/api/v1/cart", 401)
	out, got := ask[updateOut](t, r, "update_basket", bowl(""))
	if out.Results[0].Result != shop.Unclear || out.Problem == "" || !strings.Contains(got.said, "stopped partway") {
		t.Errorf("%q %+v", got.said, out)
	}
}

func TestAChangedOrRemovedLineSaysWhatItHeldBefore(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	added := addMilk(t, r, 3)
	if was := added.Results[0].QuantityBefore; was != nil {
		t.Errorf("an added line held %d before", *was)
	}
	line := added.Results[0].Line
	for _, step := range []struct {
		to, was int
		said    string
	}{
		{1, 3, "CHANGED, the line holds 1, before it held 3."},
		{0, 1, "REMOVED, the line holds 0, before it held 1."},
	} {
		out, got := ask[updateOut](t, r, "update_basket",
			`{"store":"green_crate","lines":[{"line":"`+line+`","quantity":`+strconv.Itoa(step.to)+`}]}`)
		if was := out.Results[0].QuantityBefore; was == nil || *was != step.was || !strings.Contains(got.said, step.said) {
			t.Errorf("to %d: %q %s", step.to, got.said, got.raw)
		}
	}
}

func TestAnUnchangedLineWithAReasonPointsToIt(t *testing.T) {
	t.Parallel()
	said := outcomeSaid(0, lineResult{Result: shop.Unchanged, Untrusted: lineResultText{Reason: "why"}})
	wantAll(t, said, "reason is under untrusted")
}

func TestAWeighedItemsCountIsSaidInGrams(t *testing.T) {
	t.Parallel()
	said := outcomeSaid(0, lineResult{Result: shop.Changed, Quantity: new(3), QuantityBefore: new(1), stepGrams: 500})
	wantAll(t, said, "holds 1500 g (3 steps of 500 g)", "before it held 500 g")
}
