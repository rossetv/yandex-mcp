package yandex

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"slices"
)

// rule is one allowed call: a path that is exact, or a pattern with one id or slug segment, and the
// query keys it may carry.
type rule struct {
	method string
	exact  string
	re     *regexp.Regexp
	query  []string
}

func (r rule) matches(method, path string) bool {
	if r.method != method {
		return false
	}
	if r.re != nil {
		return r.re.MatchString(path)
	}
	return r.exact == path
}

func pat(s string) *regexp.Regexp { return regexp.MustCompile(`^` + s + `$`) }

const (
	pathLaunch    = "/eats/v1/launch/v2/native"
	pathFullCarts = "/eats/v1/cart/v2/full-carts"
	pathCarts     = "/api/v2/cart"
	orderPrefix   = "/api/v1/orders/"
	cancelPrefix  = "/api/v2/orders/"
	cancelSuffix  = "/cancel"
)

var (
	cartQuery = []string{"latitude", "longitude", "screen", "shippingType", "autoTranslate",
		"plus_subscription_toggle_state", "combo_subscription_toggle_state", "soft_multi",
		"is_delivery_without_address", "placeSlug"}
	pointQuery = []string{"latitude", "longitude"}
)

var baseRules = []rule{
	{method: http.MethodPost, exact: pathLaunch},
	{method: http.MethodGet, exact: "/api/v3/user/addresses"},
	{method: http.MethodPost, exact: "/eats/v1/layout-constructor/v1/layout"},
	{method: http.MethodPost, exact: "/eats/v1/full-text-search/v1/search"},
	{method: http.MethodPost, exact: "/eats/v1/retail-catalog/v1/shop"},
	{method: http.MethodPost, exact: "/api/v1/menu/search"},
	{method: http.MethodGet, re: pat(`/api/v2/menu/retrieve/` + slugSeg), query: []string{"latitude", "longitude", "autoTranslate"}},
	{method: http.MethodPost, exact: "/api/v1/cart", query: cartQuery},
	{method: http.MethodPut, re: pat(`/api/v1/cart/` + lineSeg), query: cartQuery},
	{method: http.MethodDelete, re: pat(`/api/v1/cart/` + lineSeg), query: cartQuery},
	{method: http.MethodDelete, exact: pathCarts, query: cartQuery},
	{method: http.MethodPost, exact: "/eats/v1/cart/v2/multi-carts", query: cartQuery},
	{method: http.MethodPost, exact: pathFullCarts, query: cartQuery},
	{method: http.MethodPost, exact: "/api/v2/cart/go-checkout", query: pointQuery},
	{method: http.MethodPost, exact: "/eats/v1/orders-info/v1/orders"},
	{method: http.MethodPost, exact: "/eats/v1/orders-info/v1/desktop/order-details"},
	{method: http.MethodGet, exact: "/eats/v1/eats-orders-tracking/v1/tracking-for-desktop", query: []string{"order_nr"}},

	// What settles an order already made. None of these spends money.
	{method: http.MethodPost, exact: "/eats/v1/eats-payments/v1/order/tracking"},
	{method: http.MethodGet, exact: "/api/v1/orders/awaiting-payment"},
	{method: http.MethodGet, re: pat(orderPrefix + orderSeg)},
	{method: http.MethodPost, re: pat(cancelPrefix + orderSeg + cancelSuffix)},
}

// orderingRules are the calls that place an order. Only a client built with WithOrdering has them.
var orderingRules = []rule{
	{method: http.MethodPost, exact: "/api/v1/orders"},
}

type giveUpKey struct{}

// WithGiveUp lets the calls made with the context cancel the one unpaid order orderNr. Only the code
// that gives up an order nobody paid may use it.
func WithGiveUp(ctx context.Context, orderNr string) context.Context {
	return context.WithValue(ctx, giveUpKey{}, orderNr)
}

var cancelPath = pat(cancelPrefix + orderSeg + cancelSuffix)

func isCancel(method, path string) bool {
	return method == http.MethodPost && cancelPath.MatchString(path)
}

// allowed reports whether the call may be made at all.
func (c *Client) allowed(ctx context.Context, method, path string, query url.Values) bool {
	i := slices.IndexFunc(c.rules, func(r rule) bool { return r.matches(method, path) })
	if i < 0 {
		return false
	}
	for k, v := range query {
		if !slices.Contains(c.rules[i].query, k) || len(v) != 1 ||
			k == "placeSlug" && CheckSlug(v[0]) != nil || k == "order_nr" && CheckOrderNr(v[0]) != nil {
			return false
		}
	}
	// Without the store it names, this call may empty more than one basket.
	// Without soft_multi Yandex answers 204 and removes nothing.
	if method == http.MethodDelete && path == pathCarts && (!query.Has("placeSlug") || query.Get("soft_multi") != "true") {
		return false
	}
	if isCancel(method, path) {
		nr, _ := ctx.Value(giveUpKey{}).(string)
		return nr != "" && path == cancelPrefix+nr+cancelSuffix
	}
	return true
}
