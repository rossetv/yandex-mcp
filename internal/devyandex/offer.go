package devyandex

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"reflect"
	"slices"
)

func init() {
	routes["POST /api/v2/cart/go-checkout"] = (*Server).goCheckout
}

// Checkout says how the offers differ from an ordinary day's. The zero value is that day: a points
// offer listed before each normal one, the hold equal to the price, no agreement and no promo code.
type Checkout struct {
	NormalFirst bool // each normal offer is listed before its points offer
	NoPoints    bool // an account without Plus points: no points offer and no cashback on any
	HoldExtra   int  // tenge the bank holds above the price
	Agreement   bool // one agreement that must be accepted
	PromoCode   bool // PromoCodeName is applied to every offer
	NotNow      bool // delivery as soon as possible is not possible
	KeepBasket  bool // an order leaves the basket where it is
}

// What the checkout switches put into an offer.
const (
	PromoCodeName = "DEV200"
	AgreementID   = "dev-agreement-1"
)

const (
	promoOff      = 200
	priorityExtra = 400
	mostPoints    = 500
)

// SetCheckout replaces how offers are made from now on.
func (s *Server) SetCheckout(c Checkout) { s.set(func() { s.checkout = c }) }

// SetCards gives the person of this Session_id none, one or two saved cards. Everyone starts with one.
func (s *Server) SetCards(session string, n int) {
	s.set(func() { s.cards[s.people[session].uid] = cardIDs(s.people[session].uid)[:n] })
}

func cardIDs(uid string) []string {
	return []string{"card-dev-" + uid + "-1", "card-dev-" + uid + "-2"}
}

func (s *Server) cardsOf(uid string) []string {
	if cards, ok := s.cards[uid]; ok {
		return cards
	}
	return cardIDs(uid)[:1]
}

func phoneOf(uid string) string { return "+7000000" + uid[len(uid)-4:] }

func amount(tenge int) map[string]any { return map[string]any{"value": money(tenge)} }

func money(tenge int) string { return fmt.Sprintf("%d.00", tenge) }

func signedOut() (int, any) {
	return http.StatusUnauthorized, map[string]any{"code": "USER_UNAUTHORIZED", "message": "The user is not signed in"} //nolint:misspell // wire text
}

// savedAddress finds the person's address that sent is, told by its text and point.
func savedAddress(p *person, sent map[string]any) map[string]any {
	for _, a := range p.addresses {
		if a["full_text"] == sent["full_text"] && reflect.DeepEqual(a["location"], sent["location"]) {
			return a
		}
	}
	return nil
}

type offer struct {
	speed, kind, card, cashback string // cashback is save_up, use or empty
	cost, hold, delivery, bonus int
	requestID                   string
}

// offers is every pairing of a speed and a way to pay for the cart. A requestID follows what the
// offer charges and not what is in the cart, as Yandex's does.
func (s *Server) offers(uid string, p *place, k *cart) []offer {
	b := billOf(p, k)
	var out []offer
	add := func(o offer) {
		o.hold = o.cost + s.checkout.HoldExtra
		sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%s|%d|%d|%d", o.speed, o.kind, o.card, o.cashback, o.cost, o.hold, o.delivery))
		o.requestID = fmt.Sprintf("%s.%x", k.id, sum[:16])
		out = append(out, o)
	}
	for _, speed := range []string{"priority_delivery", "delivery"} {
		o := offer{speed: speed, kind: "card", delivery: b.delivery, cost: b.total}
		if speed != "delivery" {
			o.delivery += priorityExtra
			o.cost += priorityExtra
		}
		if s.checkout.PromoCode {
			o.cost -= promoOff
		}
		for _, card := range s.cardsOf(uid) {
			o.card, o.cashback = card, ""
			if s.checkout.NoPoints {
				add(o)
				continue
			}
			normal, points := o, o
			normal.cashback = "save_up"
			points.cashback, points.bonus = "use", min(o.cost/2, mostPoints)
			points.cost -= points.bonus
			pair := []offer{points, normal}
			if s.checkout.NormalFirst {
				slices.Reverse(pair)
			}
			add(pair[0])
			add(pair[1])
		}
		o.card, o.cashback = "", ""
		o.kind = "add_new_card"
		add(o)
	}
	return out
}

func (s *Server) offerJSON(p *place, k *cart, o offer) map[string]any {
	b := billOf(p, k)
	rows := []any{}
	row := func(kind, name string, tenge int) {
		if tenge != 0 {
			rows = append(rows, map[string]any{"type": kind, "name": map[string]any{"value": name}, "amount": amount(tenge)})
		}
	}
	row("subtotal", "Goods", b.subtotal-b.discount)
	row("delivery", "Delivery", o.delivery)
	row("service_fee", "Service fee", b.service)
	row("auto_items_fee", "Bag", b.bag)
	if s.checkout.PromoCode {
		row("promocode", "Promo code", -promoOff)
	}
	row("cashback", "Yandex Plus", -o.bonus)

	available := map[string]any{"available": true, "unavailabilityReason": nil}
	if p.closed {
		available = map[string]any{"available": false, "unavailabilityReason": "The place is closed"}
	}
	var id, title any
	if o.card != "" {
		id, title = o.card, "Card •• 000"+o.card[len(o.card)-1:]
	}
	payment := map[string]any{
		"type": o.kind, "id": id, "title": title, "system": "Visa", "number": title,
		"costForCustomer": amount(o.cost), "serviceFee": amount(b.service), "holdingAmount": amount(o.hold),
		"cross_check": map[string]any{"items": rows}, "availability": available,
		"trackingSettings": map[string]any{"enabled": true, "maxRetryCount": 4, "errorDelay": 20},
	}
	if o.cashback != "" {
		payment["cashback"] = map[string]any{"type": o.cashback}
	}
	name, eta := "Delivery", [2]int{35, 45}
	if o.speed != "delivery" {
		name, eta = "Priority", [2]int{20, 30}
	}
	var promo any
	if s.checkout.PromoCode {
		promo = map[string]any{"code": PromoCodeName, "discount": amount(promoOff)}
	}
	return map[string]any{
		"offer_identity": o.requestID[len(k.id)+1:], "requestId": o.requestID, "availability": available, "possiblePayment": payment,
		"orderReceivingType": map[string]any{
			"type": "native", "mappingType": o.speed, "title": name, "cost": amount(o.delivery),
			"time":           map[string]any{"min": eta[0], "max": eta[1], "unit": "min"},
			"leaveAtTheDoor": map[string]any{"visible": true},
		},
		"promocode": promo, "tips_payload": map[string]any{},
	}
}

func (s *Server) goCheckout(c *call) (int, any) {
	if c.person == nil {
		return signedOut()
	}
	var in struct {
		Address map[string]any `json:"address"`
		Slug    string         `json:"place_slug"`
	}
	if !c.decode(&in) {
		return badRequest("body", "Invalid JSON")
	}
	address := savedAddress(c.person, in.Address)
	if address == nil {
		return badRequest("address", "Unknown address")
	}
	p, k := s.place(in.Slug), s.carts[c.owner][in.Slug]
	if p == nil || k == nil {
		return http.StatusBadRequest, []any{map[string]any{"code": "400", "title": "cart not exists"}}
	}
	offers := []any{}
	for _, o := range s.offers(c.person.uid, p, k) {
		offers = append(offers, s.offerJSON(p, k, o))
	}
	agreements := []any{}
	if s.checkout.Agreement {
		agreements = append(agreements, map[string]any{
			"uid": AgreementID, "is_required": true, "default": false,
			"text": "I accept the made-up terms of sale", "error_text": "Accept the terms of sale to order",
		})
	}
	asap := !s.checkout.NotNow && !p.closed
	slots := []any{}
	if !asap {
		slots = append(slots, map[string]any{"estimated_delivery_timepoint": s.closing()})
	}
	return http.StatusOK, map[string]any{
		"address": address, "offers": offers, "currencyRules": currency(), "agreements": agreements,
		"meta": map[string]any{
			"phone": phoneOf(c.person.uid), "email": "shopper@example.com", "is_email_required": false, "default_receiving_type": "delivery",
		},
		"available_asap": asap, "available_slots": slots, "paymentTypeConfig": []any{}, "tariffsBDU": []any{},
	}
}
