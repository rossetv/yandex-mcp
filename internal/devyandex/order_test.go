package devyandex

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

type value struct {
	Value string `json:"value"`
}

type offered struct {
	RequestID string `json:"requestId"`
	Identity  string `json:"offer_identity"`
	Payment   struct {
		Type     string  `json:"type"`
		ID       *string `json:"id"`
		Cost     value   `json:"costForCustomer"`
		Hold     value   `json:"holdingAmount"`
		Cashback *struct {
			Type string `json:"type"`
		} `json:"cashback"`
	} `json:"possiblePayment"`
	Receiving struct {
		Speed string `json:"mappingType"`
	} `json:"orderReceivingType"`
}

type checkoutAnswer struct {
	Offers     []offered `json:"offers"`
	Agreements []struct {
		UID      string `json:"uid"`
		Required bool   `json:"is_required"`
	} `json:"agreements"`
	Asap bool `json:"available_asap"`
}

func savedA() map[string]any {
	a := newPeople()[SessionA].addresses[0]
	a["areas"], a["districts"] = []any{}, []any{}
	return a
}

func (v visitor) checkout(slug string, address map[string]any) (int, checkoutAnswer, []byte) {
	v.t.Helper()
	body, err := json.Marshal(map[string]any{"address": address, "place_slug": slug})
	if err != nil {
		v.t.Fatal(err)
	}
	status, raw, _ := v.send("POST", "/api/v2/cart/go-checkout", "application/json", string(body))
	var out checkoutAnswer
	if status == 200 {
		if err := json.Unmarshal(raw, &out); err != nil {
			v.t.Fatal(err)
		}
	}
	return status, out, raw
}

// standard is the offer a careful client takes: the first card, the usual speed, no points spent.
func standard(t *testing.T, offers []offered) offered {
	t.Helper()
	i := slices.IndexFunc(offers, func(o offered) bool {
		return o.Payment.Type == "card" && o.Receiving.Speed == "delivery" && (o.Payment.Cashback == nil || o.Payment.Cashback.Type == "save_up")
	})
	if i < 0 {
		t.Fatalf("no standard offer in %+v", offers)
	}
	return offers[i]
}

// basket puts a dish in the north restaurant's cart and returns what an order for it would send.
func (v visitor) basket() map[string]any {
	v.t.Helper()
	if status, _, _ := v.add(north, "1001", 4, ""); status != 200 {
		v.t.Fatalf("add = %d", status)
	}
	_, out, _ := v.checkout(north, savedA())
	o := standard(v.t, out.Offers)
	return map[string]any{
		"payment_method_id": 5, "phone": phoneOf(UserA), "change_on": 0, "persons_quantity": 0,
		"payment_information": map[string]any{"type": "card", "id": *o.Payment.ID, "costForCustomer": o.Payment.Hold.Value, "currency": "KZT"},
		"extended_options":    []any{map[string]any{"type": "delivery_options", "leave_at_the_door": false}},
		"payment":             map[string]any{"recently_link_cards": false},
		"place_slug":          north, "address": savedA(), "plus_subscription_toggle_state": false, "request_id": o.RequestID,
	}
}

func (v visitor) order(body map[string]any) (int, string) {
	v.t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		v.t.Fatal(err)
	}
	var out struct {
		Nr string `json:"order_nr"`
	}
	return v.call("POST", "/api/v1/orders", string(raw), &out), out.Nr
}

type awaited struct {
	Nr     string `json:"order_nr"`
	Awaits bool   `json:"awaiting_payment"`
	Cart   *struct {
		ID    string `json:"id"`
		Total string `json:"decimal_total"`
	} `json:"cart"`
}

func (v visitor) awaiting() awaited {
	v.t.Helper()
	var out awaited
	if status := v.call("GET", "/api/v1/orders/awaiting-payment", "", &out); status != 200 {
		v.t.Fatalf("awaiting = %d", status)
	}
	// The last order is given whatever became of it.
	if !out.Awaits {
		return awaited{}
	}
	return out
}

// reading is one payment reading, as "status", with "+screen" while transparentPayment is there.
func (v visitor) reading(nr string) string {
	v.t.Helper()
	var out struct {
		Order struct {
			Payment struct {
				Status string `json:"status"`
			} `json:"payment"`
		} `json:"order"`
		Screen *struct{} `json:"transparentPayment"`
	}
	if status := v.call("POST", "/eats/v1/eats-payments/v1/order/tracking", fmt.Sprintf(`{"order_id":%q}`, nr), &out); status != 200 {
		return fmt.Sprint(status)
	}
	if out.Screen != nil {
		return out.Order.Payment.Status + "+screen"
	}
	return out.Order.Payment.Status
}

func (v visitor) cancel(nr string) int {
	v.t.Helper()
	return v.call("POST", "/api/v2/orders/"+nr+"/cancel", `{"reasonCode":"client.self.did_not_pay"}`, nil)
}

func TestCheckoutWithoutABasketSaysTheCartDoesNotExist(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	status, _, raw := v.checkout(north, savedA())
	if status != 400 || !strings.Contains(string(raw), `"cart not exists"`) {
		t.Errorf("checkout = %d %s", status, raw)
	}
}

func TestTheFirstOfferSpendsPointsUnlessTheOrderIsSwitched(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	v.add(north, "1001", 4, "")
	s.SetCards(SessionA, 2)
	_, out, _ := v.checkout(north, savedA())
	if len(out.Offers) != 10 || out.Offers[0].Payment.Cashback.Type != "use" {
		t.Fatalf("%d offers, first %+v", len(out.Offers), out.Offers[0])
	}
	normal := standard(t, out.Offers)
	s.SetCheckout(Checkout{NormalFirst: true, HoldExtra: 300})
	_, out, _ = v.checkout(north, savedA())
	held := standard(t, out.Offers)
	if out.Offers[0].Payment.Cashback.Type != "save_up" || held.Payment.Cost != normal.Payment.Cost || held.Payment.Hold == held.Payment.Cost {
		t.Errorf("switched offers %+v", out.Offers[:2])
	}
	s.SetCards(SessionA, 0)
	_, out, _ = v.checkout(north, savedA())
	for _, o := range out.Offers {
		if o.Payment.Type != "add_new_card" || o.Payment.ID != nil {
			t.Errorf("without a card: %+v", o.Payment)
		}
	}
}

func TestTheOfferIdentityFollowsThePriceAndNotTheContents(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	v.add(north, "1001", 4, "")
	identity := func() string {
		_, out, _ := v.checkout(north, savedA())
		return standard(t, out.Offers).RequestID
	}
	first := identity()
	// The same price for a different dish.
	s.SetPrice(north, "1007", 600)
	var cart fullCartAnswer
	v.call("POST", "/eats/v1/cart/v2/full-carts?placeSlug="+north, "{}", &cart)
	v.call("DELETE", fmt.Sprintf("/api/v1/cart/%d", cart.Cart.Items[0].ID), "", nil)
	v.add(north, "1007", 4, "")
	_, out, _ := v.checkout(north, savedA())
	swapped := standard(t, out.Offers)
	if _, after, _ := strings.Cut(first, "."); after != swapped.Identity {
		t.Errorf("identity %q then %q", after, swapped.Identity)
	}
	s.SetPrice(north, "1007", 700)
	if identity() == swapped.RequestID {
		t.Error("a new price kept the requestId")
	}
}

func TestAnOrderBodyThatIsNotTheCurrentOffersIsRefused(t *testing.T) {
	t.Parallel()
	set := func(key string, val any) func(map[string]any) {
		return func(b map[string]any) { b[key] = val }
	}
	info := func(key string, val any) func(map[string]any) {
		return func(b map[string]any) { b["payment_information"].(map[string]any)[key] = val }
	}
	for name, spoil := range map[string]func(map[string]any){
		"payment method":     set("payment_method_id", 1),
		"stale request":      set("request_id", "x.y"),
		"amount":             info("costForCustomer", "1.00"),
		"card":               info("id", "card-dev-"+UserB+"-1"),
		"currency":           info("currency", "USD"),
		"phone":              set("phone", ""),
		"address":            func(b map[string]any) { delete(b["address"].(map[string]any), "floor") },
		"site's lists":       func(b map[string]any) { delete(b["address"].(map[string]any), "areas") },
		"no delivery option": set("extended_options", []any{}),
		"no payment object":  func(b map[string]any) { delete(b, "payment") },
		"points":             set("cashback_participation", map[string]any{}),
		"plus":               set("plus_subscription_toggle_state", true),
		"promo code":         set("code", PromoCodeName),
		"other place":        set("place_slug", "green_crate"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, v := start(t)
			body := v.basket()
			spoil(body)
			if status, _ := v.order(body); status != 400 {
				t.Errorf("order = %d", status)
			}
			if o := v.awaiting(); o.Nr != "" {
				t.Errorf("made order %s", o.Nr)
			}
		})
	}
}

func TestARequiredAgreementMustBeAccepted(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	s.SetCheckout(Checkout{Agreement: true, PromoCode: true})
	body := v.basket()
	body["code"] = PromoCodeName
	if status, _ := v.order(body); status != 400 {
		t.Errorf("without the agreement = %d", status)
	}
	body["extended_options"] = append(body["extended_options"].([]any),
		map[string]any{"type": "agreement_confirmations", "agreement_ids": []string{AgreementID}})
	if status, _ := v.order(body); status != 200 {
		t.Errorf("with it = %d", status)
	}
}

func TestAnOrderIsMadeOnceAwaitsPaymentAndTakesTheBasket(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	body := v.basket()
	status, nr := v.order(body)
	if status != 200 || s.Count("POST", "/api/v1/orders") != 1 {
		t.Fatalf("order = %d, %d calls", status, s.Count("POST", "/api/v1/orders"))
	}
	want := body["payment_information"].(map[string]any)["costForCustomer"]
	if o := v.awaiting(); o.Nr != nr || o.Cart.ID+"." != body["request_id"].(string)[:len(o.Cart.ID)+1] || o.Cart.Total != want {
		t.Errorf("awaiting %+v", o)
	}
	if n := len(v.cart(north).Cart.Items); n != 0 {
		t.Errorf("%d lines left", n)
	}
	if again, _ := v.order(body); again != 400 || s.Count("POST", "/api/v1/orders") != 2 {
		t.Errorf("the same body again = %d, %d calls", again, s.Count("POST", "/api/v1/orders"))
	}
}

func TestTheBasketCanBeKeptByAnOrder(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	s.SetCheckout(Checkout{KeepBasket: true})
	v.order(v.basket())
	if n := len(v.cart(north).Cart.Items); n != 1 {
		t.Errorf("%d lines", n)
	}
}

func TestEachPaymentScriptReadsInItsOrder(t *testing.T) {
	t.Parallel()
	const p, b, e = "pending+screen", "3ds_required+screen", "error+screen"
	for script, want := range map[Script][]string{
		BankApproval:  {p, p, b, b, "done", "done"},
		PaidAtOnce:    {"done"},
		LingeringDone: {p, "done+screen", "done+screen", "done+screen", "done"},
		NeverApproved: {p, b, b, b},
		ErrorHeld:     {p, e, e},
		ErrorThenDone: {p, e, "done"},
		Cancelled:     {p, "cancelled", "cancelled"},
		UnknownStatus: {"waiting_for_the_stars+screen", "waiting_for_the_stars+screen"},
	} {
		t.Run(fmt.Sprint(script), func(t *testing.T) {
			t.Parallel()
			s, v := start(t)
			s.SetPayment(Payment{Script: script})
			_, nr := v.order(v.basket())
			unpaid := script != PaidAtOnce
			for i, w := range want {
				// The order awaits payment until a reading ends it.
				if got := v.awaiting().Nr != ""; got != unpaid {
					t.Errorf("before reading %d: awaiting %v", i, got)
				}
				if got := v.reading(nr); got != w {
					t.Errorf("reading %d = %s, want %s", i, got, w)
				}
				unpaid = unpaid && w != "done" && w != "cancelled"
			}
		})
	}
}

func TestReadingsFailFromTheChosenMoment(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	s.SetPayment(Payment{Script: NeverApproved, FailReadingsAfter: 15 * time.Minute})
	_, nr := v.order(v.basket())
	now = now.Add(15*time.Minute - time.Second)
	before := v.reading(nr)
	now = now.Add(time.Second)
	if after := v.reading(nr); before != "pending+screen" || after != "500" {
		t.Errorf("read %s then %s", before, after)
	}
}

func TestCancellingAnOrderAsTheScriptSays(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		cancel  Cancel
		status  int
		reading string
	}{
		{CancelAccepted, 200, "cancelled"},
		{CancelRefused, 400, "pending+screen"},
		{CancelRefusedPaid, 400, "done"},
		{CancelAcceptedPaid, 200, "done"},
	} {
		t.Run(fmt.Sprint(c.cancel), func(t *testing.T) {
			t.Parallel()
			s, v := start(t)
			s.SetPayment(Payment{Script: NeverApproved, Cancel: c.cancel})
			_, nr := v.order(v.basket())
			status := v.cancel(nr)
			if got := v.reading(nr); status != c.status || got != c.reading {
				t.Errorf("cancel = %d then %s", status, got)
			}
			if s.Count("POST", "/api/v2/orders/"+nr+"/cancel") != 1 {
				t.Error("cancel not counted")
			}
		})
	}
}

func TestAPaidOrderCannotBeCancelled(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	s.SetPayment(Payment{Script: PaidAtOnce})
	_, nr := v.order(v.basket())
	if got := v.cancel(nr); got != 400 || v.reading(nr) != "done" {
		t.Errorf("cancel = %d", got)
	}
}

func TestALostAnswerStillMakesTheOrder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name             string
		status           int
		after            time.Duration
		atOnce, anHourOn bool
	}{
		{"cut, listed at once", 0, 0, true, true},
		{"500, listed late", 500, time.Minute, false, true},
		{"cut, never listed", 0, NeverListed, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, v := start(t)
			now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
			s.SetClock(func() time.Time { return now })
			raw, err := json.Marshal(v.basket())
			if err != nil {
				t.Fatal(err)
			}
			s.LoseOrderAnswer(c.status, c.after)
			req, err := http.NewRequest("POST", v.url+"/api/v1/orders", strings.NewReader(string(raw)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.AddCookie(&http.Cookie{Name: "Session_id", Value: SessionA})
			res, err := v.client.Do(req)
			if err == nil {
				_ = res.Body.Close()
			}
			if c.status == 0 && err == nil || c.status != 0 && (err != nil || res.StatusCode != c.status) {
				t.Errorf("answer %v, %v", res, err)
			}
			if got := v.awaiting().Nr != ""; got != c.atOnce {
				t.Errorf("listed at once: %v", got)
			}
			now = now.Add(time.Hour)
			if got := v.awaiting().Nr != ""; got != c.anHourOn {
				t.Errorf("listed an hour on: %v", got)
			}
			if first := v.history("").Orders[0]; first.Widgets.General.Status.Text != "Awaiting payment" {
				t.Errorf("history starts with %+v", first)
			}
		})
	}
}

func TestARefusedOrderMakesNothing(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	body := v.basket()
	s.RefuseOrder(59, "The delivery price changed")
	refused, _ := v.order(body)
	s.CaptchaOrder()
	robot, nr := v.order(body)
	s.FailNext("/api/v1/orders", http.StatusUnauthorized)
	out, _ := v.order(body)
	if refused != 400 || robot != 200 || nr != "" || out != 401 || v.awaiting().Nr != "" || s.Count("POST", "/api/v1/orders") != 3 {
		t.Errorf("answers %d, %d %q, %d", refused, robot, nr, out)
	}
	if status, _ := v.order(body); status != 200 {
		t.Errorf("then = %d", status)
	}
}
