package devwolt

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	northside = "8103c4446a50ecfeeda48265"
	milk      = "8d3adf81d8bd50a1bfaf646f"
	rye       = "5e7d0e5b5d71701d3c17a4ee"
	salad     = "8d1a791cf21e2e59e70053d3"
)

type env struct {
	t   *testing.T
	s   *Server
	url string
	tok string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	s := New(Options{})
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	e := &env{t: t, s: s, url: ts.URL}
	code, out := e.post("/v1/wauth2/access_token", "", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {DevRefreshToken}}.Encode())
	if code != 200 {
		t.Fatalf("sign-in failed: %d", code)
	}
	e.tok = out["access_token"].(string)
	return e
}

func (e *env) call(method, path, tok, body string) (int, map[string]any) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.url+path, strings.NewReader(body))
	if strings.HasPrefix(body, "{") {
		req.Header.Set("Content-Type", "application/json")
	} else {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (e *env) post(path, tok, body string) (int, map[string]any) {
	return e.call("POST", path, tok, body)
}
func (e *env) authed(method, path, body string) (int, map[string]any) {
	return e.call(method, path, e.tok, body)
}

func basketBody(lines string) string {
	return `{"venue_id":"` + northside + `","currency":"EUR","items":[` + lines + `]}`
}

func lineJSON(id string, count int, price string) string {
	return `{"id":"` + id + `","name":"x","count":` + string(rune('0'+count)) + `,"options":[]` + price + `}`
}

func TestTokenGrants(t *testing.T) {
	e := newEnv(t)
	code, out := e.post("/v1/wauth2/access_token", "", "grant_type=email_login&token="+DevSignInToken+"&audience=wolt-com")
	if code != 200 || out["expires_in"] != float64(1800) || out["access_token"] == "" {
		t.Fatalf("email_login = %d %v", code, out)
	}
	code, out = e.post("/v1/wauth2/access_token", "", "grant_type=refresh_token&refresh_token=nope")
	if code != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("unknown token = %d %v", code, out)
	}
}

func TestBearerRequired(t *testing.T) {
	e := newEnv(t)
	for _, tok := range []string{"", "made-up"} {
		if code, _ := e.call("GET", "/v2/delivery/info", tok, ""); code != 401 {
			t.Errorf("token %q: status %d, want 401", tok, code)
		}
	}
	if code, out := e.authed("GET", "/v2/delivery/info", ""); code != 200 || len(out["results"].([]any)) != 1 {
		t.Errorf("with the issued token: %d %v", code, out)
	}
}

func TestBasketWriteReplacesAndDeleteRemoves(t *testing.T) {
	e := newEnv(t)
	if code, _ := e.authed("POST", "/order-xp/v1/baskets", basketBody(lineJSON(milk, 2, `,"price":298`))); code != 200 {
		t.Fatalf("write = %d", code)
	}
	if code, _ := e.authed("POST", "/order-xp/v1/baskets", basketBody(lineJSON(rye, 1, `,"price":275`))); code != 200 {
		t.Fatalf("second write = %d", code)
	}
	_, out := e.authed("GET", "/order-xp/web/v1/pages/baskets", "")
	bs := out["baskets"].([]any)
	items := bs[0].(map[string]any)["items"].([]any)
	if len(bs) != 1 || len(items) != 1 || items[0].(map[string]any)["id"] != rye || bs[0].(map[string]any)["total"] != "€2.75" {
		t.Fatalf("the second write did not replace the first: %v", out)
	}
	id := bs[0].(map[string]any)["id"].(string)
	e.authed("POST", "/order-xp/v1/baskets/bulk/delete", `{"ids":["`+id+`"]}`)
	if _, out = e.authed("GET", "/order-xp/web/v1/pages/baskets", ""); len(out["baskets"].([]any)) != 0 {
		t.Fatalf("basket survived the delete: %v", out)
	}
}

func TestABasketSaysWhenItWasLastWritten(t *testing.T) {
	e := newEnv(t)
	updated := func() int64 {
		_, out := e.authed("GET", "/order-xp/web/v1/pages/baskets", "")
		return int64(out["baskets"].([]any)[0].(map[string]any)["timestamp_updated"].(float64))
	}
	before := time.Now().Unix()
	e.authed("POST", "/order-xp/v1/baskets", basketBody(lineJSON(milk, 2, `,"price":298`)))
	if at := updated(); at < before || at > time.Now().Unix() {
		t.Fatalf("updated = %d, written at %d", at, before)
	}
	e.s.SetBasketTime(northside, time.Unix(1000, 0))
	if at := updated(); at != 1000 {
		t.Fatalf("updated = %d", at)
	}
}

func TestBasketWriteNeedsAPrice(t *testing.T) {
	e := newEnv(t)
	if code, _ := e.authed("POST", "/order-xp/v1/baskets", basketBody(lineJSON(milk, 1, ""))); code != 400 {
		t.Fatalf("line without a price: status %d, want 400", code)
	}
}

func TestCheckoutRowsAddUp(t *testing.T) {
	e := newEnv(t)
	preview := func() map[string]any {
		_, out := e.authed("POST", "/order-xp/web/v2/pages/checkout", `{"purchase_plan":{"venue":{"id":"`+northside+`"}}}`)
		return out
	}
	rowsOf := func(out map[string]any) (labels map[string]bool, sum, total float64) {
		labels = map[string]bool{}
		for _, r := range out["checkout_rows"].([]any) {
			m := r.(map[string]any)
			a := m["amount"].(map[string]any)["amount"].(float64)
			labels[m["label"].(string)] = true
			if m["label"] == "Total" {
				total = a
			} else {
				sum += a
			}
		}
		return
	}
	// 2 x 3.50 = 7.00, under the minimum: small order fee and its toast.
	e.authed("POST", "/order-xp/v1/baskets", basketBody(lineJSON(milk, 2, `,"price":700`)))
	out := preview()
	labels, sum, total := rowsOf(out)
	if !labels["Small order fee"] || sum != total || total != out["payable_amount"] || len(out["toasts"].([]any)) != 1 {
		t.Fatalf("small basket: rows %v sum %v total %v out %v", labels, sum, total, out)
	}
	e.authed("POST", "/order-xp/v1/baskets", basketBody(lineJSON(salad, 2, `,"price":1580`)))
	out = preview()
	labels, sum, total = rowsOf(out)
	if labels["Small order fee"] || sum != total || len(out["toasts"].([]any)) != 0 {
		t.Fatalf("big basket: rows %v sum %v total %v", labels, sum, total)
	}
}

func TestItemSearchIgnoresCase(t *testing.T) {
	e := newEnv(t)
	_, out := e.authed("POST", "/consumer-api/consumer-assortment/v1/venues/slug/northside-market/assortment/items/search", `{"q":"RYE whole"}`)
	if n := len(out["items"].([]any)); n != 0 {
		t.Fatalf("all words must match, got %d items", n)
	}
	_, out = e.authed("POST", "/consumer-api/consumer-assortment/v1/venues/slug/northside-market/assortment/items/search", `{"q":"MILK"}`)
	if items := out["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != milk {
		t.Fatalf("search = %v", out)
	}
}

func TestSwitches(t *testing.T) {
	e := newEnv(t)
	e.s.FailNext("/v2/delivery/info", 503)
	if code, _ := e.authed("GET", "/v2/delivery/info", ""); code != 503 {
		t.Fatalf("failure not served: %d", code)
	}
	if code, _ := e.authed("GET", "/v2/delivery/info", ""); code != 200 {
		t.Fatalf("failure served twice: %d", code)
	}
	e.s.SignOut()
	code, out := e.post("/v1/wauth2/access_token", "", "grant_type=refresh_token&refresh_token="+DevRefreshToken)
	if code != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("after SignOut: %d %v", code, out)
	}
	calls := e.s.Calls()
	if last := calls[len(calls)-1]; last.Method != "POST" || last.Path != "/v1/wauth2/access_token" || last.Host == "" {
		t.Fatalf("last call = %+v", last)
	}
}

func TestCheckoutAnswersTheWayTheClientReads(t *testing.T) {
	e := newEnv(t)
	e.authed("POST", "/order-xp/v1/baskets", basketBody(lineJSON(milk, 1, `,"price":350`)))
	_, out := e.authed("POST", "/order-xp/web/v2/pages/checkout", `{"purchase_plan":{"venue":{"id":"`+northside+`"}}}`)
	if cta, _ := out["call_to_action"].(map[string]any); cta["enabled"] != true {
		t.Fatalf("call_to_action = %v", out["call_to_action"])
	}
	_, dyn := e.authed("GET", "/order-xp/web/v1/venue/slug/northside-market/dynamic/", "")
	st := dyn["venue"].(map[string]any)["delivery_open_status"].(map[string]any)
	if _, err := time.Parse(time.RFC3339, st["next_close"].(string)); err != nil {
		t.Fatalf("next_close = %v", st["next_close"])
	}
}

func TestWriteAndCheckoutRaceFree(t *testing.T) {
	e := newEnv(t)
	body := basketBody(lineJSON(milk, 1, `,"price":350`))
	e.authed("POST", "/order-xp/v1/baskets", body)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			e.call("POST", "/order-xp/v1/baskets", e.tok, body)
		}()
		go func() {
			defer wg.Done()
			e.call("POST", "/order-xp/web/v2/pages/checkout", e.tok, `{"purchase_plan":{"venue":{"id":"`+northside+`"}}}`)
		}()
	}
	wg.Wait()
}

func TestMemoryStaysBounded(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < maxCalls+50; i++ {
		e.authed("GET", "/v2/delivery/info", "")
	}
	if n := len(e.s.Calls()); n != maxCalls {
		t.Fatalf("kept %d calls, want %d", n, maxCalls)
	}
	_, out := e.post("/v1/wauth2/access_token", "", "grant_type=refresh_token&refresh_token="+DevRefreshToken)
	ref, _ := out["refresh_token"].(string)
	for i := 0; i < 3*keepTokens; i++ {
		_, out := e.post("/v1/wauth2/access_token", "", "grant_type=refresh_token&refresh_token="+ref)
		ref, _ = out["refresh_token"].(string)
	}
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	if len(e.s.access) > keepTokens || len(e.s.refresh) != 2 { // the starting token and the latest issued
		t.Fatalf("tokens kept: %d access, %d refresh", len(e.s.access), len(e.s.refresh))
	}
}

func TestOneAccountsActivityKeepsAnotherRefreshTokenAlive(t *testing.T) {
	e := newEnv(t)
	e.s.mu.Lock()
	e.s.refresh["idle-refresh"] = "idle-refresh"
	e.s.mu.Unlock()
	_, out := e.post("/v1/wauth2/access_token", "", "grant_type=refresh_token&refresh_token="+DevRefreshToken)
	ref, _ := out["refresh_token"].(string)
	for i := 0; i < 5*keepTokens; i++ {
		_, out := e.post("/v1/wauth2/access_token", "", "grant_type=refresh_token&refresh_token="+ref)
		ref, _ = out["refresh_token"].(string)
	}
	if code, _ := e.post("/v1/wauth2/access_token", "", "grant_type=refresh_token&refresh_token=idle-refresh"); code != 200 {
		t.Fatalf("idle refresh token dropped: %d", code)
	}
}

func TestARefreshTokenWorksOnce(t *testing.T) {
	e := newEnv(t)
	_, out := e.post("/v1/wauth2/access_token", "", "grant_type=refresh_token&refresh_token="+DevRefreshToken)
	ref, _ := out["refresh_token"].(string)
	body := "grant_type=refresh_token&refresh_token=" + ref
	if code, _ := e.post("/v1/wauth2/access_token", "", body); code != 200 {
		t.Fatalf("first use: %d", code)
	}
	if code, _ := e.post("/v1/wauth2/access_token", "", body); code != 400 {
		t.Fatalf("second use: %d", code)
	}
}

func TestOrdersAreListedAndTrackedFromWhatWasAdded(t *testing.T) {
	e := newEnv(t)
	placed := time.Date(2027, 3, 14, 19, 5, 0, 0, time.UTC)
	id := e.s.AddOrder(northside, map[string]int{milk: 2}, "", placed)
	if id == "" {
		t.Fatal("no order id")
	}
	_, list := e.call("GET", "/order-xp/web/v1/pages/orders", e.tok, "")
	orders := list["orders"].([]any)
	if len(orders) != 1 || orders[0].(map[string]any)["purchase_id"] != id {
		t.Fatalf("orders = %v", list)
	}
	code, det := e.call("GET", "/v2/order_details/by_ids?purchases="+id, e.tok, "")
	d := det["order_details"].([]any)
	if code != 200 || len(d) != 1 || d[0].(map[string]any)["status"] != "received" || d[0].(map[string]any)["delivery_handshake_code"] == nil {
		t.Fatalf("details = %v", det)
	}
	_, none := e.call("GET", "/v2/order_details/by_ids?purchases=ffffffffffffffffffffffff", e.tok, "")
	if len(none["order_details"].([]any)) != 0 {
		t.Fatalf("unknown id answered: %v", none)
	}
}

func TestCallKeepsTheHeadersItArrivedWith(t *testing.T) {
	s := New(Options{})
	r := httptest.NewRequest("GET", "/v2/delivery/info", nil)
	r.Header.Set("X-Example", "made-up")
	s.ServeHTTP(httptest.NewRecorder(), r)
	r.Header["X-Example"][0] = "changed"
	r.Header.Set("X-Later", "added")
	if h := s.Calls()[0].Header; h.Get("X-Example") != "made-up" || h.Get("X-Later") != "" {
		t.Fatalf("recorded headers = %v", h)
	}
}
