package yandex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
)

func TestOnlyListedCallsLeave(t *testing.T) {
	t.Parallel()
	const nr = "123456-12345678"
	q := func(kv ...string) url.Values {
		v := url.Values{}
		for i := 0; i < len(kv); i += 2 {
			v.Add(kv[i], kv[i+1])
		}
		return v
	}
	cancel := "/api/v2/orders/" + nr + "/cancel"
	type call struct {
		ordering bool
		method   string
		path     string
		query    url.Values
		giveUp   string
	}
	const get, post, put, del, patch = http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch

	allowed := []call{
		{method: post, path: "/eats/v1/launch/v2/native"},
		{method: get, path: "/api/v3/user/addresses"},
		{method: post, path: "/eats/v1/layout-constructor/v1/layout"},
		{method: post, path: "/eats/v1/full-text-search/v1/search"},
		{method: post, path: "/eats/v1/retail-catalog/v1/shop"},
		{method: post, path: "/api/v1/menu/search"},
		{method: get, path: "/api/v2/menu/retrieve/made_up-Place1", query: q("latitude", "51.1283", "longitude", "71.4305", "autoTranslate", "false")},
		{method: post, path: "/api/v1/cart", query: q("screen", "menu", "shippingType", "delivery", "soft_multi", "true", "is_delivery_without_address", "false",
			"plus_subscription_toggle_state", "false", "combo_subscription_toggle_state", "false", "autoTranslate", "false", "latitude", "1", "longitude", "2")},
		{method: put, path: "/api/v1/cart/12345"},
		{method: del, path: "/api/v1/cart/12345", query: q("placeSlug", "a-shop")},
		{method: del, path: "/api/v2/cart", query: q("placeSlug", "a-shop", "soft_multi", "true")},
		{method: post, path: "/eats/v1/cart/v2/multi-carts"},
		{method: post, path: "/eats/v1/cart/v2/full-carts", query: q("placeSlug", "a-shop")},
		{method: post, path: "/api/v2/cart/go-checkout", query: q("latitude", "1", "longitude", "2")},
		{method: post, path: "/eats/v1/orders-info/v1/orders"},
		{method: post, path: "/eats/v1/orders-info/v1/desktop/order-details"},
		{method: get, path: "/eats/v1/eats-orders-tracking/v1/tracking-for-desktop", query: q("order_nr", nr)},
		{method: post, path: "/eats/v1/eats-payments/v1/order/tracking"},
		{method: get, path: "/api/v1/orders/awaiting-payment"},
		{method: get, path: "/api/v1/orders/" + nr},
		{method: post, path: cancel, giveUp: nr},
		{ordering: true, method: post, path: "/api/v1/orders"},
	}

	var refused []call
	// Calls that no client makes, whether or not it may order.
	for _, ordering := range []bool{false, true} {
		for _, c := range []call{
			{method: post, path: "/eats/v1/eats-payments/v1/order/pay"},
			{method: post, path: "/eats/v1/bdu-action/cancel_order"},
			{method: post, path: "/eats/v1/orders-info/v1/remove-order"},
			{method: post, path: "/api/v2/orders/cancel"},
			{method: post, path: "/api/v1/orders/pickup"},
			{method: post, path: "/api/v1/orders/" + nr},
			{method: get, path: "/api/v1/orders/" + nr + "/cancel"},
			{method: get, path: "/api/v1/orders/statuses"},
			{method: post, path: "/eats/v1/eats-addresses/v2/address"},
			{method: post, path: "/api/v3/user/addresses"},
			{method: put, path: "/api/v3/user/addresses/1"},
			{method: del, path: "/api/v3/user/addresses/1"},
			{method: put, path: "/api/v1/user/profile"},
			{method: post, path: "/api/v1/user/cards"},
			{method: del, path: "/api/v1/user/cards/1"},
			{method: del, path: "/api/v1/cart/disabled-items"},
			{method: del, path: "/api/v1/cart/unavailable-promos"},
			{method: post, path: "/api/v1/cart/add_bulk"},
			{method: del, path: "/api/v1/cart"},
			{method: get, path: "/api/v1/cart/12345"},
			{method: patch, path: "/api/v1/cart/12345"},
			{method: put, path: "/api/v1/cart/12345/6"},
			{method: put, path: "/api/v1/cart/../orders"},
			{method: get, path: "/api/v3/user/addresses/"},
			{method: get, path: "/x/api/v3/user/addresses"},
			{method: get, path: "/api/v2/menu/retrieve/.."},
			{method: get, path: "/api/v2/menu/retrieve/a/b"},
			{method: get, path: "/api/v2/menu/retrieve/a%2Fb"},
			{method: get, path: "/api/v2/menu/retrieve/%2e%2e"},
			{method: get, path: "/api/v2/menu/retrieve/a.b"},
			{method: get, path: "/api/v2/menu/retrieve/a?b=1"},
			{method: get, path: "/api/v3/user/addresses", query: q("x", "1")},
			{method: post, path: "/api/v1/cart", query: q("place_slug", "a-shop")},
			{method: post, path: "/api/v1/cart", query: q("latitude", "1", "latitude", "2")},
			{method: del, path: "/api/v2/cart"},
			{method: del, path: "/api/v2/cart", query: q("placeSlug", "a-shop")},
			{method: del, path: "/api/v2/cart", query: q("placeSlug", "a-shop", "soft_multi", "false")},
			{method: del, path: "/api/v2/cart", query: q("soft_multi", "true")},
			{method: del, path: "/api/v2/cart", query: q("placeSlug", "")},
			{method: del, path: "/api/v2/cart", query: q("placeSlug", "a-shop", "placeSlug", "b-shop")},
			{method: del, path: "/api/v2/cart", query: q("placeSlug", "a/b")},
			{method: del, path: "/api/v2/cart", query: q("PlaceSlug", "a-shop")},
			{method: get, path: "/eats/v1/eats-orders-tracking/v1/tracking-for-desktop", query: q("order_nr", "1&x=2")},
			{method: post, path: cancel},
			{method: post, path: cancel, giveUp: "123456-99999999"},
			{method: post, path: "/api/v2/orders//cancel", giveUp: ""},
			{method: post, path: cancel, giveUp: nr, query: q("x", "1")},
		} {
			c.ordering = ordering
			refused = append(refused, c)
		}
	}
	refused = append(refused, call{method: post, path: "/api/v1/orders"})

	run := func(t *testing.T, tc call, token string) (int32, *Client, error) {
		var hits atomic.Int32
		var opts []ClientOption
		if tc.ordering {
			opts = append(opts, WithOrdering())
		}
		c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, `{}`)
		}, opts...)
		ctx := context.Background()
		if tc.giveUp != "" {
			ctx = WithGiveUp(ctx, tc.giveUp)
		}
		err := c.do(ctx, request{Method: tc.method, Path: tc.path, Query: tc.query, Token: token}, nil)
		return hits.Load(), c, err
	}
	for _, tc := range allowed {
		t.Run("allowed "+tc.method+" "+tc.path, func(t *testing.T) {
			if hits, _, err := run(t, tc, layout.Token); err != nil || hits != 1 {
				t.Errorf("err=%v hits=%d", err, hits)
			}
		})
	}
	for _, tc := range refused {
		t.Run("refused "+tc.method+" "+tc.path+" "+tc.query.Encode(), func(t *testing.T) {
			// With no token, any look at it would answer ErrUnauthorized instead.
			for _, token := range []string{layout.Token, ""} {
				hits, c, err := run(t, tc, token)
				var ref *RefusedError
				if !errors.As(err, &ref) || hits != 0 || len(c.logins) != 0 {
					t.Errorf("err=%v hits=%d kept=%d", err, hits, len(c.logins))
				}
			}
		})
	}
}

func TestACancelAlwaysSaysTheOrderWasNotPaid(t *testing.T) {
	t.Parallel()
	var body string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		_, _ = io.WriteString(w, `{}`)
	})
	err := c.do(WithGiveUp(context.Background(), "1-2"), request{Method: http.MethodPost, Path: "/api/v2/orders/1-2/cancel",
		Token: layout.Token, Body: map[string]string{"reasonCode": "client.self.accidentally_placed_order"}}, nil)
	if err != nil || body != `{"reasonCode":"client.self.did_not_pay"}` {
		t.Fatalf("err=%v body=%s", err, body)
	}
}
