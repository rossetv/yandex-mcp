package wolt

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func goldenRequest(t *testing.T) PurchaseRequest {
	t.Helper()
	var g struct {
		Items []PurchaseItem `json:"items"`
	}
	if err := json.Unmarshal(fixtureBytes(t, "purchase_request.json"), &g); err != nil {
		t.Fatal(err)
	}
	return PurchaseRequest{
		VenueID: "ffeeddccbbaa998877665544", Country: "FIN", Currency: "EUR",
		ReturnURL: "https://wolt.com/en/fin/helsinki/venue/example-store/checkout",
		Items:     g.Items, CardID: "aabbccddeeff00112233445566778899", DeliveryInfoID: "123456789abcdef012345678",
		Total: 3190, DeliveryPrice: 790, CheckoutID: "0123456789abcdef0123456789abcdef", PreEstimate: "25-35",
		Nonce: "11111111-2222-4333-8444-555555555555", DeviceID: "rjs-66666666-7777-4888-9999-000000000000",
		At: time.UnixMilli(1798000000000),
	}
}

// buyer answers the consent check with none required and the purchase with answer, and counts both.
func buyer(t *testing.T, status int, answer string, opts ...Option) (*Client, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var config, buys atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/post-checkout-config":
			config.Add(1)
			_, _ = w.Write([]byte(`{"required_consents": []}`))
		case "/v2/purchases":
			buys.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(status)
			_, _ = w.Write([]byte(answer))
		default:
			http.NotFound(w, r)
		}
	}, append([]Option{WithOrdering()}, opts...)...)
	return c, &config, &buys
}

func TestPurchaseBodyIsTheWebAppsBody(t *testing.T) {
	var got []byte
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/purchases" {
			got, _ = io.ReadAll(r.Body)
			return
		}
		_, _ = w.Write([]byte(`{"required_consents": []}`))
	}, WithOrdering())
	// A pinned browser and zone, so that nothing depends on the machine's.
	id := Standard(time.Date(2026, 1, 5, 12, 0, 0, 0, time.FixedZone("", 2*60*60)))
	c.Purchase(WithIdentity(context.Background(), id), "tok", goldenRequest(t))
	var g, w map[string]any
	_ = json.Unmarshal(got, &g)
	_ = json.Unmarshal(fixtureBytes(t, "purchase_request.json"), &w)
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("body differs from the golden one:\n got %s", got)
	}
}

func TestPurchaseBodyShapeDiffNamesWhatDiffers(t *testing.T) {
	want := fixtureBytes(t, "purchase_request.json")
	got, _ := New().PurchaseDryRun(goldenRequest(t))
	if d, err := ShapeDiff(got, want); err != nil || len(d) != 0 {
		t.Fatalf("same shape reported different: %v %v", d, err)
	}
	var m map[string]any
	_ = json.Unmarshal(got, &m)
	delete(m, "checkout_id")
	m["end_amount"] = "3190"
	bad, _ := json.Marshal(m)
	d, _ := ShapeDiff(bad, want)
	if len(d) != 2 || !strings.Contains(d[0], "checkout_id") || !strings.Contains(d[1], "end_amount") {
		t.Fatalf("diff = %v", d)
	}
}

func TestPurchaseRefusesAnIncompleteRequestWithoutSending(t *testing.T) {
	c, config, buys := buyer(t, 200, "{}")
	r := goldenRequest(t)
	r.CardID = "not-a-card"
	if o := c.Purchase(context.Background(), "tok", r); o.Kind != OutcomeRefused {
		t.Fatalf("outcome = %+v", o)
	}
	if config.Load()+buys.Load() != 0 {
		t.Fatal("something was sent")
	}
}

func TestPurchaseWithOrderingOffSendsNothing(t *testing.T) {
	var n atomic.Int32
	c := testClient(t, func(http.ResponseWriter, *http.Request) { n.Add(1) })
	o := c.Purchase(context.Background(), "tok", goldenRequest(t))
	if o.Kind != OutcomeRefused || n.Load() != 0 {
		t.Fatalf("outcome %+v, %d requests", o, n.Load())
	}
}

func TestPurchaseSuccess(t *testing.T) {
	var body []byte
	var auth string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/purchases" {
			body, _ = io.ReadAll(r.Body)
			auth = r.Header.Get("Authorization")
			_, _ = w.Write(fixtureBytes(t, "purchase_answer.json"))
			return
		}
		_, _ = w.Write([]byte(`{"required_consents": []}`))
	}, WithOrdering())
	o := c.Purchase(context.Background(), "tok", goldenRequest(t))
	want := Outcome{Kind: OutcomeSuccess, OrderID: "abcdef012345678901234567", Charged: Money{3190, "EUR"}, ETA: "25-35"}
	if o != want {
		t.Fatalf("outcome = %+v", o)
	}
	if auth != "Bearer tok" || !strings.Contains(string(body), `"checkout_id":"0123456789abcdef0123456789abcdef"`) {
		t.Fatalf("the call was not the purchase: %s %s", auth, body)
	}
}

func TestPurchaseKeepsTheOrderIdOfAnUnconfirmedOrder(t *testing.T) {
	c, _, _ := buyer(t, 200, `{"results": {"id": {"$oid": "abcdef012345678901234567"}, "status": "pending"}}`)
	o := c.Purchase(context.Background(), "tok", goldenRequest(t))
	if o.Kind != OutcomeUnknown || o.OrderID != "abcdef012345678901234567" {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestPurchaseGivesNoChargeWhenTheAnswerHasNoUsableAmount(t *testing.T) {
	for name, charge := range map[string]string{
		"another currency": `"amount": 5, "currency": "USD"`,
		"no currency":      `"amount": 5`,
		"no amount":        `"currency": "EUR"`,
		"zero amount":      `"amount": 0, "currency": "EUR"`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := buyer(t, 200, `{"results": {"id": {"$oid": "abcdef012345678901234567"}, "status": "received", `+charge+`}}`)
			o := c.Purchase(context.Background(), "tok", goldenRequest(t))
			if o.Kind != OutcomeSuccess || o.OrderID != "abcdef012345678901234567" || o.Charged != (Money{}) {
				t.Fatalf("outcome = %+v", o)
			}
		})
	}
}

func TestRealShapedItemRestrictionsReachThePurchaseBody(t *testing.T) {
	c, _ := serve(t, "item_search.json")
	items, err := c.ItemsByID(context.Background(), "tok", "example-store", "EUR", []string{"3067f7b51f1016be633e471e"})
	if err != nil {
		t.Fatal(err)
	}
	r := goldenRequest(t)
	for _, it := range items {
		if it.ID == "3067f7b51f1016be633e471e" {
			if err := json.Unmarshal(it.Restrictions, &r.Items[0].Restrictions); err != nil {
				t.Fatal(err)
			}
		}
	}
	body, err := New().PurchaseDryRun(r)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Items []struct {
			Restrictions []struct {
				Type     string `json:"type"`
				AgeLimit *int   `json:"age_limit"`
			} `json:"restrictions"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatal(err)
	}
	rs := sent.Items[0].Restrictions
	if len(rs) != 2 || rs[0].Type != "delivery_handshake" || rs[0].AgeLimit != nil || rs[1].Type != "alcohol" || rs[1].AgeLimit == nil || *rs[1].AgeLimit != 18 {
		t.Fatalf("restrictions = %+v", rs)
	}
}

func TestPurchaseOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		answer string
		kind   OutcomeKind
		reason string // the start of it, when it matters
	}{
		"a 2xx without results":         {200, `{"results": null, "message": "Confirm the payment with your bank"}`, OutcomeUnknown, ""},
		"an order that is not received": {200, `{"results": {"id": {"$oid": "abcdef012345678901234567"}, "status": "pending", "amount": 1, "currency": "EUR"}}`, OutcomeUnknown, ""},
		"results that cannot be read":   {200, `{"results": "x"}`, OutcomeUnknown, ""},
		"a 4xx":                         {422, `{"message": "no"}`, OutcomeNeedsApp, "no"},
		"a 4xx without words":           {400, ``, OutcomeNeedsApp, ""},
		"a conflict":                    {409, ``, OutcomeUnknown, ""},
		"a request timeout":             {408, ``, OutcomeUnknown, ""},
		"too many requests":             {429, ``, OutcomeUnknown, ""},
		"received without an id":        {200, `{"results": {"status": "received"}}`, OutcomeUnknown, ""},
		"received with a bad id":        {200, `{"results": {"id": {"$oid": "x"}, "status": "received"}}`, OutcomeUnknown, ""},
		"a 401":                         {401, ``, OutcomeRefused, ""},
		"a 5xx":                         {503, ``, OutcomeUnknown, ""},
		"a gateway block":               {403, ``, OutcomeUnknown, ""},
		"a locked resource":             {423, ``, OutcomeUnknown, ""},
		"a status below 200":            {101, ``, OutcomeUnknown, ""},
		"a page that is not JSON":       {200, `<html>`, OutcomeUnknown, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, buys := buyer(t, tc.status, tc.answer)
			o := c.Purchase(context.Background(), "tok", goldenRequest(t))
			if o.Kind != tc.kind {
				t.Fatalf("outcome = %+v", o)
			}
			if buys.Load() != 1 {
				t.Fatalf("%d purchase requests, want exactly 1", buys.Load())
			}
			if !strings.HasPrefix(o.Reason, tc.reason) {
				t.Fatalf("reason = %q", o.Reason)
			}
		})
	}
}

func TestPurchaseNeverRetriesAfterACutConnection(t *testing.T) {
	var buys atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/post-checkout-config" {
			_, _ = w.Write([]byte(`{"required_consents": []}`))
			return
		}
		buys.Add(1)
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}, WithOrdering())
	if o := c.Purchase(context.Background(), "tok", goldenRequest(t)); o.Kind != OutcomeUnknown {
		t.Fatalf("outcome = %+v", o)
	}
	if buys.Load() != 1 {
		t.Fatalf("%d purchase requests, want 1", buys.Load())
	}
}

func TestPurchaseTimeoutIsUnknownAndNotRetried(t *testing.T) {
	var buys atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/post-checkout-config" {
			_, _ = w.Write([]byte(`{"required_consents": []}`))
			return
		}
		buys.Add(1)
		_, _ = io.Copy(io.Discard, r.Body) // so the server notices the client leaving
		<-r.Context().Done()
	}, WithOrdering())
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if o := c.Purchase(ctx, "tok", goldenRequest(t)); o.Kind != OutcomeUnknown {
		t.Fatalf("outcome = %+v", o)
	}
	if buys.Load() != 1 {
		t.Fatalf("%d purchase requests, want 1", buys.Load())
	}
}

func TestPurchaseStopsWhenWoltStillWantsAConsent(t *testing.T) {
	var buys atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/purchases" {
			buys.Add(1)
			return
		}
		_, _ = w.Write([]byte(`{"required_consents": [{"title": "Accept the terms"}]}`))
	}, WithOrdering())
	o := c.Purchase(context.Background(), "tok", goldenRequest(t))
	if o.Kind != OutcomeNeedsApp || !strings.Contains(o.Reason, "Accept the terms") || buys.Load() != 0 {
		t.Fatalf("outcome %+v, %d purchases", o, buys.Load())
	}
}

func TestAStopBeforeTheOrderHasLeftSendsNothing(t *testing.T) {
	for _, when := range []string{"while the consent check hangs", "as the consent check is answered", "as the order waits for its turn"} {
		t.Run(when, func(t *testing.T) {
			stop := make(chan struct{})
			var buys, turns atomic.Int32
			// The limiter reads the clock when it is made, for the consent check and then for the order.
			clock := func() time.Time {
				if turns.Add(1) == 3 && when == "as the order waits for its turn" {
					close(stop)
				}
				return time.Now()
			}
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v2/purchases" {
					buys.Add(1)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body) // so the server notices the client leaving
				if when != "as the order waits for its turn" {
					close(stop)
				}
				if when == "while the consent check hangs" {
					<-r.Context().Done()
				}
				_, _ = w.Write([]byte(`{"required_consents": []}`))
			}, WithOrdering(), WithLimiter(NewLimiter(1000, 1000, clock)))
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			r := goldenRequest(t)
			r.Stop = stop
			if o := c.Purchase(ctx, "tok", r); o.Kind != OutcomeRefused || buys.Load() != 0 {
				t.Errorf("outcome %+v, %d purchases", o, buys.Load())
			}
			if ctx.Err() != nil {
				t.Error("the stop did not end the consent check")
			}
		})
	}
}

func TestPurchaseRefusesWhenTheConsentCheckFails(t *testing.T) {
	var buys atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/purchases" {
			buys.Add(1)
			return
		}
		w.WriteHeader(500)
	}, WithOrdering())
	if o := c.Purchase(context.Background(), "tok", goldenRequest(t)); o.Kind != OutcomeRefused || buys.Load() != 0 {
		t.Fatalf("outcome %+v, %d purchases", o, buys.Load())
	}
}

func TestPurchaseRefusalKeepsWoltsWordsCleaned(t *testing.T) {
	c, _, _ := buyer(t, 402, `{"msg": "Confirm with 3-D Secure\u0007`+strings.Repeat("x", 500)+`", "error_code": "SCA"}`)
	o := c.Purchase(context.Background(), "tok", goldenRequest(t))
	if o.Kind != OutcomeNeedsApp || !strings.HasPrefix(o.Reason, "Confirm with 3-D Secure ") {
		t.Fatalf("outcome = %+v", o)
	}
	if strings.ContainsRune(o.Reason, 7) || len([]rune(o.Reason)) > 350 {
		t.Fatalf("reason not cleaned or capped: %q", o.Reason)
	}
}

func TestPurchaseRefusalThatMayNameAnOrderIsUnknown(t *testing.T) {
	const id = "abcdef012345678901234567"
	for name, tc := range map[string]struct{ answer, orderID string }{
		"an order":                  {`{"message": "no", "results": {"id": {"$oid": "` + id + `"}, "amount": "x"}}`, id},
		"results without a good id": {`{"results": {"id": {"$oid": "x"}}}`, ""},
		"too long to read whole":    {`{"message": "` + strings.Repeat("x", answerLimit) + `"}`, ""},
		"an order in a long answer": {`{"message": "` + strings.Repeat("x", 9000) + `", "results": {"id": {"$oid": "` + id + `"}}}`, id},
	} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := buyer(t, 402, tc.answer)
			o := c.Purchase(context.Background(), "tok", goldenRequest(t))
			if o.Kind != OutcomeUnknown || o.OrderID != tc.orderID {
				t.Fatalf("outcome = %+v", o)
			}
		})
	}
}

func TestPurchaseLongRefusalIsStillARefusalWithItsWords(t *testing.T) {
	c, _, _ := buyer(t, 402, `{"pad": "`+strings.Repeat("x", 9000)+`", "msg": "Card declined"}`)
	o := c.Purchase(context.Background(), "tok", goldenRequest(t))
	if o.Kind != OutcomeNeedsApp || o.Reason != "Card declined" {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestPurchaseRefusalCountsOnlyNullResultsAsNone(t *testing.T) {
	for results, kind := range map[string]OutcomeKind{`null`: OutcomeNeedsApp, `{}`: OutcomeUnknown, `[]`: OutcomeUnknown, `""`: OutcomeUnknown, `false`: OutcomeUnknown} {
		c, _, _ := buyer(t, 402, `{"results": `+results+`}`)
		if o := c.Purchase(context.Background(), "tok", goldenRequest(t)); o.Kind != kind {
			t.Errorf("results %s: outcome = %+v", results, o)
		}
	}
}

func TestPurchaseUnauthorisedAnswerThatNamesAnOrderIsUnknown(t *testing.T) {
	const id = "abcdef012345678901234567"
	c, _, _ := buyer(t, 401, `{"results": {"id": {"$oid": "`+id+`"}}}`)
	o := c.Purchase(context.Background(), "tok", goldenRequest(t))
	if o.Kind != OutcomeUnknown || o.OrderID != id {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestPurchaseUnclearRefusalKeepsWoltsWords(t *testing.T) {
	for _, status := range []int{401, 402} {
		c, _, _ := buyer(t, status, `{"msg": "Card\u0007declined", "results": {}}`)
		o := c.Purchase(context.Background(), "tok", goldenRequest(t))
		if o.Kind != OutcomeUnknown || !strings.Contains(o.Reason, "not known") || !strings.Contains(o.Reason, "Card declined") {
			t.Errorf("status %d: outcome = %+v", status, o)
		}
	}
}

func TestPurchaseKeepsTheOrderIdOfAnAnswerWithAnOddField(t *testing.T) {
	for name, amount := range map[string]string{"a fraction": `31.9`, "a string": `"3190"`} {
		t.Run(name, func(t *testing.T) {
			c, _, _ := buyer(t, 200, `{"results": {"id": {"$oid": "abcdef012345678901234567"}, "status": "received", "amount": `+amount+`}}`)
			o := c.Purchase(context.Background(), "tok", goldenRequest(t))
			if o.Kind != OutcomeUnknown || o.OrderID != "abcdef012345678901234567" {
				t.Fatalf("outcome = %+v", o)
			}
		})
	}
}

func TestPurchaseKeepsTheOrderIdOfAnUnclearStatus(t *testing.T) {
	for _, status := range []int{409, 423, 500, 503} {
		c, _, _ := buyer(t, status, `{"results": {"id": {"$oid": "abcdef012345678901234567"}, "status": "received"}}`)
		o := c.Purchase(context.Background(), "tok", goldenRequest(t))
		want := Outcome{Kind: OutcomeUnknown, OrderID: "abcdef012345678901234567", Reason: "the outcome of the order is not known"}
		if o != want {
			t.Errorf("status %d: outcome = %+v", status, o)
		}
	}
	c, _, _ := buyer(t, 409, `{"results": {"id": {"$oid": "../another"}}}`)
	if o := c.Purchase(context.Background(), "tok", goldenRequest(t)); o.Kind != OutcomeUnknown || o.OrderID != "" {
		t.Errorf("an id of another shape: outcome = %+v", o)
	}
}

// sent buys once as the context's browser and returns each call's headers and the purchase's body.
func sent(t *testing.T, ctx context.Context, r PurchaseRequest, status int, answer string, opts ...Option) (map[string]http.Header, BrowserInfo, Outcome) {
	t.Helper()
	headers := map[string]http.Header{}
	var body struct {
		Browser BrowserInfo `json:"browser_info"`
	}
	c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
		headers[req.URL.Path] = req.Header.Clone()
		if req.URL.Path != "/v2/purchases" {
			_, _ = w.Write([]byte(`{"required_consents": []}`))
			return
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(answer))
	}, append(opts, WithOrdering())...)
	o := c.Purchase(ctx, "tok", r)
	return headers, body.Browser, o
}

func TestPurchaseNamesOneBrowserInHeadersAndBody(t *testing.T) {
	headers, browser, _ := sent(t, person(), goldenRequest(t), 200, `{}`)
	buy, check := headers["/v2/purchases"], headers["/v1/post-checkout-config"]
	if buy.Get("User-Agent") != browser.UserAgent || check.Get("User-Agent") != browser.UserAgent {
		t.Fatalf("headers %q and %q, body %q", buy.Get("User-Agent"), check.Get("User-Agent"), browser.UserAgent)
	}
	// The person's browser speaks Finnish, the client English: the body says what the headers say.
	want := BrowserInfo{UserAgent: "Mozilla/5.0 (Example) Browser/1.0", Language: "en", ScreenWidth: 800, ScreenHeight: 600, ColorDepth: 24}
	if browser != want {
		t.Fatalf("browser = %+v", browser)
	}
	if buy.Get("X-Adyen-Checkout-Sdk-Version") != "5.56.1" || check.Get("X-Adyen-Checkout-Sdk-Version") != "" {
		t.Fatalf("payment library version: purchase %q, consent check %q",
			buy.Get("X-Adyen-Checkout-Sdk-Version"), check.Get("X-Adyen-Checkout-Sdk-Version"))
	}
}

func TestPurchaseCutsTheIdsAndTheDeviceIdFromWoltsWords(t *testing.T) {
	r := goldenRequest(t)
	answer := `{"message": "no ` + r.DeviceID + madeUpClientID + madeUpSessionID + `thanks"}`
	_, _, o := sent(t, person(), r, 422, answer)
	if o.Kind != OutcomeNeedsApp || o.Reason != "no thanks" {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestPurchaseCutsADeviceIdItMadeItself(t *testing.T) {
	var device string
	c := testClient(t, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v2/purchases" {
			_, _ = w.Write([]byte(`{"required_consents": []}`))
			return
		}
		var body struct {
			Device string `json:"ravelin_device_id"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		device = body.Device
		_, _ = w.Write([]byte(`{"message": "pending ` + body.Device + `"}`))
	}, WithOrdering())
	r := goldenRequest(t)
	r.DeviceID = ""
	o := c.Purchase(context.Background(), "tok", r)
	if device == "" || o.Reason != "pending" {
		t.Fatalf("device %q, outcome %+v", device, o)
	}
}

func TestACutDoesNotBringAnAnswerBackUnderTheLimit(t *testing.T) {
	r := goldenRequest(t)
	answer := `{"message": "no"}` + strings.Repeat(" ", answerLimit-20) + r.DeviceID
	_, _, o := sent(t, person(), r, 422, answer)
	// An answer not read whole might name an order, so it is not a clear refusal.
	if o.Kind != OutcomeUnknown {
		t.Fatalf("outcome = %+v", o.Kind)
	}
}
