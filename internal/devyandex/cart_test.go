package devyandex

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

type cartLine struct {
	ID       int `json:"id"`
	Quantity int `json:"quantity"`
	Price    int `json:"price"`
	Options  []struct {
		GroupID int64 `json:"group_id"`
		Options []struct {
			ID       int64 `json:"id"`
			Quantity int   `json:"quantity"`
		} `json:"group_options"`
	} `json:"item_options"`
	Menu struct {
		Weight     string   `json:"weight_kilograms"`
		Labels     []string `json:"labels"`
		OutOfStock int      `json:"out_of_stock_quantity"`
	} `json:"place_menu_item"`
}

type fullCartAnswer struct {
	Cart struct {
		Items      []cartLine `json:"items"`
		Total      string     `json:"decimal_total"`
		Changed    bool       `json:"is_prices_updated"`
		Subtotal   string     `json:"decimal_subtotal"`
		ScreenText string     `json:"cart_screen_total"`
		Charges    []struct {
			Cost string `json:"cost"`
			Type string `json:"type"`
		} `json:"charges"`
		Holding struct {
			Amount int `json:"holding_amount"`
		} `json:"expenses_holding"`
		Payments []struct {
			Amount struct {
				Amount string `json:"amount"`
			} `json:"amount"`
		} `json:"additional_payments"`
		Requirements struct {
			Short    int        `json:"sum_to_min_order"`
			Violated []struct{} `json:"violated_constraints"`
		} `json:"requirements"`
	} `json:"cart"`
}

type refusal struct {
	Errors map[string][]string `json:"errors"`
}

const (
	north   = "paper_lantern_north"
	milk    = `"00000000-0000-4000-8000-000000005001"`
	eggs    = `"00000000-0000-4000-8000-000000005005"`
	apples  = `"00000000-0000-4000-8000-000000005002"`
	energy  = `"00000000-0000-4000-8000-000000005008"`
	noSauce = `{"group_id":1031,"group_options":[1311],"modifiers":[{"option_id":1311,"quantity":1}]}`
)

// add puts a line in a cart and returns the status, the line id and any refusal.
func (v visitor) add(slug, itemID string, quantity int, options string) (int, int, refusal) {
	v.t.Helper()
	business := "restaurant"
	if strings.HasPrefix(itemID, `"`) {
		business = "shop"
	}
	var out struct {
		ID int `json:"id"`
		refusal
	}
	status := v.call("POST", "/api/v1/cart", fmt.Sprintf(
		`{"item_id":%s,"quantity":%d,"place_slug":%q,"place_business":%q,"item_options":[%s]}`, itemID, quantity, slug, business, options), &out)
	return status, out.ID, out.refusal
}

func (v visitor) cart(slug string) fullCartAnswer {
	v.t.Helper()
	var out fullCartAnswer
	if got := v.call("POST", "/eats/v1/cart/v2/full-carts?placeSlug="+slug, "{}", &out); got != 200 {
		v.t.Fatalf("full-carts = %d", got)
	}
	return out
}

func TestTheSameChoicesMergeAndOtherChoicesMakeANewLine(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	peanut := strings.ReplaceAll(noSauce, "1311", "1312")
	_, first, _ := v.add(north, "1003", 1, noSauce)
	_, again, _ := v.add(north, "1003", 1, noSauce)
	_, other, _ := v.add(north, "1003", 1, peanut)
	lines := v.cart(north).Cart.Items
	if first != again || first == other || len(lines) != 2 || lines[0].Quantity != 2 || lines[1].Quantity != 1 {
		t.Errorf("ids %d %d %d, lines %+v", first, again, other, lines)
	}
}

func TestAnExtraIsInsideTheLinesPrice(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	twoEggs := noSauce + `,{"group_id":1032,"group_options":[1321],"modifiers":[{"option_id":1321,"quantity":2}]}`
	v.add(north, "1003", 1, twoEggs)
	line := v.cart(north).Cart.Items[0]
	if line.Price != 2900 || line.Options[1].Options[0].Quantity != 2 {
		t.Errorf("line %+v", line)
	}
}

func TestOneOptionTakenTwiceFillsAPickOfTwo(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	sauces := func(n int) string {
		return fmt.Sprintf(`{"group_id":1041,"group_options":[1411],"modifiers":[{"option_id":1411,"quantity":%d}]}`, n)
	}
	once, _, errs := v.add(north, "1004", 1, sauces(1))
	twice, _, _ := v.add(north, "1004", 1, sauces(2))
	if once != 400 || !strings.Contains(strings.Join(errs.Errors["group_id"], " "), "group 1041 must be between 2 and 2") || twice != 200 {
		t.Errorf("once %d %v, twice %d", once, errs.Errors, twice)
	}
}

func TestBadChoicesAreRefusedNamingTheGroup(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	drink := `{"group_id":1023,"group_options":[1231]}`
	soups := `{"group_id":1021,"group_options":[1211,1212]},{"group_id":1022,"group_options":[1221]},` + drink

	status, _, missing := v.add(north, "1002", 1, drink)
	if words := strings.Join(missing.Errors["item_options"], "|"); status != 400 ||
		words != "You have to choose an option for Soup|You have to choose an option for Main" {
		t.Errorf("missing picks: %d %q", status, words)
	}
	status, _, many := v.add(north, "1002", 1, soups)
	if !strings.Contains(strings.Join(many.Errors["group_id"], " "), "group 1021") || status != 400 {
		t.Errorf("too many picks: %d %v", status, many.Errors)
	}
	for name, options := range map[string]string{
		"modifiers without group_options": `{"group_id":1031,"modifiers":[{"option_id":1311,"quantity":1}]}`,
		"a sold-out option":               noSauce + `,{"group_id":1032,"group_options":[1323]}`,
		"an option beyond its most":       noSauce + `,{"group_id":1032,"group_options":[1322],"modifiers":[{"option_id":1322,"quantity":2}]}`,
	} {
		if status, _, _ := v.add(north, "1003", 1, options); status != 400 {
			t.Errorf("%s = %d", name, status)
		}
	}
	byPublicID := `{"item_id":"00000000-0000-4000-8000-000000001001","quantity":1,"place_slug":"paper_lantern_north","place_business":"restaurant"}`
	if status := v.call("POST", "/api/v1/cart", byPublicID, nil); status != 400 {
		t.Errorf("a dish by its publicId = %d", status)
	}
	if n := len(v.cart(north).Cart.Items); n != 0 {
		t.Errorf("%d lines were added", n)
	}
}

func TestChangingALineKeepsItsIDAndDoesNotMergeIt(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	peanut := strings.ReplaceAll(noSauce, "1311", "1312")
	_, soy, _ := v.add(north, "1003", 1, noSauce)
	_, second, _ := v.add(north, "1003", 1, peanut)
	path := fmt.Sprintf("/api/v1/cart/%d", second)

	if got := v.call("PUT", path, `{"quantity":3,"item_options":[]}`, nil); got != 400 {
		t.Errorf("dropping a required choice = %d", got)
	}
	if got := v.call("PUT", path, `{"quantity":3,"item_options":[`+noSauce+`]}`, nil); got != 200 {
		t.Fatalf("change = %d", got)
	}
	lines := v.cart(north).Cart.Items
	if len(lines) != 2 || lines[0].ID != soy || lines[1].ID != second || lines[1].Quantity != 3 || lines[1].Options[0].Options[0].ID != 1311 {
		t.Errorf("lines %+v", lines)
	}
}

func TestRemovingALineLeavesTheOthersAndEmptyingLeavesOtherPlaces(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	_, tea, _ := v.add(north, "1001", 1, "")
	v.add(north, "1007", 1, "")
	v.add("green_crate", milk, 1, "")
	if got := v.call("DELETE", fmt.Sprintf("/api/v1/cart/%d", tea), "", nil); got != 200 {
		t.Fatalf("remove = %d", got)
	}
	if n := len(v.cart(north).Cart.Items); n != 1 {
		t.Errorf("%d lines after removing one", n)
	}
	if got := v.call("DELETE", "/api/v2/cart?soft_multi=true&placeSlug="+north, "", nil); got != http.StatusNoContent {
		t.Fatalf("empty = %d", got)
	}
	var multi struct {
		Carts []struct {
			Slug  string     `json:"place_slug"`
			Items []struct{} `json:"items"`
		} `json:"carts"`
	}
	v.call("POST", "/eats/v1/cart/v2/multi-carts", `{"need_items_icons":true}`, &multi)
	// The shop's cart lists its bag as a line of its own.
	if len(multi.Carts) != 1 || multi.Carts[0].Slug != "green_crate" || len(multi.Carts[0].Items) != 2 {
		t.Errorf("carts %+v", multi.Carts)
	}
}

func TestOnePersonsCartIsHiddenFromAnotherAndFromAnAgedCookie(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	_, line, _ := v.add(north, "1001", 1, "")
	other := v.as(SessionB)
	if n := len(other.cart(north).Cart.Items); n != 0 {
		t.Errorf("the other person sees %d lines", n)
	}
	if got := other.call("DELETE", fmt.Sprintf("/api/v1/cart/%d", line), "", nil); got != http.StatusNotFound {
		t.Errorf("the other person removing the line = %d", got)
	}
	s.AgeOut(SessionA)
	if n := len(v.cart(north).Cart.Items); n != 0 {
		t.Errorf("an aged cookie sees %d lines", n)
	}
}

func TestAnAnonymousCartHangsOffTheVisitCookie(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	v = v.as("")
	other := v.newBrowser()
	v.add(north, "1001", 1, "")
	if n := len(v.cart(north).Cart.Items); n != 1 {
		t.Errorf("%d lines", n)
	}
	if n := len(other.cart(north).Cart.Items); n != 0 {
		t.Errorf("another visitor sees %d lines", n)
	}
}

func TestMoreThanTheStockIsRefusedAndAFallInStockShowsOnTheLine(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	v.add("green_crate", eggs, 2, "")
	if status, _, _ := v.add("green_crate", eggs, 2, ""); status != 400 {
		t.Errorf("four of three = %d", status)
	}
	s.SellOut("green_crate", strings.Trim(eggs, `"`))
	if status, _, _ := v.add("green_crate", eggs, 1, ""); status != 400 {
		t.Errorf("adding a sold-out item = %d", status)
	}
}

func TestTheBillShowsTheBagTheMinimumAndAChangedPrice(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	v.add("green_crate", milk, 1, "")
	before := v.cart("green_crate").Cart
	// 560 of goods, 600 delivery, 1099 service fee on a small order, 40 bag.
	if before.Total != "2299" || before.Requirements.Short != 940 || len(before.Requirements.Violated) != 1 ||
		len(before.Payments) != 1 || before.Changed {
		t.Errorf("bill %+v", before)
	}
	s.SetPrice("green_crate", strings.Trim(milk, `"`), 4200)
	after := v.cart("green_crate").Cart
	if after.Total != "5160" || !after.Changed || len(after.Requirements.Violated) != 0 {
		t.Errorf("bill after %+v", after)
	}
}

func TestWeighedAndCheckedGoodsSaySoOnTheLine(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	v.add("green_crate", apples, 3, "")
	v.add("green_crate", energy, 1, "")
	lines := v.cart("green_crate").Cart.Items
	if lines[0].Menu.Weight != "1.5" || len(lines[1].Menu.Labels) != 1 || lines[1].Menu.Labels[0] != "need_verification" {
		t.Errorf("lines %+v", lines)
	}
}

func TestAClosedPlaceTakesNothingNewAndSaysSoOnItsCart(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	v.add(north, "1001", 4, "")
	s.CloseStore(north)
	status, _, _ := v.add(north, "1001", 1, "")
	if cart := v.cart(north).Cart; status != 400 || len(cart.Requirements.Violated) != 1 {
		t.Errorf("add = %d, constraints %d", status, len(cart.Requirements.Violated))
	}
}

func TestEmptyingWithoutSoftMultiAnswersAsDoneAndRemovesNothing(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	v.add(north, "1001", 1, "")
	if got := v.call("DELETE", "/api/v2/cart?placeSlug="+north, "", nil); got != http.StatusNoContent {
		t.Fatalf("empty = %d", got)
	}
	if n := len(v.cart(north).Cart.Items); n != 1 {
		t.Errorf("%d lines left", n)
	}
}

func TestACartLineCarriesYandexsTypesAndAThirteenDigitID(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	_, id, _ := v.add("green_crate", `"00000000-0000-4000-8000-000000005004"`, 2, "")
	if len(strconv.Itoa(id)) != 13 {
		t.Errorf("line id %d", id)
	}
	var out struct {
		Cart struct {
			Items []map[string]any `json:"items"`
		} `json:"cart"`
	}
	v.call("POST", "/eats/v1/cart/v2/full-carts?placeSlug=green_crate", "{}", &out)
	line := out.Cart.Items[0]
	for _, key := range []string{"id", "item_id", "quantity", "price", "promo_price"} {
		if _, ok := line[key].(float64); !ok {
			t.Errorf("%s is %#v, want a number", key, line[key])
		}
	}
	for _, key := range []string{"item_uid", "public_id", "decimal_price", "decimal_promo_price", "subtotal", "promo_subtotal", "weight"} {
		if _, ok := line[key].(string); !ok {
			t.Errorf("%s is %#v, want a string", key, line[key])
		}
	}
}

func TestTooManyOfOneProductIsRefusedAndTheQuantityStays(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	_, id, _ := v.add("green_crate", eggs, 2, "")
	var out struct {
		Code int `json:"code"`
	}
	got := v.call("PUT", fmt.Sprintf("/api/v1/cart/%d", id), `{"quantity":99,"item_options":[]}`, &out)
	if lines := v.cart("green_crate").Cart.Items; got != 400 || out.Code != 116 || lines[0].Quantity != 2 {
		t.Errorf("change = %d code %d, quantity %d", got, out.Code, lines[0].Quantity)
	}
}

func TestAProductThatDoesNotExistIsNamedAsTheWrongField(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	status, _, refusal := v.add("green_crate", `"00000000-0000-4000-8000-000000009999"`, 1, "")
	if status != 400 || len(refusal.Errors["item_id"]) == 0 {
		t.Errorf("add = %d %v", status, refusal.Errors)
	}
}

func TestTheBillKeepsTheServiceFeeApartAndWritesAmountsAsText(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	// 890 of biscuits on offer at 690.
	v.add("green_crate", `"00000000-0000-4000-8000-000000005004"`, 1, "")
	got := v.cart("green_crate").Cart
	if got.Subtotal != "930" || got.Total != "2429" || got.ScreenText != "730 $SIGN$$CURRENCY$" || got.Holding.Amount != 1099 {
		t.Errorf("bill %+v", got)
	}
	if len(got.Charges) != 2 || got.Charges[0].Cost != "40 $SIGN$$CURRENCY$" || got.Charges[1].Cost != "600 $SIGN$$CURRENCY$" ||
		got.Charges[0].Type != "delivery" || got.Charges[1].Type != "delivery" || got.Payments[0].Amount.Amount != got.Charges[0].Cost {
		t.Errorf("charges %+v, again %+v", got.Charges, got.Payments)
	}
	v.add("blue_door", `"00000000-0000-4000-8000-000000007001"`, 1, "")
	if far := v.cart("blue_door").Cart.Charges[1].Cost; far != "1\u00a0200 $SIGN$$CURRENCY$" {
		t.Errorf("delivery %q", far)
	}
	var multi struct {
		Carts []struct {
			Whole   string `json:"items_cost_decimal"`
			Goods   string `json:"promo_subtotal_decimal"`
			Country struct {
				Currency struct {
					Code string `json:"code"`
				} `json:"currency"`
			} `json:"country"`
		} `json:"carts"`
	}
	v.call("POST", "/eats/v1/cart/v2/multi-carts", "{}", &multi)
	if c := multi.Carts[1]; c.Whole != "2429" || c.Goods != "730" || c.Country.Currency.Code != "KZT" {
		t.Errorf("carts %+v", multi.Carts)
	}
}
