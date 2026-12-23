package wolt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

var errBadLine = errors.New("wolt: a basket line needs a count of at least 1 and a price of at least 0")

// Basket is one open basket, at one venue.
type Basket struct {
	ID       string
	VenueID  string
	Slug     string
	Name     string
	Language string // the store's menu language; empty when Wolt does not say
	Country  string
	CitySlug string
	Currency string // empty when Wolt does not say
	Total    string // formatted by Wolt, such as "€5.28"
	Updated  int64  // unix seconds
	Items    []BasketItem
}

// BasketItem is a basket line as Wolt returns it. Price is the whole line's price in minor units.
type BasketItem struct {
	ID           string
	Name         string
	Count        int
	Price        int64
	Available    bool
	Options      json.RawMessage
	Substitution *SubstitutionSettings
	Weighted     *WeightedInfo
}

// SubstitutionSettings says whether Wolt may replace the line when it is out of stock.
type SubstitutionSettings struct {
	Allowed bool    `json:"is_allowed"`
	Comment *string `json:"comment"`
}

// WeightedInfo marks a line sold by weight. Such a line has count 1 and a price for the whole weight;
// Count here is the pieces of an item bought by the piece, else 1.
type WeightedInfo struct {
	Count          int `json:"count"`
	PurchasedGrams int `json:"purchased_weight_in_grams"`
}

// The WeightInput of an item bought in grams, and of one bought by the piece, whose GramsPerStep is one piece.
const (
	ByGrams = "grams"
	ByPiece = "number_of_items"
)

// WeightCount is the Count of a line of grams of the item: its whole pieces when it is bought by the piece, else 1.
func (it Item) WeightCount(grams int) int {
	if it.WeightInput != ByPiece || it.GramsPerStep <= 0 {
		return 1
	}
	return grams / it.GramsPerStep
}

// WeighedLine is a line's weight as a bill request and an order carry it, which is more than a basket says.
type WeighedLine struct {
	Count          int    `json:"count"`
	PurchasedGrams int    `json:"purchased_weight_in_grams"`
	InputType      string `json:"weighted_item_input_type"`
	PricePerKg     int64  `json:"price_per_kg"`
	GramsPerStep   int    `json:"grams_per_step"`
}

// Weigh joins the weight of the item's basket line with how the item is sold; nil when either is not by weight, or
// Wolt gave no weight or no price for it.
func (it Item) Weigh(w *WeightedInfo) *WeighedLine {
	if w == nil || w.PurchasedGrams <= 0 || it.WeightInput == "" || it.PricePerKg == nil || it.PricePerKg.Amount <= 0 {
		return nil
	}
	return &WeighedLine{Count: w.Count, PurchasedGrams: w.PurchasedGrams, InputType: it.WeightInput,
		PricePerKg: it.PricePerKg.Amount, GramsPerStep: it.GramsPerStep}
}

// WriteLine is a basket line as Wolt takes it. Price is the whole line's price in minor units, from
// Wolt's current item data.
type WriteLine struct {
	ID           string                `json:"id"`
	Count        int                   `json:"count"`
	Name         string                `json:"name"`
	Price        int64                 `json:"price"`
	Options      json.RawMessage       `json:"options"`
	Substitution *SubstitutionSettings `json:"substitution_settings,omitempty"`
	Weighted     *WeightedInfo         `json:"weighted_item_info,omitempty"`
}

// WriteLine returns the line unchanged, so a line the caller does not touch is resent exactly.
func (i BasketItem) WriteLine() WriteLine {
	return WriteLine{ID: i.ID, Count: i.Count, Name: i.Name, Price: i.Price,
		Options: i.Options, Substitution: i.Substitution, Weighted: i.Weighted}
}

// WeightedPrice is the price in minor units of grams of an item sold at pricePerKg, rounded half up.
func WeightedPrice(pricePerKg int64, grams int) int64 {
	return (pricePerKg*int64(grams) + 500) / 1000
}

type wireBasket struct {
	ID    string `json:"id"`
	Total string `json:"total"`
	Venue struct {
		ID       string `json:"id"`
		Slug     string `json:"slug"`
		Name     string `json:"name"`
		Language string `json:"language"`
		Country  string `json:"country"`
		CitySlug string `json:"city_slug"`
		Currency string `json:"currency"`
	} `json:"venue"`
	Items []struct {
		ID           string                `json:"id"`
		Name         string                `json:"name"`
		Count        int                   `json:"count"`
		Price        int64                 `json:"price"`
		Available    bool                  `json:"is_available"`
		Options      json.RawMessage       `json:"options"`
		Substitution *SubstitutionSettings `json:"substitution_settings"`
		Weighted     *WeightedInfo         `json:"weighted_item_info"`
	} `json:"items"`
	Updated int64 `json:"timestamp_updated"`
}

// Baskets lists the person's open baskets.
func (c *Client) Baskets(ctx context.Context, tok string) ([]Basket, error) {
	var out struct {
		Baskets []wireBasket `json:"baskets"`
	}
	err := c.Do(ctx, Request{Method: http.MethodGet, Host: HostConsumer, Path: "/order-xp/web/v1/pages/baskets", Token: tok}, &out)
	if err != nil {
		return nil, err
	}
	res := make([]Basket, 0, len(out.Baskets))
	for _, w := range out.Baskets {
		b := Basket{ID: w.ID, VenueID: w.Venue.ID, Slug: w.Venue.Slug, Name: cleanWords(w.Venue.Name), Language: w.Venue.Language,
			Country: w.Venue.Country, CitySlug: w.Venue.CitySlug, Currency: w.Venue.Currency,
			Total: w.Total, Updated: w.Updated}
		for _, i := range w.Items {
			if string(i.Options) == "null" {
				i.Options = nil
			}
			b.Items = append(b.Items, BasketItem{ID: i.ID, Name: i.Name, Count: i.Count, Price: i.Price,
				Available: i.Available, Options: i.Options, Substitution: i.Substitution, Weighted: i.Weighted})
		}
		res = append(res, b)
	}
	return res, nil
}

// WriteBasket replaces the whole basket for the venue with lines. An empty list is sent as it is.
func (c *Client) WriteBasket(ctx context.Context, tok, venueID, currency string, lines []WriteLine) error {
	if err := CheckID(venueID); err != nil {
		return err
	}
	if currency == "" {
		return errNoCurrency
	}
	for _, l := range lines {
		if err := CheckID(l.ID); err != nil {
			return err
		}
		if l.Count < 1 || l.Price < 0 {
			return errBadLine
		}
	}
	if lines == nil {
		lines = []WriteLine{}
	}
	body := struct {
		VenueID  string      `json:"venue_id"`
		Currency string      `json:"currency"`
		Items    []WriteLine `json:"items"`
	}{venueID, currency, lines}
	return c.Do(ctx, Request{Method: http.MethodPost, Host: HostConsumer, Path: "/order-xp/v1/baskets", Body: body, Token: tok}, nil)
}

// DeleteBaskets deletes the baskets with these ids.
func (c *Client) DeleteBaskets(ctx context.Context, tok string, ids []string) error {
	for _, id := range ids {
		if err := CheckID(id); err != nil {
			return err
		}
	}
	if len(ids) == 0 {
		return nil
	}
	body := struct {
		IDs []string `json:"ids"`
	}{ids}
	return c.Do(ctx, Request{Method: http.MethodPost, Host: HostConsumer, Path: "/order-xp/v1/baskets/bulk/delete", Body: body, Token: tok}, nil)
}
