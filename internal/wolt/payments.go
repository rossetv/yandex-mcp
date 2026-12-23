package wolt

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

// Card is a saved payment card. It holds only the last four digits.
type Card struct {
	ID      string `json:"id"`
	Scheme  string `json:"scheme"`
	Last4   string `json:"last4"`
	Month   int    `json:"expiry_month"`
	Year    int    `json:"expiry_year"`
	Enabled bool   `json:"enabled"`
	Default bool   `json:"default"`
}

// Label names the card for a person, such as "Visa ·· 1234".
func (c Card) Label() string {
	name := "Card"
	if c.Scheme != "" {
		name = strings.ToUpper(c.Scheme[:1]) + c.Scheme[1:]
	}
	return name + " ·· " + c.Last4
}

type paymentMethodsBody struct {
	VenueID          string   `json:"venue_id"`
	AvailableMethods []string `json:"available_methods"`
	Country          string   `json:"country"`
	DeliveryMethod   string   `json:"delivery_method"`
	XpaySupported    bool     `json:"user_xpay_has_supported_card"`
	IsFTU            bool     `json:"is_ftu"`
	IsGift           bool     `json:"is_gift_order"`
}

// PaymentMethods lists the saved cards the person can pay with at a venue.
func (c *Client) PaymentMethods(ctx context.Context, tok, venueID, country string) ([]Card, error) {
	if err := CheckID(venueID); err != nil {
		return nil, err
	}
	body := paymentMethodsBody{
		VenueID:          venueID,
		AvailableMethods: []string{"applepay", "card", "cash", "googlepay"},
		Country:          country,
		DeliveryMethod:   "homedelivery",
	}
	var root struct {
		Root json.RawMessage `json:"root_element"`
	}
	if err := c.Do(ctx, Request{Method: http.MethodPost, Host: HostPayment, Path: "/v1/payment-methods/checkout", Body: body, Token: tok}, &root); err != nil {
		return nil, err
	}
	var cards []Card
	walkMethods(root.Root, &cards)
	return cards, nil
}

type element struct {
	Children  []json.RawMessage `json:"children"`
	Enabled   bool              `json:"is_enabled"`
	IsDefault bool              `json:"is_default"`
	Method    struct {
		Type   string `json:"type"`
		ID     string `json:"id"`
		Masked string `json:"masked_number"`
		Scheme string `json:"scheme"`
		Expiry struct {
			Month int `json:"month"`
			Year  int `json:"year"`
		} `json:"expiry"`
	} `json:"method"`
}

func walkMethods(raw json.RawMessage, out *[]Card) {
	var e element
	if json.Unmarshal(raw, &e) != nil {
		return
	}
	if e.Method.Type == "card" && CheckCardID(e.Method.ID) == nil {
		digits := strings.Join(strings.Fields(e.Method.Masked), "")
		last4 := ""
		if len(digits) >= 4 {
			last4 = digits[len(digits)-4:]
		}
		*out = append(*out, Card{ID: e.Method.ID, Scheme: cleanWords(e.Method.Scheme), Last4: last4,
			Month: e.Method.Expiry.Month, Year: e.Method.Expiry.Year, Enabled: e.Enabled, Default: e.IsDefault})
	}
	for _, ch := range e.Children {
		walkMethods(ch, out)
	}
}
