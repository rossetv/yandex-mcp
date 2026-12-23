package devwolt

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"
)

type basket struct {
	id      string
	venue   *store
	lines   []line
	updated int64 // unix seconds
}

type line struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Count    int             `json:"count"`
	Price    *int64          `json:"price"`
	Options  json.RawMessage `json:"options"`
	Subst    json.RawMessage `json:"substitution_settings"`
	Weighted json.RawMessage `json:"weighted_item_info"`
}

func (b *basket) subtotal() (sum int64) {
	for _, l := range b.lines {
		sum += *l.Price
	}
	return sum
}

func raw(m json.RawMessage) any {
	if len(m) == 0 {
		return nil
	}
	return m
}

// basketsJSON must be called without the lock held.
func (s *Server) basketsJSON() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	bs := make([]*basket, 0, len(s.baskets))
	for _, b := range s.baskets {
		bs = append(bs, b)
	}
	sort.Slice(bs, func(i, j int) bool { return bs[i].id < bs[j].id })
	out := []any{}
	for _, b := range bs {
		items := []any{}
		for _, l := range b.lines {
			it := b.venue.item(l.ID)
			items = append(items, map[string]any{"id": l.ID, "name": l.Name, "count": l.Count, "price": *l.Price,
				"is_available": it != nil && it.stock > 0, "options": raw(l.Options),
				"substitution_settings": raw(l.Subst), "weighted_item_info": raw(l.Weighted)})
		}
		out = append(out, map[string]any{"id": b.id, "total": euro(b.subtotal()), "timestamp_updated": b.updated, "items": items,
			"venue": map[string]any{"id": b.venue.id, "name": b.venue.name, "slug": b.venue.slug, "country": "FIN",
				"city_slug": "helsinki", "language": "en", "product_line": "grocery", "available": true}})
	}
	return map[string]any{"baskets": out}
}

func (s *Server) writeBasket(w http.ResponseWriter, r *http.Request) {
	var in struct {
		VenueID string `json:"venue_id"`
		Items   []line `json:"items"`
	}
	if !readBody(w, r, &in) {
		return
	}
	st := storeByID(in.VenueID)
	if st == nil {
		fail(w, http.StatusBadRequest, "unknown_venue")
		return
	}
	for _, l := range in.Items {
		if l.ID == "" || l.Count < 1 || l.Price == nil {
			fail(w, http.StatusBadRequest, "bad_line")
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(in.Items) == 0 {
		delete(s.baskets, st.id)
		writeJSON(w, 200, map[string]any{})
		return
	}
	b := s.baskets[st.id]
	if b == nil {
		s.basketSeq++
		b = &basket{id: fmt.Sprintf("%024x", s.basketSeq), venue: st}
		s.baskets[st.id] = b
	}
	b.lines, b.updated = in.Items, time.Now().Unix()
	writeJSON(w, 200, map[string]any{})
}

// SetBasketTime makes the basket at the store say that it was last changed at at.
func (s *Server) SetBasketTime(storeID string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.baskets[storeID]; b != nil {
		b.updated = at.Unix()
	}
}

func (s *Server) deleteBaskets(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []string `json:"ids"`
	}
	if !readBody(w, r, &in) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range in.IDs {
		for v, b := range s.baskets {
			if b.id == id {
				delete(s.baskets, v)
			}
		}
	}
	writeJSON(w, 200, map[string]any{})
}

// weight is what a bill request and an order say of a line sold by weight.
type weight struct {
	Count     int    `json:"count"`
	Grams     int    `json:"purchased_weight_in_grams"`
	InputType string `json:"weighted_item_input_type"`
	PerKg     int64  `json:"price_per_kg"`
	GramsStep int    `json:"grams_per_step"`
}

// of reports whether w is a whole weight of the item.
func (w weight) of(it *item) bool {
	return it != nil && it.perKg > 0 && w.Grams > 0 && w.Grams%it.gramsStep == 0 &&
		w == weight{Count: it.pieces(w.Grams), Grams: w.Grams, InputType: it.inputType(), PerKg: it.perKg, GramsStep: it.gramsStep}
}

func (s *Server) checkout(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Plan struct {
			Venue struct {
				ID string `json:"id"`
			} `json:"venue"`
			Items []struct {
				ID        string  `json:"id"`
				EndAmount int64   `json:"end_amount"`
				Weighted  *weight `json:"weighted"`
			} `json:"menu_items"`
		} `json:"purchase_plan"`
	}
	if !readBody(w, r, &in) {
		return
	}
	// As Wolt does, bill the prices that were sent, whatever the basket or the catalogue says, and hold a
	// fifth more for what is sold by weight.
	var sent, hold int64
	if st := storeByID(in.Plan.Venue.ID); st != nil {
		for _, l := range in.Plan.Items {
			sent += l.EndAmount
			if l.Weighted == nil {
				continue
			}
			if !l.Weighted.of(st.item(l.ID)) {
				fail(w, http.StatusBadRequest, "bad_weight")
				return
			}
			hold += (l.EndAmount + 2) / 5
		}
	}
	s.mu.Lock()
	b := s.baskets[in.Plan.Venue.ID]
	var sub int64
	if b != nil {
		sub = b.subtotal()
		if len(in.Plan.Items) > 0 {
			sub = sent
		}
	}
	s.mu.Unlock()
	if b == nil {
		fail(w, http.StatusBadRequest, "empty_basket")
		return
	}
	var small int64
	toasts := []any{}
	if sub < orderMinimum {
		small = smallFee
		toasts = append(toasts, map[string]any{"text": "Orders below " + euro(orderMinimum) + " include a small order fee", "type": "SMALL_ORDER_FEE"})
	}
	total := sub + hold + bagFee + small + serviceFee + deliveryFee
	row := func(label string, cents int64, style string) map[string]any {
		return map[string]any{"template": "amount_row", "label": label, "amount": amount(cents), "style": style, "display_as_free": false}
	}
	rows := []any{row("Item subtotal", sub, "default")}
	if hold > 0 {
		rows = append(rows, row("Reserved for weight-based items", hold, "default"))
	}
	rows = append(rows, row("Bag", bagFee, "default"))
	if small > 0 {
		rows = append(rows, row("Small order fee", small, "default"))
	}
	rows = append(rows, row("Service fee", serviceFee, "default"), row("Delivery (1.8 km)", deliveryFee, "default"), row("Total", total, "bold"))
	writeJSON(w, 200, map[string]any{
		"payable_amount": total, "checkout_rows": rows, "toasts": toasts, "toast": nil, "purchasing_disabled": nil,
		"call_to_action":      map[string]any{"value": "Continue", "style": "DEFAULT", "enabled": true},
		"telemetry":           map[string]any{"delivery_price": deliveryFee, "service_fee": serviceFee, "small_order_fee": small},
		"purchase_validation": map[string]any{"end_amount": total, "delivery_price": deliveryFee, "bag_fee": bagFee},
		"payment_breakdown": map[string]any{"total": amount(total), "parts": []any{map[string]any{
			"amount": amount(total), "payment_method": map[string]any{"id": cardID, "type": "card"}}}},
		"id": "3827f5c818faa135bfcae92262d6f868",
	})
}
