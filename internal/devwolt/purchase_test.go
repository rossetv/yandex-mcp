package devwolt

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func orderBody() string {
	return `{"venue_id":"` + northside + `","currency":"EUR","end_amount":1234,"client_pre_estimate":"20-30","items":[{"id":"` + milk + `","count":2,"end_amount":298}]}`
}

func TestPurchaseConfirmsAndEntersTheHistory(t *testing.T) {
	e := newEnv(t)
	code, out := e.authed("POST", "/v2/purchases", orderBody())
	res, _ := out["results"].(map[string]any)
	if code != 200 || res["status"] != "received" || res["amount"] != float64(1234) {
		t.Fatalf("answer = %d %v", code, out)
	}
	if len(e.s.Purchases()) != 1 || len(e.s.orders) != 1 {
		t.Fatalf("%d purchases, %d orders", len(e.s.Purchases()), len(e.s.orders))
	}
}

func TestPurchaseModesAnswerWithoutAnOrder(t *testing.T) {
	for mode, want := range map[PurchaseMode]int{PurchaseCardConfirmation: 200, PurchaseRefused: 422} {
		e := newEnv(t)
		e.s.SetPurchaseMode(mode)
		code, out := e.authed("POST", "/v2/purchases", orderBody())
		if code != want || out["results"] != nil || len(e.s.orders) != 0 {
			t.Fatalf("mode %d: %d %v, %d orders", mode, code, out, len(e.s.orders))
		}
	}
}

func TestPurchaseTimeoutModeNeverAnswers(t *testing.T) {
	e := newEnv(t)
	e.s.SetPurchaseMode(PurchaseTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", e.url+"/v2/purchases", strings.NewReader(orderBody()))
	req.Header.Set("Authorization", "Bearer "+e.tok)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
		t.Fatal("answered")
	}
	if len(e.s.Purchases()) != 1 {
		t.Fatal("the request did not arrive")
	}
}

func TestConsentCheckAsksForTheWordsSet(t *testing.T) {
	e := newEnv(t)
	e.s.RequireConsent("Accept the terms")
	_, out := e.authed("POST", "/v1/post-checkout-config", `{"venue_id":"`+northside+`"}`)
	if got, _ := out["required_consents"].([]any); len(got) != 1 {
		t.Fatalf("answer = %v", out)
	}
}

func TestOrdersAndPurchasesKeepOnlyTheNewest(t *testing.T) {
	e := newEnv(t)
	var last string
	for i := 0; i < maxKept+20; i++ {
		last = e.s.AddOrder(northside, map[string]int{milk: 1}, "", time.Now())
		e.s.desk.mu.Lock()
		e.s.desk.received = append(e.s.desk.received, []byte("x"))
		e.s.desk.mu.Unlock()
	}
	if code, _ := e.authed("POST", "/v2/purchases", orderBody()); code != 200 {
		t.Fatalf("purchase answered %d", code)
	}
	if n := len(e.s.Purchases()); n != maxKept {
		t.Fatalf("kept %d purchases, want %d", n, maxKept)
	}
	if n := len(e.s.orders); n != maxKept {
		t.Fatalf("kept %d orders, want %d", n, maxKept)
	}
	if e.s.orders[len(e.s.orders)-2].id != last {
		t.Fatalf("the newest orders were not the ones kept")
	}
}

const (
	apples    = "975728d07beab410c9a8a69b"
	halfAKilo = `{"count":1,"purchased_weight_in_grams":500,"weighted_item_input_type":"grams","price_per_kg":329,"grams_per_step":100}`
)

func TestCheckoutHoldsAFifthMoreForAWeighedLineOnlyUnderItsOwnName(t *testing.T) {
	e := newEnv(t)
	e.authed("POST", "/order-xp/v1/baskets", basketBody(`{"id":"`+apples+`","name":"x","count":1,"options":[],"price":165,"weighted_item_info":{"count":1,"purchased_weight_in_grams":500}}`))
	payable := func(weight string) (int, float64) {
		code, out := e.authed("POST", "/order-xp/web/v2/pages/checkout",
			`{"purchase_plan":{"venue":{"id":"`+northside+`"},"menu_items":[{"id":"`+apples+`","end_amount":165,`+weight+`}]}}`)
		amount, _ := out["payable_amount"].(float64)
		return code, amount
	}
	_, without := payable(`"weighted_item_info":` + halfAKilo)
	if _, with := payable(`"weighted":` + halfAKilo); with != without+33 {
		t.Errorf("payable %v with the weight, %v without", with, without)
	}
	if code, _ := payable(`"weighted":{"count":1,"purchased_weight_in_grams":500}`); code != 400 {
		t.Errorf("part of a weight: status %d", code)
	}
}

func TestAPurchaseOfAWeighedItemNeedsItsWholeWeight(t *testing.T) {
	e := newEnv(t)
	for weight, want := range map[string]int{
		halfAKilo: 200, `null`: 400, `{"count":1,"purchased_weight_in_grams":500}`: 400,
		strings.Replace(halfAKilo, `"grams"`, `"number_of_items"`, 1): 400,
	} {
		code, _ := e.authed("POST", "/v2/purchases", `{"venue_id":"`+northside+`","currency":"EUR","items":[{"id":"`+apples+`","count":1,"end_amount":165,"weighted_item_info":`+weight+`}]}`)
		if code != want {
			t.Errorf("%s: status %d, want %d", weight, code, want)
		}
	}
}

func TestHistoryTotalIsWhatCheckoutChargedForAWeighedAndASmallOrder(t *testing.T) {
	e := newEnv(t)
	basket := basketBody(lineJSON(milk, 1, `,"price":149`) + `,{"id":"` + apples + `","name":"x","count":1,"options":[],"price":165,"weighted_item_info":{"count":1,"purchased_weight_in_grams":500}}`)
	if code, _ := e.authed("POST", "/order-xp/v1/baskets", basket); code != 200 {
		t.Fatalf("basket write = %d", code)
	}
	_, out := e.authed("POST", "/order-xp/web/v2/pages/checkout", `{"purchase_plan":{"venue":{"id":"`+northside+`"}}}`)
	payable := out["payable_amount"]
	body := `{"venue_id":"` + northside + `","currency":"EUR","items":[{"id":"` + milk + `","count":1,"end_amount":149},` +
		`{"id":"` + apples + `","count":1,"end_amount":165,"weighted_item_info":` + halfAKilo + `}]}`
	if code, _ := e.authed("POST", "/v2/purchases", body); code != 200 {
		t.Fatalf("purchase = %d", code)
	}
	_, list := e.authed("GET", "/order-xp/web/v1/pages/orders", "")
	o := list["orders"].([]any)[0].(map[string]any)
	if got := o["telemetry"].(map[string]any)["end_amount"]; got != payable {
		t.Fatalf("history total %v, checkout %v", got, payable)
	}
	w := o["items"].([]any)[1].(map[string]any)["weighted_item_info"].(map[string]any)
	if w["purchased_weight_in_grams"] != float64(500) {
		t.Fatalf("weighed line = %v", w)
	}
}

func TestAddOrderTakesGramsForAnItemSoldByWeight(t *testing.T) {
	e := newEnv(t)
	e.s.AddOrder(northside, map[string]int{apples: 500}, "", time.Now())
	_, list := e.authed("GET", "/order-xp/web/v1/pages/orders", "")
	it := list["orders"].([]any)[0].(map[string]any)["items"].([]any)[0].(map[string]any)
	if it["count"] != float64(1) || it["end_amount"] != float64(165) || it["weighted_item_info"].(map[string]any)["purchased_weight_in_grams"] != float64(500) {
		t.Fatalf("line = %v", it)
	}
}
