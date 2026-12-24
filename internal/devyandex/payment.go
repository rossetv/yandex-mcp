package devyandex

import (
	"net/http"
	"time"
)

func init() {
	routes["POST /eats/v1/eats-payments/v1/order/tracking"] = (*Server).paymentTracking
}

// Script is what the readings of an order's payment say, one after another; the last one stays.
type Script int

// The scripts.
const (
	BankApproval  Script = iota // pending twice, 3ds_required twice, done
	PaidAtOnce                  // done from the first reading, and never awaiting payment
	LingeringDone               // pending, done with transparentPayment three times, then done
	NeverApproved               // pending, then 3ds_required for ever
	ErrorHeld                   // pending, then error for ever
	ErrorThenDone               // pending, error once, done
	Cancelled                   // pending, then cancelled
	UnknownStatus               // a status nobody knows, for ever
)

type step struct {
	status string
	screen bool // the answer still carries transparentPayment
}

var (
	pending = step{"pending", true}
	bank    = step{"3ds_required", true}
	failed  = step{"error", true}
	done    = step{status: "done"}

	scripts = map[Script][]step{
		BankApproval:  {pending, pending, bank, bank, done},
		PaidAtOnce:    {done},
		LingeringDone: {pending, {"done", true}, {"done", true}, {"done", true}, done},
		NeverApproved: {pending, bank},
		ErrorHeld:     {pending, failed},
		ErrorThenDone: {pending, failed, done},
		Cancelled:     {pending, {status: "cancelled"}},
		UnknownStatus: {{"waiting_for_the_stars", true}},
	}
)

// Cancel is how an unpaid order answers being cancelled.
type Cancel int

// The answers to a cancel.
const (
	CancelAccepted     Cancel = iota // 200, and readings say cancelled
	CancelRefused                    // 400, and the script goes on
	CancelRefusedPaid                // 400, and readings say done
	CancelAcceptedPaid               // 200, and readings say done all the same, of an order that goes ahead
	CancelAcceptedDone               // 200, the order is cancelled, and readings say done
)

// Payment is how an order's payment goes.
type Payment struct {
	Script Script
	Cancel Cancel
	// FailReadingsAfter, when set, answers 500 to every reading that long or longer after the order.
	FailReadingsAfter time.Duration
}

// SetPayment chooses how the payments of orders made from now on go.
func (s *Server) SetPayment(p Payment) { s.set(func() { s.payment = p }) }

func (s *Server) paymentTracking(c *call) (int, any) {
	if c.person == nil {
		return signedOut()
	}
	var in struct {
		OrderID string `json:"order_id"`
	}
	if !c.decode(&in) {
		return badRequest("order_id", "required")
	}
	o := s.ownOrder(c.person, in.OrderID)
	if o == nil || o.steps == nil {
		return http.StatusNotFound, map[string]any{"code": 404, "err": "Order not found"}
	}
	if after := o.pay.FailReadingsAfter; after > 0 && s.now().Sub(o.created) >= after {
		return http.StatusInternalServerError, nil
	}
	now := o.steps[min(o.reads, len(o.steps)-1)]
	o.reads++
	if !now.screen && o.over == "" {
		o.over = now.status
	}
	payment := map[string]any{"status": now.status}
	switch now.status {
	case "3ds_required":
		payment["payload"] = map[string]any{
			"type": "3ds", "url": "https://trust-rs.yandex.kz/web/payment?purchase_token=dev-" + o.nr,
			"purchase_token": "dev-" + o.nr, "card_id": "card-dev", "service_token": "dev-service",
		}
	case "error":
		payment["error_message"] = "The bank declined the payment"
	}
	out := map[string]any{
		"order": map[string]any{
			"title": "Payment", "description": "Order " + o.nr, "order": map[string]any{"order_id": o.nr}, "payment": payment,
		},
		"meta": map[string]any{"check_after": 1},
	}
	if now.screen {
		out["transparentPayment"] = map[string]any{"screen": map[string]any{
			"title": map[string]any{"text": "Paying", "color": []string{}}, "text": map[string]any{"text": "One moment"}, //nolint:misspell // wire text
			"show_stopwatch": true, "buttons": []any{},
		}}
	}
	return http.StatusOK, out
}
