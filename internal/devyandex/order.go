package devyandex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"time"
)

func init() {
	routes["POST /api/v1/orders"] = (*Server).createOrder
	routes["GET /api/v1/orders/awaiting-payment"] = (*Server).awaitingPayment
	routes["POST /api/v2/orders/{nr}/cancel"] = (*Server).cancelOrder
}

type order struct {
	nr, owner       string
	place           *place
	cart            map[string]any // as it was when ordered
	items           []*item
	quantities      []int // of each of items
	total           int   // what the person pays
	created, listed time.Time
	hidden          bool // never listed as awaiting payment
	steps           []step
	reads           int
	over            string // how it ended: done, cancelled or delivered; empty while unpaid
	pay             Payment
}

// NeverListed, given to LoseOrderAnswer, keeps the order out of awaiting-payment for good.
const NeverListed time.Duration = -1

// cut as a status closes the connection with no answer.
const cut = -1

type nextOrder struct {
	status      int
	answer      any
	lost        bool // the order is made before the answer goes wrong
	listedAfter time.Duration
}

// RefuseOrder refuses the next order with Yandex's own kind of error body; no order is made.
func (s *Server) RefuseOrder(code int, words string) {
	s.set(func() {
		s.next = &nextOrder{status: http.StatusBadRequest, answer: map[string]any{"code": code, "err": words}}
	})
}

// CaptchaOrder answers the next order with a robot check; no order is made.
func (s *Server) CaptchaOrder() {
	s.set(func() {
		s.next = &nextOrder{status: http.StatusOK, answer: map[string]any{"type": "captcha", "captcha": map[string]any{}}}
	})
}

// LoseOrderAnswer makes the next order and then loses the answer: status 0 cuts the connection,
// any other (500, say) is sent with no body. awaiting-payment shows the order listedAfter later,
// or never with NeverListed.
func (s *Server) LoseOrderAnswer(status int, listedAfter time.Duration) {
	if status == 0 {
		status = cut
	}
	s.set(func() { s.next = &nextOrder{status: status, lost: true, listedAfter: listedAfter} })
}

type orderBody struct {
	PaymentMethod int    `json:"payment_method_id"`
	Phone         string `json:"phone"`
	ChangeOn      int    `json:"change_on"`
	Persons       *int   `json:"persons_quantity"`
	Information   struct {
		Type     string `json:"type"`
		ID       string `json:"id"`
		Cost     string `json:"costForCustomer"`
		Currency string `json:"currency"`
	} `json:"payment_information"`
	Extended []struct {
		Type         string   `json:"type"`
		LeaveAtDoor  *bool    `json:"leave_at_the_door"`
		AgreementIDs []string `json:"agreement_ids"`
	} `json:"extended_options"`
	Payment *struct {
		RecentlyLinked bool `json:"recently_link_cards"`
	} `json:"payment"`
	Slug      string         `json:"place_slug"`
	Address   map[string]any `json:"address"`
	Plus      bool           `json:"plus_subscription_toggle_state"`
	RequestID string         `json:"request_id"`
	Code      string         `json:"code"`
	AddressID string         `json:"user_address_id"`
}

// wholeAddress checks that what the courier needs of the saved address was sent, and the two lists
// the site adds.
func wholeAddress(saved, sent map[string]any) bool {
	for _, key := range []string{"country", "city", "street", "house", "entrance", "floor", "office", "comment", "uri", "full_text", "short_text", "location"} {
		got, ok := sent[key]
		if !ok {
			got = ""
		}
		if !reflect.DeepEqual(got, saved[key]) {
			return false
		}
	}
	for _, key := range []string{"areas", "districts"} {
		if _, ok := sent[key].([]any); !ok {
			return false
		}
	}
	return true
}

// checkOrder refuses a body that is not what the site would send for a current offer of this cart.
func (s *Server) checkOrder(c *call, in *orderBody) (offer, *place, *cart, int, any) {
	bad := func(field, words string) (offer, *place, *cart, int, any) {
		status, answer := badRequest(field, words)
		return offer{}, nil, nil, status, answer
	}
	refuse := func(words string) (offer, *place, *cart, int, any) {
		return offer{}, nil, nil, http.StatusBadRequest, map[string]any{"code": 400, "err": words}
	}
	dec := json.NewDecoder(bytes.NewReader(c.body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(in); err != nil {
		return bad("body", err.Error())
	}
	p, k := s.place(in.Slug), s.carts[c.owner][in.Slug]
	if p == nil || k == nil {
		return refuse("Cart not found")
	}
	offers := s.offers(c.person.uid, p, k)
	i := slices.IndexFunc(offers, func(o offer) bool { return o.requestID == in.RequestID })
	if i < 0 {
		return refuse("The offer is no longer current")
	}
	o := offers[i]
	if p.closed || s.checkout.NotNow {
		return refuse("Delivery as soon as possible is not available")
	}
	info := in.Information
	switch saved := savedAddress(c.person, in.Address); {
	case in.PaymentMethod != 5:
		return bad("payment_method_id", "Must be 5")
	case in.ChangeOn != 0 || in.Persons != nil && *in.Persons < 0:
		return bad("change_on", "Cash is not taken")
	case info.Type != "card" || o.kind != "card" || info.ID != o.card:
		return bad("payment_information", "Not the offer's card")
	case info.Cost != money(o.hold) || info.Currency != "KZT":
		return bad("payment_information", "The amount must be the offer's holding amount")
	case in.Payment == nil:
		return bad("payment", "Required")
	case in.Phone != phoneOf(c.person.uid):
		return bad("phone", "Not the profile's phone")
	case saved == nil || !wholeAddress(saved, in.Address):
		return bad("address", "Not a whole saved address")
	case in.Plus:
		return bad("plus_subscription_toggle_state", "Must be false")
	case s.checkout.PromoCode != (in.Code == PromoCodeName) || !s.checkout.PromoCode && in.Code != "":
		return bad("code", "Not the offer's promo code")
	}
	door, agreed := false, false
	for _, e := range in.Extended {
		switch {
		case e.Type == "delivery_options" && e.LeaveAtDoor != nil:
			door = true
		case e.Type == "agreement_confirmations":
			agreed = slices.Contains(e.AgreementIDs, AgreementID)
		default:
			return bad("extended_options", "Unknown or incomplete option "+e.Type)
		}
	}
	if !door {
		return bad("extended_options", "delivery_options is required")
	}
	if s.checkout.Agreement && !agreed {
		return bad("extended_options", "Accept the terms of sale to order")
	}
	return o, p, k, 0, nil
}

func (s *Server) createOrder(c *call) (int, any) {
	if c.person == nil {
		return signedOut()
	}
	next := s.next
	s.next = nil
	if next != nil && !next.lost {
		return next.status, next.answer
	}
	var in orderBody
	o, p, k, status, refusal := s.checkOrder(c, &in)
	if refusal != nil {
		return status, refusal
	}
	s.seq++
	made := &order{
		nr: fmt.Sprintf("261223-%08d", s.seq), owner: c.person.uid, place: p, cart: s.cartJSON(p, k), total: o.cost,
		created: s.now(), listed: s.now(), pay: s.payment, steps: scripts[s.payment.Script],
	}
	made.cart["decimal_total"] = money(o.cost)
	for _, l := range k.lines {
		made.items = append(made.items, l.item)
		made.quantities = append(made.quantities, l.quantity)
	}
	if s.payment.Script == PaidAtOnce {
		made.over = "done"
	}
	s.orders = append(s.orders, made)
	if !s.checkout.KeepBasket {
		delete(s.carts[c.owner], k.slug)
	}
	if next != nil {
		made.hidden = next.listedAfter == NeverListed
		made.listed = made.created.Add(next.listedAfter)
		return next.status, nil
	}
	return http.StatusOK, map[string]any{
		"order_nr": made.nr, "without_callback": false, "first_order": false, "currency": currency(), "country_code": "KZ",
	}
}

// ownOrder is the person's order of this number, nil when there is none.
func (s *Server) ownOrder(p *person, nr string) *order {
	for _, o := range s.orders {
		if o.nr == nr && o.owner == p.uid {
			return o
		}
	}
	return nil
}

func (s *Server) awaitingPayment(c *call) (int, any) {
	if c.person == nil {
		return signedOut()
	}
	for _, o := range slices.Backward(s.orders) {
		if o.owner == c.person.uid && o.over == "" && !o.hidden && !s.now().Before(o.listed) {
			return http.StatusOK, map[string]any{"cart": o.cart, "order_nr": o.nr, "shipping_type": "delivery"}
		}
	}
	return http.StatusOK, map[string]any{}
}

func (s *Server) cancelOrder(c *call) (int, any) {
	if c.person == nil {
		return signedOut()
	}
	var in struct {
		Reason string `json:"reasonCode"`
	}
	if !c.decode(&in) || in.Reason != "client.self.did_not_pay" && in.Reason != "client.self.accidentally_placed_order" {
		return badRequest("reasonCode", "Unknown reason")
	}
	o := s.ownOrder(c.person, c.r.PathValue("nr"))
	if o == nil {
		return http.StatusNotFound, map[string]any{"code": 404, "err": "Order not found"}
	}
	refused := func() (int, any) {
		return http.StatusBadRequest, map[string]any{"code": 400, "err": "The order cannot be cancelled"}
	}
	if o.over != "" {
		return refused()
	}
	switch o.pay.Cancel {
	case CancelRefused:
		return refused()
	case CancelRefusedPaid:
		o.steps, o.reads, o.over = scripts[PaidAtOnce], 0, "done"
		return refused()
	case CancelAcceptedPaid:
		o.steps, o.reads, o.over = scripts[PaidAtOnce], 0, "done"
	default:
		o.steps, o.reads, o.over = []step{{status: "cancelled"}}, 0, "cancelled"
	}
	return http.StatusOK, map[string]any{}
}
