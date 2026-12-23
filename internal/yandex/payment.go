package yandex

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// PaymentUnclear is a reading that says neither that the order is unpaid nor that it is paid.
const PaymentUnclear PaymentState = "unclear"

// The host of the bank's approval page for each site, the only one a link to it is passed on from.
var bankHosts = map[string]string{
	"eda.yandex.kz": "trust-rs.yandex.kz", "eda.yandex.ru": "trust-rs.yandex.ru", "eda.yandex.by": "trust-rs.yandex.by",
	"eda.yandex.kg": "trust-rs.yandex.kg", "eda.yandex.uz": "trust-rs.yandex.uz", "eats.yandex.com": "trust-rs.yandex.com",
}

// bankHost is the site's one, and Kazakhstan's for a host that is none of the sites.
func (c *Client) bankHost() string { return cmp.Or(bankHosts[c.Host()], bankHosts["eda.yandex.kz"]) }

// PaymentStatus reads where the payment of an order stands, and how long Yandex asks to wait before the
// next reading. PaymentRefused is a failed attempt: the order is still there, unpaid.
func (c *Client) PaymentStatus(ctx context.Context, token, orderNr string) (Payment, time.Duration, error) {
	if err := CheckOrderNr(orderNr); err != nil {
		return Payment{}, 0, err
	}
	var out struct {
		Order struct {
			Order struct {
				ID string `json:"order_id"`
			} `json:"order"`
			Payment struct {
				Status  string          `json:"status"`
				Error   json.RawMessage `json:"error_message"`
				Payload struct {
					URL string `json:"url"`
				} `json:"payload"`
			} `json:"payment"`
		} `json:"order"`
		Meta struct {
			CheckAfter float64 `json:"check_after"`
		} `json:"meta"`
		Transparent json.RawMessage `json:"transparentPayment"`
	}
	err := c.operation(ctx)(request{Method: http.MethodPost, Path: "/eats/v1/eats-payments/v1/order/tracking", Token: token, Order: orderNr, Settles: true,
		Body: map[string]string{"order_id": orderNr}}, &out)
	if err != nil {
		return Payment{}, 0, err
	}
	if id := out.Order.Order.ID; id != "" && id != orderNr {
		return Payment{}, 0, &shapeError{}
	}
	failed := string(out.Order.Payment.Error)
	if failed == "null" || failed == `""` {
		failed = ""
	}
	p := Payment{State: PaymentUnclear}
	switch status := out.Order.Payment.Status; {
	case status == "done":
		if failed == "" && (len(out.Transparent) == 0 || string(out.Transparent) == "null") {
			p.State = PaymentDone
		}
	case status == "cancelled":
		p.State = PaymentCancelled
	case status == "error":
		p.State = PaymentRefused
	case status == "3ds_required", status == "sbp_token_required":
		p.State = PaymentBank
		if u, err := url.Parse(out.Order.Payment.Payload.URL); err == nil && u.Scheme == "https" && u.User == nil && u.Host == c.bankHost() {
			p.VerifyURL = u.String()
		}
	case status == "pending", status == "qr_pay_required", strings.HasPrefix(status, "sbp_"):
		p.State = PaymentWaiting
	}
	var words string
	if json.Unmarshal(out.Order.Payment.Error, &words) == nil {
		p.Words = cleanWords(words)
	}
	return p, time.Duration(max(out.Meta.CheckAfter, 0) * float64(time.Second)), nil
}

// AwaitingOrder is an order that was made and not paid. What Yandex's answer does not give is empty.
type AwaitingOrder struct {
	Number    string
	CartID    string
	Total     *Money
	StoreSlug string
	StoreName string
}

// AwaitingPayment gives the order that awaits payment, or nil when there is none. The currency is the
// one the total is in.
func (c *Client) AwaitingPayment(ctx context.Context, token, currency string) (*AwaitingOrder, error) {
	var out map[string]json.RawMessage
	err := c.operation(ctx)(request{Method: http.MethodGet, Path: "/api/v1/orders/awaiting-payment", Token: token, Settles: true, EmptyOK: true}, &out)
	if err != nil {
		return nil, err
	}
	none := true
	for _, v := range out {
		switch string(v) {
		case "null", `""`, "{}":
		default:
			none = false
		}
	}
	if none {
		return nil, nil
	}
	// The web app renames the keys as it reads them, so either spelling may be on the wire.
	nr := scalar(out["order_nr"])
	if nr == "" {
		nr = scalar(out["orderNr"])
	}
	if CheckOrderNr(nr) != nil {
		return nil, &shapeError{}
	}
	a := &AwaitingOrder{Number: nr}
	var cart map[string]json.RawMessage
	var place struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}
	_ = json.Unmarshal(out["cart"], &cart)
	_ = json.Unmarshal(cart["place"], &place)
	a.CartID = scalar(cart["id"])
	a.StoreSlug, a.StoreName = scalar(cart["place_slug"]), cleanWords(place.Name)
	if a.StoreSlug == "" {
		a.StoreSlug = place.Slug
	}
	c.rememberOrder(nr, a.StoreSlug)
	for _, k := range []string{"decimal_total", "total_rational", "total"} {
		if total, err := ParseMoney(scalar(cart[k]), currency); err == nil {
			a.Total = &total
			break
		}
	}
	return a, nil
}

// scalar is a text or a number as text, and "" for anything else.
func scalar(raw json.RawMessage) string {
	var n json.Number
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// CancelUnpaid gives up an order nobody paid; nil means Yandex accepted it. It works only with a
// context from WithGiveUp for the same order.
func (c *Client) CancelUnpaid(ctx context.Context, token, orderNr string) error {
	if err := CheckOrderNr(orderNr); err != nil {
		return err
	}
	// The client gives the body, which is always the same.
	return c.operation(ctx)(request{Method: http.MethodPost, Path: cancelPrefix + orderNr + cancelSuffix, Token: token,
		Order: orderNr, Settles: true}, nil)
}
