// Package devwolt plays Wolt's web API, with a made-up Helsinki world behind it, over HTTP. Only the
// development program and tests use it; nothing here ever reaches the real Wolt.
//
// One Server answers all four Wolt hosts. Point every host's base URL at it (or at the same
// httptest server) and it routes by path; when the Host header is one of Wolt's real names the path
// must also belong to that host.
package devwolt

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// The tokens a new Server knows.
const (
	DevRefreshToken = "dev-refresh-token"
	DevSignInToken  = "dev-sign-in-token"
)

// Wolt's host names, as the Host header carries them.
const (
	HostRestaurant = "restaurant-api.wolt.com"
	HostConsumer   = "consumer-api.wolt.com"
	HostAuth       = "authentication.wolt.com"
	HostPayment    = "payment-service.wolt.com"
)

// Options are what a Server starts with; empty lists mean the dev tokens.
type Options struct {
	RefreshTokens []string
	SignInTokens  []string
	// UserID is Wolt's id of the login that every token is for; a made-up one when empty.
	UserID string
}

// maxCalls is how many of the latest requests a Server remembers.
const maxCalls = 1000

// keepTokens is how many access tokens of one sign-in a Server still accepts. A sign-in keeps
// only its newest issued refresh token, so unused ones never pile up, and one account's
// activity never ends another's.
const keepTokens = 4

// Call is one request the Server received.
type Call struct {
	Method, Host, Path string
	Header             http.Header
}

// Server is an http.Handler. All its methods are safe for concurrent use.
type Server struct {
	mu        sync.Mutex
	refresh   map[string]string // refresh token to the sign-in it came from
	signIn    map[string]bool
	access    map[string]bool
	chains    map[string][]string // access tokens of a sign-in, oldest first
	latest    map[string]string   // the newest refresh token issued for a sign-in
	n         int
	signedOut bool
	delay     time.Duration
	failures  map[string][]int // by path, in order
	calls     []Call
	baskets   map[string]*basket // by venue id
	basketSeq int
	orders    []*order
	orderSeq  int
	desk      desk
	userID    string
}

// New returns a Server with no baskets.
func New(o Options) *Server {
	s := &Server{refresh: map[string]string{}, signIn: map[string]bool{}, access: map[string]bool{}, chains: map[string][]string{}, latest: map[string]string{},
		failures: map[string][]int{}, baskets: map[string]*basket{}, userID: o.UserID}
	if s.userID == "" {
		s.userID = userID
	}
	if len(o.RefreshTokens) == 0 {
		o.RefreshTokens = []string{DevRefreshToken}
	}
	if len(o.SignInTokens) == 0 {
		o.SignInTokens = []string{DevSignInToken}
	}
	for _, t := range o.RefreshTokens {
		s.refresh[t] = t
	}
	for _, t := range o.SignInTokens {
		s.signIn[t] = true
	}
	return s
}

// SignOut makes the Server refuse every refresh and sign-in token from now on.
func (s *Server) SignOut() { s.set(func() { s.signedOut = true }) }

// SignIn undoes SignOut.
func (s *Server) SignIn() { s.set(func() { s.signedOut = false }) }

// Delay makes every call wait d before it is answered (or until the caller gives up).
func (s *Server) Delay(d time.Duration) { s.set(func() { s.delay = d }) }

// FailNext makes the next call to path answer with status and nothing else. Calls queue up.
func (s *Server) FailNext(path string, status int) {
	s.set(func() { s.failures[path] = append(s.failures[path], status) })
}

// Calls returns the latest requests received (at most 1000), in order.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

func (s *Server) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]any{"error": code})
}

func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
		fail(w, http.StatusBadRequest, "bad_request")
		return false
	}
	return true
}

// route names the Wolt host a path belongs to, and its handler's name; "" when it is none.
func route(method, p string) (host, name string, rest []string) {
	seg := strings.Split(strings.Trim(p, "/"), "/")
	const asm = "/consumer-api/consumer-assortment/v1/venues/slug/"
	switch {
	case method == "POST" && p == "/v1/wauth2/access_token":
		return HostAuth, "token", nil
	case method == "GET" && p == "/v2/delivery/info":
		return HostRestaurant, "delivery", nil
	case method == "POST" && p == "/v1/pages/search":
		return HostRestaurant, "search", nil
	case method == "GET" && len(seg) == 7 && strings.HasPrefix(p, "/order-xp/web/v1/venue/slug/") && seg[6] == "dynamic":
		return HostConsumer, "dynamic", seg[5:6]
	case method == "POST" && strings.HasPrefix(p, asm) && len(seg) == 8 && seg[6] == "assortment" && seg[7] == "items":
		return HostConsumer, "items", seg[5:6]
	case method == "POST" && strings.HasPrefix(p, asm) && len(seg) == 9 && seg[6] == "assortment" && seg[7] == "items" && seg[8] == "search":
		return HostConsumer, "itemsearch", seg[5:6]
	case method == "GET" && p == "/order-xp/web/v1/pages/baskets":
		return HostConsumer, "baskets", nil
	case method == "POST" && p == "/order-xp/v1/baskets":
		return HostConsumer, "write", nil
	case method == "POST" && p == "/order-xp/v1/baskets/bulk/delete":
		return HostConsumer, "delete", nil
	case method == "POST" && p == "/order-xp/web/v2/pages/checkout":
		return HostConsumer, "checkout", nil
	case method == "GET" && p == "/order-xp/web/v1/pages/orders":
		return HostConsumer, "orders", nil
	case method == "GET" && p == "/order-tracking-api/v1/order_history/":
		return HostConsumer, "orderhistory", nil
	case method == "GET" && len(seg) == 4 && strings.HasPrefix(p, "/v2/order_details/purchase_tracking/"):
		return HostRestaurant, "ordertracking", seg[3:]
	case method == "GET" && p == "/v2/order_details/by_ids":
		return HostRestaurant, "orderdetails", nil
	case method == "POST" && p == "/v2/purchases":
		return HostRestaurant, "purchase", nil
	case method == "POST" && p == "/v1/post-checkout-config":
		return HostRestaurant, "postcheckout", nil
	case method == "POST" && p == "/v1/payment-methods/checkout":
		return HostPayment, "payment", nil
	}
	return "", "", nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.calls = append(s.calls, Call{r.Method, r.Host, r.URL.Path, r.Header.Clone()})
	if len(s.calls) > maxCalls {
		s.calls = append(s.calls[:0], s.calls[len(s.calls)-maxCalls:]...)
	}
	delay := s.delay
	var status int
	if q := s.failures[r.URL.Path]; len(q) > 0 {
		status, s.failures[r.URL.Path] = q[0], q[1:]
	}
	s.mu.Unlock()

	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if status != 0 {
		fail(w, status, "dev_failure")
		return
	}
	host, name, rest := route(r.Method, r.URL.Path)
	if name == "" {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		r.Host = h
	}
	switch r.Host {
	case HostRestaurant, HostConsumer, HostAuth, HostPayment:
		if r.Host != host {
			fail(w, http.StatusNotFound, "not_found")
			return
		}
	}
	if name == "token" {
		s.token(w, r)
		return
	}
	if !s.authorized(r) {
		fail(w, http.StatusUnauthorized, "unauthorized") //nolint:misspell // wire text
		return
	}
	switch name {
	case "delivery":
		writeJSON(w, 200, s.deliveryInfo())
	case "search":
		s.search(w, r)
	case "dynamic":
		s.dynamic(w, rest[0])
	case "items":
		s.items(w, r, rest[0], false)
	case "itemsearch":
		s.items(w, r, rest[0], true)
	case "baskets":
		writeJSON(w, 200, s.basketsJSON())
	case "write":
		s.writeBasket(w, r)
	case "delete":
		s.deleteBaskets(w, r)
	case "checkout":
		s.checkout(w, r)
	case "orders":
		page, ok := s.ordersPage(r.URL.Query().Get("page_token"))
		if !ok {
			fail(w, http.StatusBadRequest, "bad_request")
			return
		}
		writeJSON(w, 200, page)
	case "orderhistory":
		writeJSON(w, 200, s.orderHistory())
	case "ordertracking":
		s.orderTracking(w, rest[0])
	case "orderdetails":
		s.orderDetails(w, r)
	case "purchase":
		s.purchase(w, r)
	case "postcheckout":
		s.postCheckoutConfig(w, r)
	case "payment":
		if r.Header.Get("Platform") == "" {
			fail(w, http.StatusUnprocessableEntity, "platform_required")
			return
		}
		writeJSON(w, 200, paymentMethods())
	}
}

func (s *Server) authorized(r *http.Request) bool {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.access[tok]
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "invalid_request")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var known bool
	var chain, used string
	switch r.PostForm.Get("grant_type") {
	case "refresh_token":
		used = r.PostForm.Get("refresh_token")
		chain, known = s.refresh[used]
	case "email_login":
		chain = r.PostForm.Get("token")
		known = s.signIn[chain]
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_grant_type"})
		return
	}
	if !known || s.signedOut {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "the token is not valid"})
		return
	}
	s.n++
	acc, ref := fmt.Sprintf("dev-access-%d", s.n), fmt.Sprintf("dev-refresh-%d", s.n)
	if chain != used { // the tokens a Server starts with stay valid; the ones it issues work once
		delete(s.refresh, used)
	}
	if old, ok := s.latest[chain]; ok {
		delete(s.refresh, old)
	}
	s.access[acc], s.refresh[ref], s.latest[chain] = true, chain, ref
	s.chains[chain] = append(s.chains[chain], acc)
	for len(s.chains[chain]) > keepTokens {
		delete(s.access, s.chains[chain][0])
		s.chains[chain] = s.chains[chain][1:]
	}
	writeJSON(w, 200, map[string]any{"access_token": acc, "refresh_token": ref, "expires_in": 1800, "token_type": "Bearer"})
}

func (s *Server) deliveryInfo() map[string]any {
	point := map[string]any{"type": "Point", "coordinates": []float64{24.9384, 60.1699}}
	return map[string]any{"results": []any{map[string]any{
		"id": addressID, "alias": "Home", "label_type": "home", "is_verified": false,
		"phone_number": "+358400000000", "user_id": s.userID, "version": "v2",
		"location": map[string]any{
			"address": "Esimerkkikatu 12 A 7, 00100 Helsinki", "city": "Helsinki", "country": "FIN", "postcode": "00100",
			"location_type": "apartment", "google_place_coordinates": point, "user_coordinates": point,
		},
	}}}
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Q string `json:"q"`
	}
	if !readBody(w, r, &in) {
		return
	}
	items := []any{}
	for i := range stores {
		st := &stores[i]
		if matches(st.name, in.Q) {
			items = append(items, map[string]any{
				"template": "venue", "title": st.name, "track_id": "venue-" + st.slug,
				"link":  map[string]any{"type": "venue-id", "target": st.id, "selected_delivery_method": "homedelivery"},
				"venue": st.venueJSON(),
			})
		}
	}
	writeJSON(w, 200, map[string]any{"name": "search", "city": "helsinki", "sections": []any{
		map[string]any{"name": "venues", "template": "search-result-list", "title": "Restaurants and stores", "items": items}}})
}

// nextClose is the coming 21:45 in Helsinki, the closing time the fake venues advertise.
func nextClose() time.Time {
	loc, err := time.LoadLocation("Europe/Helsinki")
	if err != nil {
		loc = time.UTC
	}
	now := time.Now().In(loc)
	t := time.Date(now.Year(), now.Month(), now.Day(), 21, 45, 0, 0, loc)
	if !t.After(now) {
		t = t.AddDate(0, 0, 1)
	}
	return t
}

func (s *Server) dynamic(w http.ResponseWriter, slug string) {
	st := storeBySlug(slug)
	if st == nil {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	open := map[string]any{"value": "Open until 21:45", "style": map[string]any{"type": "OPEN", "icon": nil}, "is_open": true,
		"next_close": nextClose().Format(time.RFC3339), "next_close_time_localized": "21:45"} //nolint:misspell // field name of the real API
	writeJSON(w, 200, map[string]any{
		"venue": map[string]any{"id": st.id, "name": st.name, "online": true, "open_status": open, "delivery_open_status": open,
			"delivery_configs": []any{map[string]any{"label": "Standard", "method": "homedelivery", "schedule": "standard",
				"estimate": map[string]any{"label": "30-40 min", "min": 30, "mean": 35, "max": 40}}}},
		"venue_raw": map[string]any{"id": st.id, "timezone": "Europe/Helsinki", "alive": true, "country": "FIN", "currency": "EUR",
			"location": map[string]any{"type": "Point", "coordinates": []float64{24.9384, 60.1699}},
			"delivery_specs": map[string]any{"delivery_enabled": true, "order_minimum_no_surcharge": orderMinimum,
				"order_minimum_possible": 0, "original_delivery_price": deliveryFee}},
		"is_venue_favourite": false, "order_minimum": orderMinimum, "do_use_backend_pricing": "no",
	})
}

func (s *Server) items(w http.ResponseWriter, r *http.Request, slug string, search bool) {
	st := storeBySlug(slug)
	if st == nil {
		fail(w, http.StatusNotFound, "not_found")
		return
	}
	var in struct {
		Q       string   `json:"q"`
		ItemIDs []string `json:"item_ids"`
	}
	if !readBody(w, r, &in) {
		return
	}
	var out []*item
	if search {
		for i := range st.items {
			if matches(st.items[i].name, in.Q) {
				out = append(out, &st.items[i])
			}
		}
	} else {
		for _, id := range in.ItemIDs {
			if it := st.item(id); it != nil {
				out = append(out, it)
			}
		}
	}
	writeJSON(w, 200, catalogue(out))
}

func paymentMethods() map[string]any {
	other := func(id, title, icon string) map[string]any {
		return map[string]any{"element_type": "payment-method", "element_id": "method-" + id, "title": title, "icon": icon,
			"method": map[string]any{"type": id, "is_tokenized": false}, "is_selected": false, "is_enabled": true, "is_default": false}
	}
	card := map[string]any{"element_type": "payment-method", "element_id": "method-" + cardID, "title": "Card",
		"subtitle": "4111 11** **** 1234", "icon": "visa", "is_selected": true, "is_enabled": true, "is_default": true,
		"expiry_state": "valid", "method": map[string]any{"type": "card", "id": cardID, "is_tokenized": true,
			"masked_number": "4111 11** **** 1234", "expiry": map[string]any{"month": 12, "year": 2030}, "scheme": "visa", "card_bin": "411111"}}
	return map[string]any{"root_element": map[string]any{"element_type": "list", "element_id": "list-root", "title": "Payment methods",
		"children": []any{
			map[string]any{"element_type": "group", "element_id": "group-1", "title": "Credit and debit cards", "children": []any{card}},
			map[string]any{"element_type": "group", "element_id": "group-2", "title": "Other methods",
				"children": []any{other("applepay", "Apple Pay", "apple_pay"), other("googlepay", "Google Pay", "google_pay")}},
		}}}
}
