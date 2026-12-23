package wolt

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"testing"
)

func fixtureBytes(t *testing.T, name string) []byte { return []byte(fixture(t, name)) }

func fixtureRequest(t *testing.T) CheckoutRequest {
	t.Helper()
	var f struct {
		Plan struct {
			Items []CheckoutItem `json:"menu_items"`
			Pay   []PaymentRef   `json:"payment_methods"`
		} `json:"purchase_plan"`
	}
	if err := json.Unmarshal(fixtureBytes(t, "checkout_preview_request.json"), &f); err != nil {
		t.Fatal(err)
	}
	return CheckoutRequest{
		Venue:          CheckoutVenue{ID: "8103c4446a50ecfeeda48265", Country: "FIN", Currency: "EUR"},
		Lat:            60.1699,
		Lon:            24.9384,
		DeliveryInfoID: "927c76a4ada7c8ed0fa75d89",
		Items:          f.Plan.Items,
		PaymentMethods: f.Plan.Pay,
		UseCredits:     true,
	}
}

func TestCheckoutRequestMatchesThePagesBody(t *testing.T) {
	got, err := json.Marshal(fixtureRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	var g, w map[string]any
	_ = json.Unmarshal(got, &g)
	_ = json.Unmarshal(fixtureBytes(t, "checkout_preview_request.json"), &w)
	// The real page does not send this one.
	delete(w["purchase_plan"].(map[string]any), "use_promo_surcharge_ids")
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("body differs from the page's:\n got %s", got)
	}
}

func TestCheckoutRequestSendsEmptyListsNotNull(t *testing.T) {
	r := fixtureRequest(t)
	r.PaymentMethods = nil
	r.Items = []CheckoutItem{{ID: "8d3adf81d8bd50a1bfaf646f", Count: 1}}
	b, _ := json.Marshal(r)
	var g struct {
		P struct {
			Pay   json.RawMessage `json:"payment_methods"`
			Items []struct {
				Options, Restrictions json.RawMessage
			} `json:"menu_items"`
		} `json:"purchase_plan"`
	}
	_ = json.Unmarshal(b, &g)
	if string(g.P.Pay) != "[]" || string(g.P.Items[0].Options) != "[]" || string(g.P.Items[0].Restrictions) != "[]" {
		t.Fatalf("got %s", b)
	}
}

func TestCheckoutPreviewParsesWoltsBill(t *testing.T) {
	var path string
	var sent []byte
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.Method + " " + r.URL.Path
		sent, _ = io.ReadAll(r.Body)
		_, _ = w.Write(fixtureBytes(t, "checkout_preview.json"))
	})
	req := fixtureRequest(t)
	req.PaymentMethods = nil
	co, err := c.CheckoutPreview(context.Background(), "tok", req)
	if err != nil {
		t.Fatal(err)
	}
	if path != "POST /order-xp/web/v2/pages/checkout" || len(sent) == 0 {
		t.Fatalf("path %q", path)
	}
	// The explanation row is not an amount and is left out.
	if len(co.Rows) != 6 || co.Rows[0].Label != "Item subtotal" || co.Rows[0].Original.Amount != 596 {
		t.Fatalf("rows %+v", co.Rows)
	}
	last := co.Rows[5]
	if last.Label != "Total" || !last.Bold || last.Amount != (Money{1036, "EUR"}) {
		t.Fatalf("last row %+v", last)
	}
	if len(co.Toasts) != 1 || co.Toasts[0].Type != "SMALL_ORDER_FEE" {
		t.Fatalf("toasts %+v", co.Toasts)
	}
	if co.Total.Amount != 1036 || co.Payable.Amount != 1036 || len(co.Parts) != 1 || co.Parts[0].Type != "card" {
		t.Fatalf("totals %+v", co)
	}
	if co.ID == "" || len(co.PurchaseValidation) == 0 {
		t.Fatal("ids not kept")
	}
	if co.CreditsApplied || co.AgeVerification || co.PurchasingDisabled || co.ScheduledOnly || co.ContinueDisabled {
		t.Fatalf("signals set on a plain bill: %+v", co)
	}
}

func TestCheckoutPreviewSignals(t *testing.T) {
	answer := `{"is_age_verification_required":true,"payable_amount":500,
	 "purchasing_disabled":{"reason":"venue_closed"},
	 "purchase_validation":{"credits_amount":300,"use_token":null},
	 "payment_breakdown":{"total":{"amount":800},"unallocated":{"amount":500},"parts":[]},
	 "delivery_configs":[{"schedule":"time_slot"}],
	 "call_to_action":{"enabled":false}}`
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(answer)) })
	co, err := c.CheckoutPreview(context.Background(), "tok", fixtureRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	if !co.CreditsApplied || !co.AgeVerification || !co.PurchasingDisabled || !co.ScheduledOnly || !co.ContinueDisabled {
		t.Fatalf("%+v", co)
	}
	if co.Total.Amount != 800 || co.Payable.Amount != 500 || co.Unpaid.Amount != 500 {
		t.Fatalf("%+v", co)
	}
}

func TestCheckoutPreviewCreditsOfAnOddShapeStillCount(t *testing.T) {
	answer := `{"payable_amount":500,"purchase_validation":{"credits_amount":"3.00","use_token":null},
	 "payment_breakdown":{"total":{"amount":500},"unallocated":{"amount":0},"parts":[]},
	 "call_to_action":{"enabled":true}}`
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(answer)) })
	co, err := c.CheckoutPreview(context.Background(), "tok", fixtureRequest(t))
	if err != nil || !co.CreditsApplied {
		t.Fatalf("%+v %v", co, err)
	}
	answer = `{"payable_amount":500,"purchase_validation":{"credits_amount":"x","use_token":"t"},
	 "payment_breakdown":{"total":{"amount":500},"unallocated":{"amount":0},"parts":[]},
	 "call_to_action":{"enabled":true}}`
	co, err = c.CheckoutPreview(context.Background(), "tok", fixtureRequest(t))
	if err != nil || !co.CreditsApplied {
		t.Fatalf("%+v %v", co, err)
	}
}

func TestCheckoutPreviewNeedsACurrency(t *testing.T) {
	c := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("called") })
	if _, err := c.CheckoutPreview(context.Background(), "tok", CheckoutRequest{}); err == nil {
		t.Fatal("no error")
	}
}

func TestCheckoutPreviewZeroCreditsAndFalseDisabledMeanNothing(t *testing.T) {
	answer := `{"payable_amount":500,"purchasing_disabled":false,
	 "purchase_validation":{"credits_amount":0,"use_token":null},
	 "payment_breakdown":{"total":{"amount":500},"unallocated":{"amount":0},"parts":[]},
	 "call_to_action":{"enabled":true}}`
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(answer)) })
	co, err := c.CheckoutPreview(context.Background(), "tok", fixtureRequest(t))
	if err != nil {
		t.Fatal(err)
	}
	if co.CreditsApplied || co.PurchasingDisabled || co.DisabledReason != nil {
		t.Fatalf("%+v", co)
	}
}

func TestCheckoutPreviewAbsentOrNullCreditsMeanNoCredits(t *testing.T) {
	for name, validation := range map[string]string{
		"absent":   `{"use_token":null}`,
		"null":     `{"credits_amount":null,"use_token":null}`,
		"zero":     `{"credits_amount":0}`,
		"positive": `{"credits_amount":300}`,
	} {
		answer := `{"payable_amount":500,"purchase_validation":` + validation + `,
		 "payment_breakdown":{"total":{"amount":500},"unallocated":{"amount":0},"parts":[]},
		 "call_to_action":{"enabled":true}}`
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(answer)) })
		co, err := c.CheckoutPreview(context.Background(), "tok", fixtureRequest(t))
		if err != nil {
			t.Fatal(err)
		}
		if want := name == "positive"; co.CreditsApplied != want {
			t.Errorf("%s: CreditsApplied = %v, want %v", name, co.CreditsApplied, want)
		}
	}
}
