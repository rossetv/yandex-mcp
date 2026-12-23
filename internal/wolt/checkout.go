package wolt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// CheckoutVenue is the venue block of a checkout request.
type CheckoutVenue struct {
	ID           string          `json:"id"`
	Country      string          `json:"country"`
	Currency     string          `json:"currency"`
	SelfDelivery bool            `json:"self_delivery"`
	PreorderConf json.RawMessage `json:"preorder_config"` // null unless the venue takes pre-orders
}

// CheckoutItem is one basket line as the checkout page sends it. Amounts are minor units.
type CheckoutItem struct {
	ID                      string            `json:"id"`
	Count                   int               `json:"count"`
	Options                 []json.RawMessage `json:"options"`
	BasePrice               int64             `json:"base_price"`
	EndAmount               int64             `json:"end_amount"`
	CategoryID              string            `json:"category_id"`
	CategoryIDs             []string          `json:"category_ids"`
	ExcludeFromCredits      bool              `json:"exclude_from_credits"`
	ExcludeFromDiscounts    bool              `json:"exclude_from_discounts"`
	ExcludeFromDiscountsMin bool              `json:"exclude_from_discounts_min_basket"`
	AlcoholPermille         int               `json:"alcohol_permille"`
	Restrictions            []json.RawMessage `json:"restrictions"`
	OriginalPrice           int64             `json:"original_price,omitempty"`
	Weighted                *WeighedLine      `json:"weighted,omitempty"` // without it Wolt leaves what it holds for the weight out of the bill
}

// PaymentRef is a chosen payment method. A bill is asked with none.
type PaymentRef struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Title      string `json:"title"`
	Number     string `json:"number"`
	CardBin    string `json:"card_bin"`
	CardScheme string `json:"card_scheme"`
}

// CheckoutRequest is what the checkout page sends to price a basket.
type CheckoutRequest struct {
	Venue          CheckoutVenue
	Lat, Lon       float64
	DeliveryInfoID string
	Items          []CheckoutItem
	PaymentMethods []PaymentRef // empty for a bill
	CourierTip     int64
	UseCredits     bool
}

type coords struct {
	Longitude float64 `json:"longitude"`
	Latitude  float64 `json:"latitude"`
}

type planDelivery struct {
	Coordinates    coords `json:"delivery_coordinates"`
	DeliveryInfoID string `json:"delivery_info_id"`
}

type planConfig struct {
	Method   string  `json:"method"`
	Schedule string  `json:"schedule"`
	TimeSlot *string `json:"time_slot"`
}

type purchasePlan struct {
	CourierTip      int64          `json:"courier_tip"`
	Delivery        planDelivery   `json:"delivery"`
	DeliveryMethod  string         `json:"delivery_method"`
	DeliveryConfig  planConfig     `json:"delivery_config"`
	PaymentMethods  []PaymentRef   `json:"payment_methods"`
	MenuItems       []CheckoutItem `json:"menu_items"`
	SelectedOffers  []string       `json:"selected_offer_ids"`
	UseCash         bool           `json:"use_cash"`
	UseCredits      bool           `json:"use_credits_and_tokens"`
	UseLoyaltyPoint int64          `json:"use_loyalty_points_amount"`
	Venue           CheckoutVenue  `json:"venue"`
}

// MarshalJSON writes the body of the checkout page's request.
func (r CheckoutRequest) MarshalJSON() ([]byte, error) {
	p := purchasePlan{
		CourierTip: r.CourierTip,
		Delivery: planDelivery{
			Coordinates:    coords{Longitude: r.Lon, Latitude: r.Lat},
			DeliveryInfoID: r.DeliveryInfoID,
		},
		DeliveryMethod: "homedelivery",
		DeliveryConfig: planConfig{Method: "homedelivery", Schedule: "standard"},
		PaymentMethods: r.PaymentMethods,
		MenuItems:      r.Items,
		SelectedOffers: []string{},
		UseCredits:     r.UseCredits,
		Venue:          r.Venue,
	}
	if p.PaymentMethods == nil {
		p.PaymentMethods = []PaymentRef{}
	}
	for i := range p.MenuItems {
		it := &p.MenuItems[i]
		if it.Options == nil {
			it.Options = []json.RawMessage{}
		}
		if it.Restrictions == nil {
			it.Restrictions = []json.RawMessage{}
		}
	}
	return json.Marshal(struct {
		Plan purchasePlan `json:"purchase_plan"`
	}{p})
}

// Row is one line of Wolt's own bill, such as "Service fee" or "Total".
type Row struct {
	Label    string `json:"label"`
	Amount   Money  `json:"amount"`
	Original *Money `json:"original_amount,omitempty"` // the price before a discount
	Style    string `json:"style,omitempty"`
	Bold     bool   `json:"bold,omitempty"`
}

// Toast is a notice Wolt shows with the bill, such as a small order fee.
type Toast struct {
	Text string `json:"text"`
	Type string `json:"type,omitempty"`
}

// Part is how much of the bill one payment method pays.
type Part struct {
	Type   string `json:"type"`
	ID     string `json:"id,omitempty"`
	Amount Money  `json:"amount"`
}

// Checkout is Wolt's answer to a priced basket.
type Checkout struct {
	ID       string  `json:"id,omitempty"`
	Rows     []Row   `json:"rows"`
	Toasts   []Toast `json:"toasts,omitempty"`
	Total    Money   `json:"total"`
	Payable  Money   `json:"payable"` // what is charged to payment methods; less than Total when credits pay part
	Unpaid   Money   `json:"unpaid"`  // the part of Total no payment method is assigned to yet
	Parts    []Part  `json:"payment_parts,omitempty"`
	Currency string  `json:"currency"`

	CreditsApplied     bool `json:"credits_applied,omitempty"`
	AgeVerification    bool `json:"age_verification_required,omitempty"`
	PurchasingDisabled bool `json:"purchasing_disabled,omitempty"` // Wolt refuses the order: venue closed, items unavailable and the like
	ScheduledOnly      bool `json:"scheduled_only,omitempty"`      // no delivery right now, only a time slot
	ContinueDisabled   bool `json:"continue_disabled,omitempty"`   // the page's call-to-action is greyed out

	// Kept as Wolt sent them, for the call that places the order.
	PurchaseValidation json.RawMessage `json:"-"`
	DisabledReason     json.RawMessage `json:"-"`
}

type wireAmount struct {
	Amount int64 `json:"amount"`
}

type checkoutWire struct {
	ID                 string            `json:"id"`
	PayableAmount      int64             `json:"payable_amount"`
	AgeVerification    bool              `json:"is_age_verification_required"`
	PurchasingDisabled json.RawMessage   `json:"purchasing_disabled"`
	PurchaseValidation json.RawMessage   `json:"purchase_validation"`
	Rows               []json.RawMessage `json:"checkout_rows"`
	Toasts             []Toast           `json:"toasts"`
	Breakdown          struct {
		Total       wireAmount `json:"total"`
		Unallocated wireAmount `json:"unallocated"`
		Parts       []struct {
			Amount        wireAmount `json:"amount"`
			PaymentMethod struct {
				ID   string `json:"id"`
				Type string `json:"type"`
			} `json:"payment_method"`
		} `json:"parts"`
	} `json:"payment_breakdown"`
	Credits struct {
		Total wireAmount `json:"total"`
	} `json:"stackable_credits"`
	Configs []struct {
		Schedule string `json:"schedule"`
	} `json:"delivery_configs"`
	CTA struct {
		Enabled bool `json:"enabled"`
	} `json:"call_to_action"`
}

type wireRow struct {
	Template string      `json:"template"`
	Label    string      `json:"label"`
	Amount   *wireAmount `json:"amount"`
	Original *wireAmount `json:"original_amount"`
	Style    string      `json:"style"`
}

var errNoCurrency = errors.New("wolt: the venue has no currency")

func isNull(r json.RawMessage) bool { return len(r) == 0 || string(r) == "null" }

// CheckoutPreview asks Wolt what the basket costs, delivery and fees included. Nothing is ordered.
func (c *Client) CheckoutPreview(ctx context.Context, tok string, req CheckoutRequest) (Checkout, error) {
	if req.Venue.Currency == "" {
		return Checkout{}, errNoCurrency
	}
	var w checkoutWire
	err := c.Do(ctx, Request{
		Method: http.MethodPost, Host: HostConsumer, Path: "/order-xp/web/v2/pages/checkout",
		Body: req, Token: tok, appLocale: true,
	}, &w)
	if err != nil {
		return Checkout{}, err
	}
	cur := req.Venue.Currency
	m := func(a int64) Money { return Money{Amount: a, Currency: cur} }
	out := Checkout{
		ID:                 w.ID,
		Currency:           cur,
		Toasts:             w.Toasts,
		Total:              m(w.Breakdown.Total.Amount),
		Payable:            m(w.PayableAmount),
		Unpaid:             m(w.Breakdown.Unallocated.Amount),
		AgeVerification:    w.AgeVerification,
		PurchasingDisabled: !isNull(w.PurchasingDisabled) && string(w.PurchasingDisabled) != "false",
		ContinueDisabled:   !w.CTA.Enabled,
		CreditsApplied:     w.Credits.Total.Amount > 0 || creditsInValidation(w.PurchaseValidation),
		PurchaseValidation: w.PurchaseValidation,
		DisabledReason:     w.PurchasingDisabled,
	}
	if !out.PurchasingDisabled {
		out.DisabledReason = nil
	}
	for _, raw := range w.Rows {
		var r wireRow
		if json.Unmarshal(raw, &r) != nil || r.Template != "amount_row" || r.Amount == nil {
			continue
		}
		row := Row{Label: r.Label, Amount: m(r.Amount.Amount), Style: r.Style, Bold: r.Style == "bold"}
		if r.Original != nil {
			o := m(r.Original.Amount)
			row.Original = &o
		}
		out.Rows = append(out.Rows, row)
	}
	for _, p := range w.Breakdown.Parts {
		out.Parts = append(out.Parts, Part{Type: p.PaymentMethod.Type, ID: p.PaymentMethod.ID, Amount: m(p.Amount.Amount)})
	}
	if len(w.Configs) > 0 {
		out.ScheduledOnly = true
		for _, d := range w.Configs {
			if d.Schedule == "standard" {
				out.ScheduledOnly = false
			}
		}
	}
	return out, nil
}

func creditsInValidation(raw json.RawMessage) bool {
	var v struct {
		Credits  json.RawMessage `json:"credits_amount"`
		UseToken json.RawMessage `json:"use_token"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	var n float64
	zero := isNull(v.Credits) || json.Unmarshal(v.Credits, &n) == nil && n == 0
	return !zero || !isNull(v.UseToken)
}
