package devwolt

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

type order struct {
	id, status string
	venue      *store
	lines      []line
	placed     time.Time
}

// Order statuses the server plays, as Wolt's order details give them.
const (
	StatusReceived     = "received"
	StatusAcknowledged = "acknowledged"
	StatusDelivered    = "delivered"
	StatusUnpaid       = "deferred_payment_failed" // only orderHistory lists it, as at Wolt
)

// words is what the order list says for a status.
func words(status string) (text, kind string) {
	switch status {
	case StatusDelivered:
		return "Delivered", "DELIVERED"
	}
	return "In progress", "IN_PROGRESS"
}

// AddOrder puts an order of the store's items (item id to count) into the person's history and
// returns its id. For an item sold by weight the number is grams, and the line carries them. A
// status of "" means received.
func (s *Server) AddOrder(storeID string, counts map[string]int, status string, placed time.Time) string {
	st := storeByID(storeID)
	if st == nil {
		return ""
	}
	var lines []line
	for _, it := range st.items {
		n := counts[it.id]
		if n <= 0 {
			continue
		}
		l := line{ID: it.id, Name: it.name, Count: n}
		p := it.price * int64(n)
		if it.perKg > 0 {
			p = (it.perKg*int64(n) + 500) / 1000
			l.Count = 1
			l.Weighted = json.RawMessage(fmt.Sprintf(`{"count":%d,"purchased_weight_in_grams":%d}`, it.pieces(n), n))
		}
		l.Price = &p
		lines = append(lines, l)
	}
	return s.addOrder(st, lines, status, placed)
}

func (s *Server) addOrder(st *store, lines []line, status string, placed time.Time) string {
	if status == "" {
		status = StatusReceived
	}
	o := &order{status: status, venue: st, placed: placed, lines: lines}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.orderSeq++
	o.id = fmt.Sprintf("%024x", 0xa0000+s.orderSeq)
	s.orders = append(s.orders, o)
	if len(s.orders) > maxKept {
		s.orders = append(s.orders[:0], s.orders[len(s.orders)-maxKept:]...)
	}
	return o.id
}

func (o *order) itemsTotal() (sum int64) {
	for _, l := range o.lines {
		sum += *l.Price
	}
	return sum
}

// total is what the checkout charges, without what it holds for items sold by weight: the items, the bag,
// a small order fee below the minimum, and the service and delivery fees.
func (o *order) total() int64 {
	sum := o.itemsTotal()
	t := sum + bagFee + serviceFee + deliveryFee
	if sum < orderMinimum {
		t += smallFee
	}
	return t
}

func (o *order) items(forList bool) []any {
	out := []any{}
	for _, l := range o.lines {
		m := map[string]any{"id": l.ID, "name": l.Name, "count": l.Count, "end_amount": *l.Price}
		if forList {
			m["is_available"] = true
			m["weighted_item_info"] = raw(l.Weighted)
		} else {
			m["price"] = *l.Price
		}
		out = append(out, m)
	}
	return out
}

// OrdersPerPage is how many orders one page of the order list holds.
const OrdersPerPage = 50

// ordersPage answers one page of the order list, newest first: the latest orders for token "", else
// the ones older than the order the token names. It gives false for a token it never gave.
func (s *Server) ordersPage(token string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var listed []*order
	for i := len(s.orders) - 1; i >= 0; i-- {
		if s.orders[i].status != StatusUnpaid {
			listed = append(listed, s.orders[i])
		}
	}
	if token != "" {
		at := slices.IndexFunc(listed, func(o *order) bool { return "older-than-"+o.id == token })
		if at < 0 {
			return nil, false
		}
		listed = listed[at+1:]
	}
	var next any
	if len(listed) > OrdersPerPage {
		listed = listed[:OrdersPerPage]
		next = "older-than-" + listed[OrdersPerPage-1].id
	}
	out := []any{}
	for _, o := range listed {
		text, kind := words(o.status)
		cta := map[string]any{"enabled": true, "link": "REORDER", "value": "Order again"}
		if o.status != StatusDelivered {
			cta = map[string]any{"enabled": true, "link": "ORDER_TRACKING", "value": "Track order"}
		}
		out = append(out, map[string]any{
			"call_to_action": cta,
			"purchase_id":    o.id,
			"timestamp":      o.placed.Format("02/01/2006, 15:04"),
			"total":          fmt.Sprintf("EUR%d.%02d", o.total()/100, o.total()%100),
			"status":         map[string]any{"value": text, "style": "LIME"},
			"telemetry":      map[string]any{"end_amount": o.total(), "order_status_type": kind},
			"items":          o.items(true),
			"venue": map[string]any{"id": o.venue.id, "slug": o.venue.slug, "name": o.venue.name,
				"city": "Helsinki", "country": "FIN", "language": "en", "product_line": "grocery"},
		})
	}
	return map[string]any{"orders": out, "next_page_token": next}, true
}

// orderHistory answers the list that also has the orders whose payment failed, newest first.
func (s *Server) orderHistory() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []any{}
	for i := len(s.orders) - 1; i >= 0; i-- {
		o := s.orders[i]
		total := fmt.Sprintf("EUR%d.%02d", o.total()/100, o.total()%100)
		if o.status == StatusUnpaid {
			total = "--"
		}
		out = append(out, map[string]any{
			"purchase_id": o.id, "status": o.status, "received_at": o.placed.Format("02/01/2006, 15:04"), "venue_name": o.venue.name,
			"total_amount": total, "is_active": o.status != StatusDelivered && o.status != StatusUnpaid, "payment_time_ts": o.placed.UnixMilli(),
		})
	}
	return map[string]any{"orders": out}
}

// orderTracking answers the details of one order, with why its payment failed.
func (s *Server) orderTracking(w http.ResponseWriter, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.orders {
		if o.id != id {
			continue
		}
		d := map[string]any{
			"order_id": o.id, "order_number": "512", "status": o.status, "currency": "EUR", "venue_id": o.venue.id, "venue_name": o.venue.name,
			"payment_amount": o.total(), "payment_time": map[string]any{"$date": o.placed.UnixMilli()},
			"payment_method": map[string]any{"id": cardID, "type": "card", "provider": "devpay"},
		}
		if o.status == StatusUnpaid {
			d["rejection_reason"] = map[string]any{"message": "Payment authorization failed", "rejection_key": 10, "rejection_type": "customer"}
		}
		writeJSON(w, 200, map[string]any{"order_details": d, "expires_in_seconds": 30})
		return
	}
	fail(w, http.StatusNotFound, "not_found")
}

// orderDetails answers the details of the orders named in ?purchases=a,b.
func (s *Server) orderDetails(w http.ResponseWriter, r *http.Request) {
	want := strings.Split(r.URL.Query().Get("purchases"), ",")
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []any{}
	for _, o := range s.orders {
		for _, id := range want {
			if o.id != id {
				continue
			}
			d := map[string]any{
				"order_id": o.id, "order_number": "512", "status": o.status, "currency": "EUR",
				"venue_id": o.venue.id, "venue_name": o.venue.name, "venue_country": "FIN",
				"venue_url":      "https://wolt.com/en/fin/helsinki/venue/" + o.venue.slug,
				"payment_amount": o.total(), "items_price": o.itemsTotal(), "delivery_price": deliveryFee, "service_fee": serviceFee,
				"payment_time": map[string]any{"$date": o.placed.UnixMilli()},
				"items":        o.items(false), "client_pre_estimate": "30-40", "eta_display_variant": "range_latest",
			}
			if o.status != StatusDelivered {
				d["delivery_handshake_code"] = "482"
			}
			out = append(out, d)
		}
	}
	writeJSON(w, 200, map[string]any{"order_details": out, "expires_in_seconds": 30})
}
