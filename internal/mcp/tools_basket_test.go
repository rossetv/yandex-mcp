package mcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func viewOf(t *testing.T, r *shopRig, email, args string) viewOut {
	t.Helper()
	got := r.tool(t, email, "view_baskets", args)
	var out viewOut
	if err := json.Unmarshal(got.raw, &out); err != nil || got.isError {
		t.Fatalf("%q %v", got.said, err)
	}
	return out
}

func storesOf(v viewOut) string {
	var slugs []string
	for _, b := range v.Baskets {
		slugs = append(slugs, b.Slug)
	}
	return strings.Join(slugs, " ")
}

func TestViewBasketsShowsYandexsBillTheChoicesAndTheStoresCheckout(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	addMilk(t, r, 2)
	ask[updateOut](t, r, "update_basket", bowl(`,{"group":"1032","option":"1322","count":1}`))
	view, got := ask[viewOut](t, r, "view_baskets", `{}`)
	if storesOf(view) != "green_crate "+north {
		t.Fatalf("%q", storesOf(view))
	}
	shop, dish := view.Baskets[0], view.Baskets[1]
	if shop.Subtotal.Amount != "1120.00" || shop.Total == nil || len(shop.Charges) == 0 || shop.Link != "https://yandex.example.com/checkout?placeSlug=green_crate" {
		t.Errorf("%+v", shop)
	}
	line := dish.Lines[0]
	if line.Quantity != 1 || line.Total.Amount != "2650.00" || len(line.Options) != 2 || line.Options[1].Adds.Amount != "150.00" || line.Options[1].Untrusted.Name != "Nori" {
		t.Errorf("%+v", line)
	}
	wantUnmarked(t, got, "Whole milk", "Nori", "Green Crate Market", "Build your bowl")
	if one := viewOf(t, r, ann, `{"store":"`+north+`"}`); storesOf(one) != north {
		t.Errorf("one store: %q", storesOf(one))
	}
}

func TestOnePersonsBasketIsNeverShownToOrClearedByAnother(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	addMilk(t, r, 1)
	if theirs := viewOf(t, r, bob, `{}`); len(theirs.Baskets) != 0 {
		t.Errorf("bob sees %+v", theirs)
	}
	if theirs := viewOf(t, r, bob, `{"store":"green_crate"}`); len(theirs.Baskets) != 0 {
		t.Errorf("bob sees %+v", theirs)
	}
	if got := r.tool(t, bob, "clear_baskets", `{"all":true}`); got.isError {
		t.Fatal(got.said)
	}
	if mine := viewOf(t, r, ann, `{}`); storesOf(mine) != "green_crate" {
		t.Errorf("ann has %q", storesOf(mine))
	}
}

func TestClearBasketsEmptiesOnlyTheStoresNamed(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	addMilk(t, r, 1)
	ask[updateOut](t, r, "update_basket", bowl(""))
	out, got := ask[clearOut](t, r, "clear_baskets", `{"stores":["green_crate","blue_door"]}`)
	if len(out.Stores) != 2 || !out.Stores[0].Emptied || out.Stores[1].Emptied || out.Stores[1].Reason == "" {
		t.Errorf("%+v", out)
	}
	if !strings.Contains(got.said, "Emptied: green_crate.") || !strings.Contains(got.said, "NOT known to be emptied: blue_door") {
		t.Errorf("said %q", got.said)
	}
	// The name itself is the store's words and stays out of the sentence.
	if name := out.Stores[0].Untrusted.Name; name == "" || strings.Contains(got.said, name) || !strings.Contains(got.said, "under untrusted in stores") {
		t.Errorf("name %q, said %q", name, got.said)
	}
	if left := viewOf(t, r, ann, `{}`); storesOf(left) != north {
		t.Errorf("left %q", storesOf(left))
	}
}

func TestClearBasketsWantsStoresOrAllAndNotBoth(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	addMilk(t, r, 1)
	for _, args := range []string{`{}`, `{"all":true,"stores":["green_crate"]}`} {
		if got := r.tool(t, ann, "clear_baskets", args); !got.isError {
			t.Errorf("%s: %q", args, got.said)
		}
	}
	if left := viewOf(t, r, ann, `{}`); storesOf(left) != "green_crate" {
		t.Errorf("left %q", storesOf(left))
	}
}

func TestAStoreThatDoesNotExistIsSaidToBeNoStore(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	for tool, args := range map[string]string{
		"update_basket": `{"store":"no_such_store","lines":[{"item_id":"1001"}]}`,
		"view_baskets":  `{"store":"no_such_store"}`,
	} {
		if got := r.tool(t, ann, tool, args); !got.isError || !strings.Contains(got.said, "No store with that name") {
			t.Errorf("%s: %q", tool, got.said)
		}
	}
	out, _ := ask[clearOut](t, r, "clear_baskets", `{"stores":["no_such_store"]}`)
	if len(out.Stores) != 1 || out.Stores[0].Emptied || out.Stores[0].Reason != noStoreNamed {
		t.Errorf("clear_baskets: %+v", out)
	}
}

func TestABasketUnderTheStoresMinimumIsSaidWithItsAmounts(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	const short = "goods come to KZT 600.00, this store's minimum is KZT 2000.00, so KZT 1400.00 more is needed"
	out, got := ask[updateOut](t, r, "update_basket", `{"store":"paper_lantern_north","lines":[{"item_id":"1001"}]}`)
	if out.Basket.BelowMinimum != "the "+short {
		t.Errorf("basket %+v", out.Basket)
	}
	wantAll(t, got.said, short)
	_, got = ask[viewOut](t, r, "view_baskets", `{}`)
	wantAll(t, got.said, "paper_lantern_north", short)
	out, got = ask[updateOut](t, r, "update_basket", `{"store":"paper_lantern_north","lines":[{"item_id":"1001","quantity":4}]}`)
	if out.Basket.BelowMinimum != "" || strings.Contains(got.said, "minimum") {
		t.Errorf("over the minimum: %s", got.said)
	}
}

func TestAComboInABasketIsSaidNotToBeListed(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	addMilk(t, r, 1)
	r.editCart(func(cart map[string]any) { cart["items"], cart["combos"] = []any{}, []any{map[string]any{}} })
	view, got := ask[viewOut](t, r, "view_baskets", `{"store":"green_crate"}`)
	if len(view.Baskets) != 1 || view.Baskets[0].NotListed == "" || view.Baskets[0].Total == nil {
		t.Fatalf("%q %+v", got.said, view.Baskets)
	}
	wantAll(t, got.said, "combo", "not listed")
}

func TestAnUnclearClearingIsNotToldAsNoStore(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	r.on(func(w http.ResponseWriter, req *http.Request) bool {
		if req.URL.Path != "/eats/v1/cart/v2/full-carts" {
			return false
		}
		w.WriteHeader(http.StatusInternalServerError)
		return true
	})
	out, _ := ask[clearOut](t, r, "clear_baskets", `{"stores":["no_such_store"]}`)
	if len(out.Stores) != 1 || out.Stores[0].Emptied || out.Stores[0].Reason == noStoreNamed {
		t.Errorf("%+v", out)
	}
}

func TestYandexsUpdatedPricesAreSaidOfTheBasketAndNotOfALine(t *testing.T) {
	t.Parallel()
	r := orderRig(t)
	r.fill(t, ann)
	r.editCart(func(cart map[string]any) { cart["is_prices_updated"] = true })
	view, got := ask[viewOut](t, r, "view_baskets", `{}`)
	if view.Baskets[0].PricesNote == "" || view.Baskets[0].Lines[0].HasWarnings {
		t.Errorf("%+v", view.Baskets[0])
	}
	wantAll(t, got.said, "updated prices")
	if strings.Contains(got.said, "line(s)") {
		t.Errorf("counted as a line's problem: %s", got.said)
	}
	q := r.prepare(t, ann, grocer)
	if len(q.Untrusted.Warnings) != 1 || !strings.HasPrefix(q.Untrusted.Warnings[0], "Yandex reports updated prices") {
		t.Errorf("%q", q.Untrusted.Warnings)
	}
}

func TestOneStoreRefusingItsBasketDoesNotHideTheOthers(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	addMilk(t, r, 1)
	ask[updateOut](t, r, "update_basket", bowl(""))
	r.on(func(w http.ResponseWriter, req *http.Request) bool {
		if req.URL.Path != "/eats/v1/cart/v2/full-carts" || req.URL.Query().Get("placeSlug") != "green_crate" {
			return false
		}
		w.WriteHeader(http.StatusBadRequest)
		return true
	})
	view, got := ask[viewOut](t, r, "view_baskets", `{}`)
	if storesOf(view) != north || strings.Join(view.NotShown, " ") != "green_crate" {
		t.Errorf("%s %+v", got.said, view)
	}
	wantAll(t, got.said, "green_crate")
	out, got := ask[clearOut](t, r, "clear_baskets", `{"all":true}`)
	emptied := map[string]bool{}
	for _, s := range out.Stores {
		emptied[s.Store] = s.Emptied
	}
	if len(emptied) != 2 || !emptied[north] || emptied["green_crate"] {
		t.Errorf("%s %+v", got.said, out)
	}
}
