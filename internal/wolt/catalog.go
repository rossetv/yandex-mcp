package wolt

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// VenueInfo is what a store says about itself right now for one delivery spot.
type VenueInfo struct {
	ID              string `json:"id"`
	Currency        string `json:"currency"`
	Country         string `json:"country"`
	SmallOrderBelow Money  `json:"small_order_below"` // a basket under it pays a small order fee; it is no minimum
	Open            bool   `json:"open"`
	ClosesAt        string `json:"closes_at,omitempty"` // RFC 3339, when open
	EstimateMinutes int    `json:"estimate_minutes,omitempty"`
	EstimateLabel   string `json:"estimate_label,omitempty"`
	DeliveryFee     Money  `json:"delivery_fee"` // the base fee; the basket's fee may differ
}

// DeliveryInfo lists the person's saved addresses: no street, phone or door codes.
func (c *Client) DeliveryInfo(ctx context.Context, tok string) ([]Address, error) {
	var out struct {
		Results []struct {
			ID        string `json:"id"`
			UserID    string `json:"user_id"`
			LabelType string `json:"label_type"`
			Alias     string `json:"alias"`
			Location  struct {
				User   point `json:"user_coordinates"`
				Google point `json:"google_place_coordinates"`
			} `json:"location"`
		} `json:"results"`
	}
	err := c.Do(ctx, Request{Method: http.MethodGet, Host: HostRestaurant, Path: "/v2/delivery/info", Token: tok}, &out)
	if err != nil {
		return nil, err
	}
	addrs := make([]Address, 0, len(out.Results))
	for _, r := range out.Results {
		p := r.Location.User
		if len(p.Coordinates) != 2 {
			p = r.Location.Google
		}
		if len(p.Coordinates) != 2 {
			continue
		}
		name := r.Alias
		if name == "" {
			name = r.LabelType
		}
		addrs = append(addrs, Address{ID: r.ID, Name: cleanWords(name), Label: r.LabelType, Lon: p.Coordinates[0], Lat: p.Coordinates[1], UserID: r.UserID})
	}
	return addrs, nil
}

type point struct {
	Coordinates []float64 `json:"coordinates"`
}

// SearchStores finds stores that deliver to the spot.
func (c *Client) SearchStores(ctx context.Context, tok, query string, lat, lon float64) ([]Store, error) {
	body := map[string]any{"q": query, "target": "venues", "lat": lat, "lon": lon}
	var out struct {
		Sections []struct {
			Items []struct {
				Venue *struct {
					ID       string `json:"id"`
					Slug     string `json:"slug"`
					Name     string `json:"name"`
					Online   bool   `json:"online"`
					Delivers bool   `json:"delivers"`
					Country  string `json:"country"`
					City     string `json:"city"`
					Currency string `json:"currency"`
					Estimate int    `json:"estimate"`
					Rating   struct {
						Score float64 `json:"score"`
					} `json:"rating"`
					ProductLine string `json:"product_line"`
				} `json:"venue"`
			} `json:"items"`
		} `json:"sections"`
	}
	err := c.Do(ctx, Request{Method: http.MethodPost, Host: HostRestaurant, Path: "/v1/pages/search", Body: body, Token: tok}, &out)
	if err != nil {
		return nil, err
	}
	stores := []Store{}
	for _, s := range out.Sections {
		for _, it := range s.Items {
			v := it.Venue
			if v == nil || v.ID == "" || CheckSlug(v.Slug) != nil {
				continue
			}
			stores = append(stores, Store{
				ID: v.ID, Slug: v.Slug, Name: v.Name, Online: v.Online, Delivers: v.Delivers,
				Country: v.Country, City: citySlug(v.City),
				Currency: v.Currency, EstimateMinutes: v.Estimate, Rating: v.Rating.Score, ProductLine: v.ProductLine,
			})
		}
	}
	return stores, nil
}

// VenueDynamic reads a store's opening, small-order threshold, estimate and fee for a delivery spot.
func (c *Client) VenueDynamic(ctx context.Context, tok, slug string, lat, lon float64) (VenueInfo, error) {
	if err := CheckSlug(slug); err != nil {
		return VenueInfo{}, err
	}
	q := url.Values{}
	q.Set("lat", strconv.FormatFloat(lat, 'f', -1, 64))
	q.Set("lon", strconv.FormatFloat(lon, 'f', -1, 64))
	q.Set("selected_delivery_method", "homedelivery")
	var out struct {
		Venue struct {
			ID         string `json:"id"`
			OpenStatus struct {
				IsOpen    bool   `json:"is_open"`
				NextClose string `json:"next_close"`
			} `json:"delivery_open_status"`
			Configs []struct {
				Method   string `json:"method"`
				Schedule string `json:"schedule"`
				Estimate struct {
					Label string `json:"label"`
					Mean  int    `json:"mean"`
				} `json:"estimate"`
			} `json:"delivery_configs"`
		} `json:"venue"`
		Raw struct {
			Country  string `json:"country"`
			Currency string `json:"currency"`
			Specs    struct {
				Fee         int64 `json:"original_delivery_price"`
				NoSurcharge int64 `json:"order_minimum_no_surcharge"`
			} `json:"delivery_specs"`
		} `json:"venue_raw"`
	}
	err := c.Do(ctx, Request{Method: http.MethodGet, Host: HostConsumer, Path: "/order-xp/web/v1/venue/slug/" + slug + "/dynamic/", Query: q, Token: tok, appLocale: true}, &out)
	if err != nil {
		return VenueInfo{}, err
	}
	cur := out.Raw.Currency
	v := VenueInfo{
		ID: out.Venue.ID, Currency: cur, Country: out.Raw.Country,
		SmallOrderBelow: Money{out.Raw.Specs.NoSurcharge, cur}, DeliveryFee: Money{out.Raw.Specs.Fee, cur},
		Open: out.Venue.OpenStatus.IsOpen,
	}
	if v.Open {
		v.ClosesAt = out.Venue.OpenStatus.NextClose
	}
	for _, cf := range out.Venue.Configs {
		if cf.Method == "homedelivery" && cf.Schedule == "standard" {
			v.EstimateMinutes, v.EstimateLabel = cf.Estimate.Mean, cf.Estimate.Label
			break
		}
	}
	return v, nil
}

// SearchItems finds items in a store by name. Prices carry currency, the store's.
func (c *Client) SearchItems(ctx context.Context, tok, slug, currency, query string) ([]Item, error) {
	return c.items(ctx, tok, slug, currency, "/assortment/items/search", map[string]any{"q": query})
}

// ItemsByID reads items of a store by id. Prices carry currency, the store's. No ids, no request.
func (c *Client) ItemsByID(ctx context.Context, tok, slug, currency string, ids []string) ([]Item, error) {
	for _, id := range ids {
		if err := CheckID(id); err != nil {
			return nil, err
		}
	}
	if len(ids) == 0 {
		if err := CheckSlug(slug); err != nil {
			return nil, err
		}
		if currency == "" {
			return nil, errNoCurrency
		}
		return []Item{}, nil
	}
	return c.items(ctx, tok, slug, currency, "/assortment/items", map[string]any{"item_ids": ids})
}

func (c *Client) items(ctx context.Context, tok, slug, currency, tail string, body any) ([]Item, error) {
	if err := CheckSlug(slug); err != nil {
		return nil, err
	}
	if currency == "" {
		return nil, errNoCurrency
	}
	var out struct {
		Categories []struct {
			ID      string   `json:"id"`
			ItemIDs []string `json:"item_ids"`
		} `json:"categories"`
		Items []rawItem `json:"items"`
	}
	err := c.Do(ctx, Request{
		Method: http.MethodPost, Host: HostConsumer,
		Path:  "/consumer-api/consumer-assortment/v1/venues/slug/" + slug + tail,
		Query: url.Values{"language": {c.lang}}, Body: body, Token: tok,
	}, &out)
	if err != nil {
		return nil, err
	}
	cats := map[string][]string{}
	for _, cat := range out.Categories {
		for _, id := range cat.ItemIDs {
			cats[id] = append(cats[id], cat.ID)
		}
	}
	items := make([]Item, 0, len(out.Items))
	for _, r := range out.Items {
		items = append(items, r.item(currency, cats[r.ID]))
	}
	return items, nil
}

type rawItem struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Price         int64  `json:"price"`
	OriginalPrice *int64 `json:"original_price"`
	UnitPrice     *struct {
		Base  int64  `json:"base"`
		Price int64  `json:"price"`
		Unit  string `json:"unit"`
	} `json:"unit_price"`
	Balance  *int64          `json:"purchasable_balance"`
	Disabled json.RawMessage `json:"disabled_info"`
	MaxQty   *int            `json:"max_quantity_per_purchase"`
	Weight   *weightConfig   `json:"sell_by_weight_config"`
	Options  []any           `json:"options"`
	Alcohol  int             `json:"alcohol_permille"`
	Restrict json.RawMessage `json:"restrictions"`
	Tags     []string        `json:"product_hierarchy_tags"`
	Checksum string          `json:"checksum"`
	VATCode  string          `json:"vat_category_code"`
	VATPct   int             `json:"vat_percentage"`
	VATDec   string          `json:"vat_percentage_decimal"`
	Images   []struct {
		URL string `json:"url"`
	} `json:"images"`
}

type weightConfig struct {
	InputType    string `json:"input_type"`
	GramsPerStep int    `json:"grams_per_step"`
	PricePerKg   int64  `json:"price_per_kg"`
}

func (r rawItem) item(cur string, cats []string) Item {
	it := Item{
		ID: r.ID, Name: r.Name, Price: Money{r.Price, cur},
		InStock:         jsonEmpty(r.Disabled) && (r.Balance == nil || *r.Balance > 0),
		NeedsOptions:    len(r.Options) > 0, // a conservative reading: any option group may be required
		AlcoholPermille: r.Alcohol, CategoryIDs: cats,
		ProductTags: r.Tags, Checksum: r.Checksum, VATCategoryCode: r.VATCode, VATPercentage: r.VATPct, VATPercentageDecimal: r.VATDec,
	}
	if r.OriginalPrice != nil && *r.OriginalPrice != r.Price {
		it.OriginalPrice = &Money{*r.OriginalPrice, cur}
	}
	if u := r.UnitPrice; u != nil && unitRE.MatchString(u.Unit) {
		it.UnitPrice = unitText(u.Price, u.Base, cur, u.Unit)
	}
	if r.MaxQty != nil {
		it.MaxQuantity = *r.MaxQty
	}
	if w := r.Weight; w != nil {
		it.ByWeight, it.WeightInput, it.GramsPerStep, it.PricePerKg = true, w.InputType, w.GramsPerStep, &Money{w.PricePerKg, cur}
	}
	if !jsonEmpty(r.Restrict) && string(r.Restrict) != "[]" {
		it.Restrictions = r.Restrict
	}
	it.Restricted = r.Alcohol > 0 || it.Restrictions != nil
	if len(r.Images) > 0 {
		it.ImageURL = r.Images[0].URL
	}
	return it
}

// unitRE is what a unit may look like ("kilogram", "100 g"); other text is not shown as a unit.
var unitRE = regexp.MustCompile(`^[\p{L}\p{N} .]{1,24}$`)

func jsonEmpty(b json.RawMessage) bool { return len(b) == 0 || string(b) == "null" }

// unitText says a unit price given in minor units in major ones, such as "3.29 EUR per kilogram".
func unitText(price, base int64, currency, unit string) string {
	amount := strconv.FormatInt(price, 10)
	if exp, ok := CurrencyExponent(currency); exp != 0 || !ok { // an unknown currency is read as having two digits
		sign, n := "", uint64(price)
		if price < 0 {
			sign, n = "-", uint64(-(price+1))+1
		}
		amount = sign + strconv.FormatUint(n/100, 10) + "." + fmt.Sprintf("%02d", n%100)
	}
	t := amount + " " + currency + " per "
	if base > 1 {
		t += strconv.FormatInt(base, 10) + " "
	}
	return t + unit
}

// AppLink is the page that opens a store in the Wolt app, or "" when a part of it is not
// shaped like Wolt's own (so Wolt data cannot change where the link points).
func AppLink(lang, country, citySlug, slug string) string {
	country = strings.ToLower(country)
	if !langRE.MatchString(lang) || !slugRE.MatchString(country) || !slugRE.MatchString(citySlug) || !slugRE.MatchString(slug) {
		return ""
	}
	return "https://wolt.com/" + lang + "/" + country + "/" + citySlug + "/venue/" + slug
}

// citySlug makes a city's name into Wolt's slug form, or "" when it does not fit.
func citySlug(city string) string {
	s := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(city)), " ", "-")
	if !slugRE.MatchString(s) {
		return ""
	}
	return s
}
