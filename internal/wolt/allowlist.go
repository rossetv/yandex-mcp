package wolt

import (
	"net/http"
	"net/url"
	"regexp"
)

// Host names one of the Wolt hosts the client may call.
type Host int

const (
	HostRestaurant Host = iota // restaurant-api.wolt.com
	HostConsumer               // consumer-api.wolt.com
	HostAuth                   // authentication.wolt.com
	HostPayment                // payment-service.wolt.com
)

var defaultBases = map[Host]string{
	HostRestaurant: "https://restaurant-api.wolt.com",
	HostConsumer:   "https://consumer-api.wolt.com",
	HostAuth:       "https://authentication.wolt.com",
	HostPayment:    "https://payment-service.wolt.com",
}

// rule is one allowed call: a path that is exact, or a pattern with one id or slug segment.
type rule struct {
	method string
	host   Host
	exact  string
	re     *regexp.Regexp
}

func (r rule) matches(method string, host Host, path string) bool {
	if r.method != method || r.host != host {
		return false
	}
	if r.re != nil {
		return r.re.MatchString(path)
	}
	return r.exact == path
}

const (
	slugSeg = `[a-z0-9-]{1,100}`
	idSeg   = `[0-9a-f]{24}`
)

func pat(s string) *regexp.Regexp { return regexp.MustCompile(`^` + s + `$`) }

var baseRules = []rule{
	{http.MethodPost, HostAuth, "/v1/wauth2/access_token", nil},
	{http.MethodGet, HostRestaurant, "/v2/delivery/info", nil},
	{http.MethodPost, HostRestaurant, "/v1/pages/search", nil},
	{http.MethodGet, HostConsumer, "", pat(`/order-xp/web/v1/venue/slug/` + slugSeg + `/dynamic/`)},
	{http.MethodPost, HostConsumer, "", pat(`/consumer-api/consumer-assortment/v1/venues/slug/` + slugSeg + `/assortment/items/search`)},
	{http.MethodPost, HostConsumer, "", pat(`/consumer-api/consumer-assortment/v1/venues/slug/` + slugSeg + `/assortment/items`)},
	{http.MethodGet, HostConsumer, "/order-xp/web/v1/pages/baskets", nil},
	{http.MethodPost, HostConsumer, "/order-xp/v1/baskets", nil},
	{http.MethodPost, HostConsumer, "/order-xp/v1/baskets/bulk/delete", nil},
	{http.MethodPost, HostConsumer, "/order-xp/web/v2/pages/checkout", nil},
	{http.MethodPost, HostPayment, "/v1/payment-methods/checkout", nil},
	{http.MethodGet, HostConsumer, "/order-xp/web/v1/pages/orders", nil},
	{http.MethodGet, HostRestaurant, "/v2/order_details/by_ids", nil},
	{http.MethodGet, HostConsumer, "/order-tracking-api/v1/order_history/", nil},
	{http.MethodGet, HostRestaurant, "", pat(`/v2/order_details/purchase_tracking/` + idSeg)},
}

// orderingRules are the calls that place an order. Only a client built with WithOrdering has them.
var orderingRules = []rule{
	{http.MethodPost, HostRestaurant, "/v2/purchases", nil},
	{http.MethodPost, HostRestaurant, "/v1/post-checkout-config", nil},
}

// allowTransport refuses, before anything leaves, a request that is not in the table.
type allowTransport struct {
	next  http.RoundTripper
	hosts map[Host]string // the authority (host:port) each Host is reached at
	rules []rule
}

func newAllowTransport(next http.RoundTripper, bases map[Host]string, ordering bool) (*allowTransport, error) {
	t := &allowTransport{next: next, hosts: map[Host]string{}, rules: append([]rule(nil), baseRules...)}
	if ordering {
		t.rules = append(t.rules, orderingRules...)
	}
	for h, b := range bases {
		u, err := url.Parse(b)
		if err != nil || u.Host == "" {
			return nil, &url.Error{Op: "parse", URL: "", Err: errBadBase}
		}
		t.hosts[h] = u.Host
	}
	return t, nil
}

func (t *allowTransport) allowed(r *http.Request) bool {
	if r.URL.User != nil {
		return false
	}
	for _, ru := range t.rules {
		if t.hosts[ru.host] == r.URL.Host && ru.matches(r.Method, ru.host, r.URL.Path) {
			return true
		}
	}
	return false
}

func (t *allowTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !t.allowed(r) {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, &RefusedError{Method: r.Method, Host: r.URL.Host, Path: r.URL.Path}
	}
	return t.next.RoundTrip(r)
}
