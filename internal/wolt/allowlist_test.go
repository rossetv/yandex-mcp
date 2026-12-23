package wolt

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type okTransport struct{ sent int }

func (o *okTransport) RoundTrip(*http.Request) (*http.Response, error) {
	o.sent++
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

func TestAllowlist(t *testing.T) {
	const id = "0123456789abcdef01234567"
	cases := []struct {
		name     string
		ordering bool
		method   string
		url      string
		want     bool
	}{
		{"refresh", false, "POST", "https://authentication.wolt.com/v1/wauth2/access_token", true},
		{"slug path", false, "GET", "https://consumer-api.wolt.com/order-xp/web/v1/venue/slug/some-shop-1/dynamic/", true},
		{"items vs items/search both allowed", false, "POST", "https://consumer-api.wolt.com/consumer-api/consumer-assortment/v1/venues/slug/a-b/assortment/items/search", true},
		{"query is free", false, "GET", "https://restaurant-api.wolt.com/v2/delivery/info?lat=1&lon=2", true},
		{"wrong method", false, "GET", "https://authentication.wolt.com/v1/wauth2/access_token", false},
		{"delete on baskets", false, "DELETE", "https://consumer-api.wolt.com/order-xp/v1/baskets", false},
		{"extra segment", false, "POST", "https://consumer-api.wolt.com/order-xp/v1/baskets/extra", false},
		{"two slug segments", false, "GET", "https://consumer-api.wolt.com/order-xp/web/v1/venue/slug/a/b/dynamic/", false},
		{"traversal", false, "GET", "https://consumer-api.wolt.com/order-xp/web/v1/venue/slug/../x/dynamic/", false},
		{"encoded traversal", false, "GET", "https://consumer-api.wolt.com/order-xp/web/v1/venue/slug/%2e%2e/dynamic/", false},
		{"uppercase slug", false, "GET", "https://consumer-api.wolt.com/order-xp/web/v1/venue/slug/ABC/dynamic/", false},
		{"more before a pattern path", false, "GET", "https://consumer-api.wolt.com/x/order-xp/web/v1/venue/slug/a/dynamic/", false},
		{"more after a pattern path", false, "GET", "https://consumer-api.wolt.com/order-xp/web/v1/venue/slug/a/dynamic/x", false},
		{"userinfo", false, "GET", "https://user:pw@consumer-api.wolt.com/order-xp/web/v1/pages/baskets", false},
		{"other host", false, "GET", "https://example.com/v2/delivery/info", false},
		{"right path on wrong wolt host", false, "GET", "https://consumer-api.wolt.com/v2/delivery/info", false},
		{"purchase without ordering", false, "POST", "https://restaurant-api.wolt.com/v2/purchases", false},
		{"post-checkout without ordering", false, "POST", "https://restaurant-api.wolt.com/v1/post-checkout-config", false},
		{"tracking without ordering", false, "GET", "https://restaurant-api.wolt.com/v2/order_details/purchase_tracking/" + id, true},
		{"order history", false, "GET", "https://consumer-api.wolt.com/order-tracking-api/v1/order_history/?limit=10", true},
		{"purchase with ordering", true, "POST", "https://restaurant-api.wolt.com/v2/purchases", true},
		{"post-checkout with ordering", true, "POST", "https://restaurant-api.wolt.com/v1/post-checkout-config", true},
		{"tracking with ordering", true, "GET", "https://restaurant-api.wolt.com/v2/order_details/purchase_tracking/" + id, true},
		{"tracking bad id with ordering", true, "GET", "https://restaurant-api.wolt.com/v2/order_details/purchase_tracking/xyz", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := &okTransport{}
			at, err := newAllowTransport(next, defaultBases, tc.ordering)
			if err != nil {
				t.Fatal(err)
			}
			req, _ := http.NewRequest(tc.method, tc.url, nil)
			resp, err := at.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			var ref *RefusedError
			if tc.want && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.want && (!errors.As(err, &ref) || next.sent != 0) {
				t.Fatalf("not refused before sending: err=%v sent=%d", err, next.sent)
			}
		})
	}
}
