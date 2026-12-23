package yandex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/devyandex"
)

const (
	cartTokenA = "Session_id=" + devyandex.SessionA
	cartMilk   = "00000000-0000-4000-8000-000000005001"
	cartEggs   = "00000000-0000-4000-8000-000000005005"
	cartApples = "00000000-0000-4000-8000-000000005002"
)

var cartAt = Point{Lat: 51.1283, Lon: 71.4305}

var cartCombo = Picks{{"1021", "1211", 1}, {"1022", "1221", 1}, {"1023", "1231", 1}}

func cartFake(t *testing.T) (*Client, *devyandex.Server) {
	t.Helper()
	fake := devyandex.New()
	return testClient(t, fake.ServeHTTP), fake
}

// cartAnswers is a client of a Yandex that answers each "METHOD path" with a fixed status and body, and
// notes what was asked.
func cartAnswers(t *testing.T, answers map[string]string) (*Client, *[]string) {
	t.Helper()
	var mu sync.Mutex
	asked := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		key := r.Method + " " + r.URL.Path
		mu.Lock()
		*asked = append(*asked, key+" "+string(body))
		mu.Unlock()
		a, ok := answers[key]
		if !ok {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		if status, rest, found := strings.Cut(a, " "); found && status == "400" {
			w.WriteHeader(http.StatusBadRequest)
			a = rest
		} else if a == "204" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.WriteString(w, a)
	}))
	t.Cleanup(srv.Close)
	return New(testHost, WithBaseURL(srv.URL), WithPace(1000, 1000)), asked
}

func cartAdd(t *testing.T, c *Client, slug string, kind Kind, item string, quantity int, picks Picks) string {
	t.Helper()
	id, _, err := c.AddLine(context.Background(), cartTokenA, cartAt, slug, kind, item, quantity, picks)
	if err != nil {
		t.Fatalf("adding %s: %v", item, err)
	}
	return id
}

func cartSent(fake *devyandex.Server, method string) (bodies, queries []string) {
	for _, call := range fake.Calls() {
		if call.Method == method {
			bodies, queries = append(bodies, string(call.Body)), append(queries, call.Query)
		}
	}
	return bodies, queries
}

func TestCartAddSendsADishByNumberAndAProductByItsString(t *testing.T) {
	t.Parallel()
	c, fake := cartFake(t)
	ctx := context.Background()
	// Picks out of order, to be sent sorted and in both lists.
	_, dish, err := c.AddLine(ctx, cartTokenA, cartAt, "paper_lantern_north", KindRestaurant, "1002", 1,
		Picks{cartCombo[2], cartCombo[0], cartCombo[1]})
	if err != nil {
		t.Fatal(err)
	}
	cartAdd(t, c, "green_crate", KindShop, cartMilk, 2, nil)

	bodies, queries := cartSent(fake, http.MethodPost)
	var adds []string
	for i, b := range bodies {
		if strings.Contains(b, "item_id") {
			adds = append(adds, b)
			for _, want := range []string{"latitude=51.1283", "longitude=71.4305", "screen=menu", "shippingType=delivery",
				"soft_multi=true", "is_delivery_without_address=false", "autoTranslate=false"} {
				if !strings.Contains(queries[i], want) {
					t.Errorf("an add's query lacks %s: %s", want, queries[i])
				}
			}
		}
	}
	want := []string{
		`{"item_id":1002,"quantity":1,"place_slug":"paper_lantern_north","place_business":"restaurant","item_options":[` +
			`{"group_id":1021,"group_options":[1211],"modifiers":[{"option_id":1211,"quantity":1}]},` +
			`{"group_id":1022,"group_options":[1221],"modifiers":[{"option_id":1221,"quantity":1}]},` +
			`{"group_id":1023,"group_options":[1231],"modifiers":[{"option_id":1231,"quantity":1}]}]}`,
		`{"item_id":"` + cartMilk + `","quantity":2,"place_slug":"green_crate","place_business":"shop"}`,
	}
	if !slices.Equal(adds, want) {
		t.Errorf("sent %q", adds)
	}
	if dish == nil || len(dish.Lines) != 1 || dish.Lines[0].ItemID != "1002" || !dish.Lines[0].Picks.Equal(cartCombo) || len(dish.Lines[0].PickNames) != 3 {
		t.Errorf("the add's basket = %+v", dish)
	}
}

func TestCartChangeSendsThePicksWholeWithTheQuantity(t *testing.T) {
	t.Parallel()
	c, fake := cartFake(t)
	id := cartAdd(t, c, "paper_lantern_north", KindRestaurant, "1002", 1, cartCombo)
	got, err := c.ChangeLine(context.Background(), cartTokenA, cartAt, "paper_lantern_north", id, 3, cartCombo)
	if err != nil || got == nil || len(got.Lines) != 1 || got.Lines[0].ID != id || got.Lines[0].Quantity != 3 || !got.Lines[0].Picks.Equal(cartCombo) {
		t.Fatalf("basket=%+v err=%v", got, err)
	}
	bodies, queries := cartSent(fake, http.MethodPut)
	if len(bodies) != 1 || strings.Count(bodies[0], `"group_id"`) != 3 || !strings.Contains(queries[0], "placeSlug=paper_lantern_north") {
		t.Errorf("sent %q %q", bodies, queries)
	}
}

func TestCartRefusesAQuantityBelowOneAndIdsThatAreNotNumbers(t *testing.T) {
	t.Parallel()
	c, asked := cartAnswers(t, nil)
	ctx := context.Background()
	for _, q := range []int{0, -1} {
		if _, _, err := c.AddLine(ctx, cartTokenA, cartAt, "a-shop", KindShop, cartMilk, q, nil); !errors.Is(err, ErrQuantity) {
			t.Errorf("add %d: %v", q, err)
		}
		if _, err := c.ChangeLine(ctx, cartTokenA, cartAt, "a-shop", "12", q, nil); !errors.Is(err, ErrQuantity) {
			t.Errorf("change %d: %v", q, err)
		}
	}
	_, _, errDish := c.AddLine(ctx, cartTokenA, cartAt, "a-place", KindRestaurant, cartMilk, 1, nil)
	_, _, errPick := c.AddLine(ctx, cartTokenA, cartAt, "a-place", KindRestaurant, "7", 1, Picks{{"07", "1", 1}})
	errLine := c.RemoveLine(ctx, cartTokenA, cartAt, "a-place", "disabled-items")
	errEmpty := c.EmptyCart(ctx, cartTokenA, cartAt, "")
	for _, err := range []error{errDish, errPick, errLine, errEmpty} {
		if !errors.Is(err, ErrInvalidID) {
			t.Errorf("err = %v", err)
		}
	}
	if len(*asked) != 0 {
		t.Errorf("sent %q", *asked)
	}
}

func TestCartRemovingAndEmptyingLeaveTheOtherStoresBasket(t *testing.T) {
	t.Parallel()
	c, _ := cartFake(t)
	ctx := context.Background()
	milk := cartAdd(t, c, "green_crate", KindShop, cartMilk, 1, nil)
	cartAdd(t, c, "green_crate", KindShop, cartEggs, 1, nil)
	cartAdd(t, c, "paper_lantern_north", KindRestaurant, "1001", 1, nil)
	lines := func(slug string) int {
		t.Helper()
		got, err := c.Cart(ctx, cartTokenA, cartAt, slug)
		if err != nil {
			t.Fatal(err)
		}
		return len(got.Lines)
	}
	if err := c.RemoveLine(ctx, cartTokenA, cartAt, "green_crate", milk); err != nil || lines("green_crate") != 1 {
		t.Fatalf("remove: %v", err)
	}
	if err := c.EmptyCart(ctx, cartTokenA, cartAt, "green_crate"); err != nil {
		t.Fatal(err)
	}
	if lines("green_crate") != 0 || lines("paper_lantern_north") != 1 {
		t.Errorf("shop=%d restaurant=%d", lines("green_crate"), lines("paper_lantern_north"))
	}
	empty, err := c.Cart(ctx, cartTokenA, cartAt, "blue_door")
	if err != nil || len(empty.Lines) != 0 || empty.Total.Amount != 0 {
		t.Errorf("a store with no basket: %+v %v", empty, err)
	}
}

func TestCartEmptyingThatRemovedNothingIsAnError(t *testing.T) {
	t.Parallel()
	for body, want := range map[string]func(error) bool{
		`{"cart":{"place_slug":"a-shop","items":[{"id":1}]}}`: func(err error) bool { return errors.Is(err, ErrNotEmptied) },
		// No basket in the answer says nothing about the basket.
		`{}`: func(err error) bool { return err != nil },
	} {
		c, _ := cartAnswers(t, map[string]string{"DELETE /api/v2/cart": "204", "POST /eats/v1/cart/v2/full-carts": body})
		if err := c.EmptyCart(context.Background(), cartTokenA, cartAt, "a-shop"); !want(err) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestCartListCountsWhatWasOrderedAndNotTheBag(t *testing.T) {
	t.Parallel()
	c, _ := cartFake(t)
	cartAdd(t, c, "green_crate", KindShop, cartMilk, 2, nil)
	cartAdd(t, c, "green_crate", KindShop, cartApples, 1, nil)
	cartAdd(t, c, "paper_lantern_north", KindRestaurant, "1001", 1, nil)
	got, err := c.Carts(context.Background(), cartTokenA, cartAt)
	if err != nil || len(got) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	shop, dishes := got[0], got[1]
	if shop.Slug != "green_crate" || shop.Kind != KindShop || shop.Lines != 2 || shop.CartID == "" || shop.Name == "" ||
		shop.Cost.Amount <= 0 || shop.Cost.Currency != "KZT" {
		t.Errorf("shop = %+v", shop)
	}
	if dishes.Slug != "paper_lantern_north" || dishes.Kind != KindRestaurant || dishes.Lines != 1 {
		t.Errorf("restaurant = %+v", dishes)
	}
}

// cartBill is a basket as Yandex words one: a bag and the delivery among the charges, the bag again
// among the additional payments, and the service fee on its own.
func cartBill(total, bag string) string {
	return `{"cart":{"id":"c1","revision":4,"place_slug":"a-shop",
		"country":{"code":"KZ","currency":{"code":"KZT","sign":"₸"}},
		"place":{"name":"A Shop","slug":"a-shop","brand_slug":"a","business":"shop"},
		"items":[
		 {"id":1000000000001,"item_id":0,"public_id":"p-1","name":"Plums","quantity":3,"decimal_price":"600.50","decimal_promo_price":"150.25",
		  "subtotal":"1801.50","promo_subtotal":"450.75","item_options":[],
		  "place_menu_item":{"available":true,"in_stock":2,"is_catch_weight":true,"weight_data":{"price_per_kg":"400","quantim_value_g":500}}},
		 {"id":2,"item_id":0,"public_id":"p-2","name":"Kefir","quantity":1,"decimal_price":"500","subtotal":"500",
		  "place_menu_item":{"available":false,"adult":true,"labels":["need_verification"]}}],
		"charges":[{"title":"A bag","cost":"` + bag + `","type":"delivery"},{"title":"Courier","cost":"1 500,50 $SIGN$$CURRENCY$","type":"delivery"}],
		"additional_payments":[{"amount":{"amount":"50 $SIGN$$CURRENCY$"},"title":{"text":"A bag"},"type":"delivery_fee"}],
		"expenses_holding":{"title":"Running the service","holding_amount":1000,"description":"d"},
		"decimal_subtotal":"2326.50","decimal_delivery_fee":"1500.5","decimal_discount":"10","decimal_total":"` + total + `",
		"requirements":{"min_order_cost":1500,"violated_constraints":[{"type":"min_order_cost","title":"Minimum order","violation_message":"Add more"}]}}}`
}

func cartRead(t *testing.T, body string) (Cart, []string, error) {
	t.Helper()
	c, asked := cartAnswers(t, map[string]string{"POST /eats/v1/cart/v2/full-carts": body})
	got, err := c.Cart(context.Background(), cartTokenA, cartAt, "a-shop")
	return got, *asked, err
}

func cartKZT(minor int64) Money { return Money{minor, "KZT"} }

func TestCartListReadsTheWholeCostAndCountsNoBagAndNoLavka(t *testing.T) {
	t.Parallel()
	c, _ := cartAnswers(t, map[string]string{
		"POST /eats/v1/cart/v2/multi-carts": `{"carts":[
			{"cart_id":"c1","place_slug":"lavka_x","place_business":"shop"},
			{"cart_id":"c2","place_slug":"a-store","place_business":"store"},
			{"cart_id":"c3","place_slug":"a-shop","place_business":"shop","items":[{"id":1},{"id":2}],
			 "items_cost_decimal":"5000","promo_subtotal_decimal":"1000","country":{"currency":{"code":"KZT"}}}]}`,
		"POST /eats/v1/cart/v2/full-carts": `{"cart":{"items":[{"id":1}]}}`,
	})
	got, err := c.Carts(context.Background(), cartTokenA, cartAt)
	want := []CartSummary{{Slug: "a-shop", Kind: KindShop, CartID: "c3", Lines: 1, Cost: cartKZT(500000)}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v %v", got, err)
	}
}

func TestCartBillIsReadExactly(t *testing.T) {
	t.Parallel()
	got, asked, err := cartRead(t, cartBill("3491.25", "50 $SIGN$$CURRENCY$"))
	if err != nil {
		t.Fatal(err)
	}
	want := Cart{ID: "c1", Revision: "4", Slug: "a-shop", Kind: KindShop, Brand: "a", StoreName: "A Shop", Currency: "KZT",
		Lines: []CartLine{
			{ID: "1000000000001", ItemID: "p-1", Name: "Plums", Quantity: 3, UnitPrice: cartKZT(15025), Total: cartKZT(45075),
				Weight: &Weight{StepGrams: 500, PerKg: cartKZT(40000)}},
			{ID: "2", ItemID: "p-2", Name: "Kefir", Quantity: 1, UnitPrice: cartKZT(50000), Total: cartKZT(50000), Adult: true, NeedsDocs: true},
		},
		Charges: []Charge{{"A bag", cartKZT(5000), ChargeOther}, {"Courier", cartKZT(150050), ChargeDelivery},
			{"Running the service", cartKZT(100000), ChargeService}},
		Subtotal: cartKZT(95075), Delivery: cartKZT(150050), Discount: cartKZT(1000), Total: cartKZT(349125), MinOrder: cartKZT(150000),
		Violations: []string{"Add more", "Only 2 of Plums left"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if len(asked) != 1 {
		t.Errorf("asked %q", asked)
	}
}

func TestCartBillThatDoesNotAddUpKeepsYandexsTotalAndSaysSo(t *testing.T) {
	t.Parallel()
	for total, rest := range map[string]int64{"3507": 1575, "3407": -8425} {
		got, _, err := cartRead(t, cartBill(total, "50 $SIGN$$CURRENCY$"))
		if err != nil || len(got.Charges) != 4 {
			t.Fatalf("%s: %+v %v", total, got.Charges, err)
		}
		want := Charge{"Not itemised by Yandex", cartKZT(rest), ChargeOther}
		if exact, _ := ParseMoney(total, "KZT"); got.Total != exact || got.Charges[3] != want {
			t.Errorf("%s: total=%v charge=%+v", total, got.Total, got.Charges[3])
		}
	}
}

func TestCartChargeIsReadOnlyFromItsTemplate(t *testing.T) {
	t.Parallel()
	const tpl = " $SIGN$$CURRENCY$"
	for text, want := range map[string]int64{"50" + tpl: 5000, "1000" + tpl: 100000, "12 345" + tpl: 1234500,
		"1\u00a0000" + tpl: 100000, "1\u202f000.5" + tpl: 100050, "0,05\u00a0$SIGN$$CURRENCY$": 5,
		"1,500.00" + tpl: 150000, "1.500,5" + tpl: 150050, "12,345,678.90" + tpl: 1234567890, "1 500,00" + tpl: 150000} {
		if got, err := cartAmount(text, "KZT"); err != nil || got != cartKZT(want) {
			t.Errorf("%q: %v %v", text, got, err)
		}
	}
	// A comma or a point before three digits may mark thousands or decimals.
	for _, text := range []string{"", "50", "50 ₸", "free" + tpl, "-50" + tpl, "10 00" + tpl, "50" + tpl + " x", "0.001" + tpl,
		"1,500" + tpl, "1.500" + tpl, "1 500,000" + tpl, "1,500,000" + tpl, "1.500.00" + tpl, "1,50.00" + tpl, "50.0000" + tpl} {
		if got, err := cartAmount(text, "KZT"); err == nil {
			t.Errorf("%q was read as %v", text, got)
		}
	}
}

func TestCartChargeThatCannotBeReadIsLeftToTheUnitemisedRest(t *testing.T) {
	t.Parallel()
	body := strings.Replace(cartBill("3491.25", "1,500 $SIGN$$CURRENCY$"), `"holding_amount":1000`, `"holding_amount":"free"`, 1)
	got, _, err := cartRead(t, body)
	want := []Charge{{"Courier", cartKZT(150050), ChargeDelivery}, {"Not itemised by Yandex", cartKZT(105000), ChargeOther}}
	if err != nil || got.Total != cartKZT(349125) || !slices.Equal(got.Charges, want) {
		t.Errorf("total=%v charges=%+v %v", got.Total, got.Charges, err)
	}
	if got, _, err := cartRead(t, cartBill("1,500", "50 $SIGN$$CURRENCY$")); err == nil {
		t.Errorf("a basket with an unreadable total was read: %v", got.Total)
	}
}

func TestCartRefusalsKeepYandexsCodeAndWords(t *testing.T) {
	t.Parallel()
	c, asked := cartAnswers(t, map[string]string{"PUT /api/v1/cart/12": `400 {"domain":"UserData","code":116,"err":"Too many of one item"}`})
	_, err := c.ChangeLine(context.Background(), cartTokenA, cartAt, "a-shop", "12", 999, nil)
	var refusal *StatusError
	if !errors.As(err, &refusal) || refusal.Code != "116" || refusal.Words() != "Too many of one item" || len(*asked) != 1 {
		t.Errorf("err=%v asked=%q", err, *asked)
	}

	fake, _ := cartFake(t)
	two := append(Picks{{"1021", "1212", 1}}, cartCombo...)
	_, _, err = fake.AddLine(context.Background(), cartTokenA, cartAt, "paper_lantern_north", KindRestaurant, "1002", 1, two)
	if !errors.As(err, &refusal) || refusal.Status != 400 || !strings.Contains(refusal.Words(), "group 1021") {
		t.Errorf("err=%v", err)
	}
}

func TestCartSaysWhenYandexCountsTheGoodsUnderTheMinimum(t *testing.T) {
	t.Parallel()
	for written, under := range map[string]bool{`549.25`: true, `"100"`: true, `0`: false, `"0.00"`: false, `null`: false, `"much"`: false} {
		body := strings.Replace(cartBill("3491.25", "50 $SIGN$$CURRENCY$"), `"min_order_cost":1500,`,
			`"min_order_cost":1500,"sum_to_min_order":`+written+`,`, 1)
		got, _, err := cartRead(t, body)
		if err != nil || got.UnderMinimum != under {
			t.Errorf("%s: under=%v %v", written, got.UnderMinimum, err)
		}
	}
}

// A combo's shape was not recorded, so it is only known to be there.
func TestCartSaysThatItHoldsAComboItCannotShow(t *testing.T) {
	t.Parallel()
	const title = "Includes a combo this server cannot show"
	with := strings.Replace(cartBill("3507", "50 $SIGN$$CURRENCY$"), `"items":[`, `"combos":[{"made_up":1}],"items":[`, 1)
	got, _, err := cartRead(t, with)
	if err != nil || !got.Combos || !slices.Contains(got.Charges, Charge{title, cartKZT(1575), ChargeOther}) {
		t.Errorf("beside lines: %v %v %+v", err, got.Combos, got.Charges)
	}
	alone := `{"cart":{"id":"c1","combos":[{"made_up":1}],"items":[],"decimal_total":"900",
		"country":{"currency":{"code":"KZT"}},"place":{"business":"restaurant"}}}`
	got, _, err = cartRead(t, alone)
	if err != nil || !got.Combos || got.Total != cartKZT(90000) || !slices.Equal(got.Charges, []Charge{{title, cartKZT(90000), ChargeOther}}) {
		t.Errorf("alone: %v %+v", err, got)
	}
	for _, none := range []string{`[]`, `null`, `{}`} {
		got, _, err = cartRead(t, strings.Replace(with, `[{"made_up":1}]`, none, 1))
		if err != nil || got.Combos {
			t.Errorf("combos %s: %v %v", none, err, got.Combos)
		}
	}
	c, _ := cartAnswers(t, map[string]string{"DELETE " + pathCarts: `{}`, "POST /eats/v1/cart/v2/full-carts": alone})
	if err := c.EmptyCart(context.Background(), cartTokenA, cartAt, "a-shop"); !errors.Is(err, ErrNotEmptied) {
		t.Errorf("a combo left behind: %v", err)
	}
}
