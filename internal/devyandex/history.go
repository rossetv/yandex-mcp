package devyandex

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

func init() {
	routes["POST /eats/v1/orders-info/v1/orders"] = (*Server).orderList
	routes["POST /eats/v1/orders-info/v1/desktop/order-details"] = (*Server).orderDetails
	routes["GET /eats/v1/eats-orders-tracking/v1/tracking-for-desktop"] = (*Server).tracking
}

const historyPage = 5

// storeZone is the stores' own time, in which the list dates an order.
var storeZone = time.FixedZone("Asia/Almaty", 5*60*60)

// pastOrders is what each person ordered before the Server started: seven for UserA, one for UserB.
func pastOrders(places []*place) []*order {
	var out []*order
	for i, owner := range []string{UserB, UserA, UserA, UserA, UserA, UserA, UserA, UserA} {
		p := places[0]
		if i%2 == 0 {
			p = places[slices.IndexFunc(places, func(p *place) bool { return p.slug == "green_crate" })]
		}
		out = append(out, &order{
			nr: "2612" + time.Date(2026, 12, 1+i, 0, 0, 0, 0, time.UTC).Format("02") + "-00000001", owner: owner, place: p,
			items: p.items[:2], quantities: []int{2, 1},
			total: 3000 + 100*i, created: time.Date(2026, 12, 1+i, 18, 46, 0, 0, time.UTC), over: "delivered", hidden: true,
		})
	}
	return out
}

// words is what an order's status reads as, and the tracking's word for it.
func (o *order) words() (text, status string) {
	switch o.over {
	case "done":
		return "Paid", "call_center_confirmed" //nolint:misspell // wire text
	case "cancelled":
		return "Cancelled", "cancelled"
	case "delivered":
		return "Delivered", "delivered"
	}
	return "Awaiting payment", "created"
}

func (o *order) active() bool { return o.over != "cancelled" && o.over != "delivered" }

// orderList gives the newest first; the cursor is the number of the last order already given.
func (s *Server) orderList(c *call) (int, any) {
	if c.person == nil {
		return signedOut()
	}
	var in struct {
		Limit int `json:"goods_items_limit"`
		Page  struct {
			Cursor string `json:"cursor"`
		} `json:"pagination_settings"`
	}
	if !c.decode(&in) {
		return badRequest("body", "Invalid JSON")
	}
	var own []*order
	for _, o := range slices.Backward(s.orders) {
		if o.owner == c.person.uid {
			own = append(own, o)
		}
	}
	if in.Page.Cursor != "" {
		i := slices.IndexFunc(own, func(o *order) bool { return o.nr == in.Page.Cursor })
		if i < 0 {
			return badRequest("cursor", "Unknown cursor")
		}
		own = own[i+1:]
	}
	orders, cursor := []any{}, ""
	for _, o := range own[:min(len(own), historyPage)] {
		text, _ := o.words()
		items := []any{}
		for _, it := range o.items[:min(len(o.items), max(in.Limit, 0))] {
			items = append(items, map[string]any{"title": it.name, "image_url_pattern": it.picture})
		}
		widgets := map[string]any{
			"general": map[string]any{
				"name": o.place.name, "date": o.created.In(storeZone).Format("2 January 15:04"), "cost_value": money(o.total), "currency": currency(),
				"status": map[string]any{"text": text}, "deeplink": "eda.yandex://order_nr_" + o.nr,
			},
			"goods": map[string]any{"items": items, "total_items_number": len(o.items)},
		}
		// One that was cancelled is still followed, and then its status is there alone.
		if o.active() || o.over == "cancelled" {
			if o.over == "cancelled" {
				widgets["general"].(map[string]any)["status"] = map[string]any{"text": ""}
			}
			widgets["progress_bar_tracking"] = map[string]any{"title": text, "deeplink": "eda.yandex://tracking_order_nr_" + o.nr}
		}
		orders, cursor = append(orders, map[string]any{"order_nr": o.nr, "widgets": widgets}), o.nr
	}
	return http.StatusOK, map[string]any{
		"orders":              orders,
		"pagination_settings": map[string]any{"cursor": cursor, "has_more": len(own) > historyPage},
		"update_settings":     map[string]any{"update_period": 60, "order_nrs_to_update": []string{}},
	}
}

func trackedOrder(o *order) map[string]any {
	title, _ := o.words()
	subtitle, steps, buttons := "", 4, []any{}
	if o.active() {
		steps = 1
		// A paid order's tracking is titled by its arrival, not by the status the list shows.
		if o.over == "done" {
			at := func(after time.Duration) string { return o.created.Add(after).In(storeZone).Format("15:04") }
			title, subtitle = "Will arrive at "+at(35*time.Minute)+"−"+at(45*time.Minute), "Your order is being prepared"
		}
		buttons = append(buttons, map[string]any{"title": "Cancel order", "action": map[string]any{
			"type": "call_bdu_action_endpoint",
			"payload": map[string]any{"action_type": "cancel_order", "confirmation_dialog": map[string]any{
				"title": "Cancel the order?", "description": "", "submit_button_text": "Cancel order", "cancel_button_text": "Keep",
			}},
		}})
	}
	return map[string]any{
		"order_nr": o.nr, "title": title, "subtitle": subtitle,
		"progress_bar": map[string]any{"steps": map[string]any{"steps_amount": 4, "active_steps_amount": steps}},
		"map":          map[string]any{"points": []any{}, "routes": []any{}}, "buttons": buttons,
	}
}

func (s *Server) orderDetails(c *call) (int, any) {
	if c.person == nil {
		return signedOut()
	}
	var in struct {
		Nr string `json:"order_nr"`
	}
	if !c.decode(&in) {
		return badRequest("order_nr", "required")
	}
	o := s.ownOrder(c.person, in.Nr)
	if o == nil {
		return http.StatusNotFound, map[string]any{"code": 404, "err": "Order not found"}
	}
	products := []any{}
	for i, it := range o.items {
		amount := it.size
		if n := o.quantities[i]; n > 1 {
			amount = strings.TrimSuffix(fmt.Sprintf("%d × %s", n, it.size), " × ")
		}
		products = append(products, map[string]any{"payload": map[string]any{"product": map[string]any{
			"name": map[string]any{"value": it.name}, "actual_measurement": map[string]any{"value": amount},
			"price": map[string]any{"actual_price": map[string]any{"price_value": it.now()}},
		}}})
	}
	return http.StatusOK, map[string]any{
		"order": map[string]any{
			"order_nr": o.nr, "currency": currency(),
			"header":       map[string]any{"created_at": o.created.In(storeZone).Format(time.RFC3339), "receipts": []any{}},
			"main_section": map[string]any{"type": "tracking", "payload": map[string]any{"tracked_order": trackedOrder(o)}},
			"sections": []any{
				map[string]any{"type": "rows", "payload": map[string]any{"title": "Address", "rows": []any{
					map[string]any{"type": "one_side_row", "payload": map[string]any{"text": map[string]any{"type": "title", "payload": map[string]any{
						"title": map[string]any{"value": "Example Street 1"}, "subtitle": map[string]any{"value": "Entrance 2"},
					}}}},
					map[string]any{"type": "two_side_row", "payload": map[string]any{
						"left_part": map[string]any{"type": "title_with_headtitle", "payload": map[string]any{"title": map[string]any{"value": o.place.name}}},
						"right_part": map[string]any{"text": map[string]any{"type": "text_button", "payload": map[string]any{
							"text": map[string]any{"value": "Open"},
						}}},
					}},
				}}},
				map[string]any{"type": "products", "payload": map[string]any{
					"blocks": []any{map[string]any{"payload": map[string]any{"rows": products}}},
				}},
				map[string]any{"type": "rows", "payload": map[string]any{"title": o.place.name, "rows": []any{
					map[string]any{"type": "two_side_row", "payload": map[string]any{
						"left_part": map[string]any{"type": "title", "payload": map[string]any{"value": "Total"}},
						"right_part": map[string]any{"text": map[string]any{"type": "price", "payload": map[string]any{
							"actual_price": map[string]any{"price_value": money(o.total)},
						}}},
					}},
				}}},
			},
		},
		"update_settings": map[string]any{"period_s": 60},
	}
}

func (s *Server) tracking(c *call) (int, any) {
	if c.person == nil {
		return signedOut()
	}
	o := s.ownOrder(c.person, c.r.URL.Query().Get("order_nr"))
	if o == nil {
		return http.StatusNotFound, map[string]any{"code": 404, "err": "Order not found"}
	}
	_, status := o.words()
	tracked := trackedOrder(o)
	return http.StatusOK, map[string]any{
		"polling_policy": map[string]any{"full_update_after": 15},
		"tracked_order":  tracked,
		"analytics": map[string]any{
			"business_type": o.place.business, "place_name": o.place.name, "place_slug": o.place.slug,
			"order_status": status, "title": tracked["title"], "subtitle": tracked["subtitle"],
		},
	}
}
