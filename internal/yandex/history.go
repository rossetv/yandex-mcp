package yandex

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const historyItems = 6

var (
	// ErrBadCursor means a history cursor is not one History gave.
	ErrBadCursor = errors.New("yandex: not a cursor of the order history")
	// ErrNotTracked means Yandex follows no such order: it is not on its way.
	ErrNotTracked = errors.New("yandex: Yandex is not tracking this order")
)

// History gives a page of the person's orders, newest first, and the cursor of the next page, or "".
// A short or empty page says nothing about what was ordered.
func (c *Client) History(ctx context.Context, token, cursor string) ([]Order, string, error) {
	body := struct {
		Limit int             `json:"goods_items_limit"`
		Page  json.RawMessage `json:"pagination_settings,omitempty"`
	}{Limit: historyItems}
	if cursor != "" {
		var page map[string]any
		if len(cursor) > 1000 || json.Unmarshal([]byte(cursor), &page) != nil || page == nil {
			return nil, "", ErrBadCursor
		}
		body.Page = json.RawMessage(cursor)
	}
	var out struct {
		Orders []struct {
			Number  string `json:"order_nr"`
			Widgets struct {
				General struct {
					Name     string          `json:"name"`
					Date     string          `json:"date"`
					Cost     json.RawMessage `json:"cost_value"`
					Currency string          `json:"currency"`
					Status   struct {
						Text string `json:"text"`
					} `json:"status"`
				} `json:"general"`
				Goods struct {
					Items []struct {
						Title string `json:"title"`
					} `json:"items"`
					Total int `json:"total_items_number"`
				} `json:"goods"`
				Tracking *struct{} `json:"tracking"`
			} `json:"widgets"`
		} `json:"orders"`
		Page   json.RawMessage `json:"pagination_settings"`
		Update struct {
			Numbers []string `json:"order_nrs_to_update"`
		} `json:"update_settings"`
	}
	err := c.operation(ctx)(request{Method: http.MethodPost, Path: "/eats/v1/orders-info/v1/orders", Token: token, Body: body}, &out)
	if err != nil {
		return nil, "", err
	}
	if out.Orders == nil {
		return nil, "", &shapeError{}
	}
	orders := make([]Order, 0, len(out.Orders))
	for _, w := range out.Orders {
		g := w.Widgets.General
		o := Order{Number: cleanWords(w.Number), StoreName: cleanWords(g.Name), Date: cleanWords(g.Date),
			Status: cleanWords(g.Status.Text), Items: []string{}, ItemCount: w.Widgets.Goods.Total,
			OnItsWay: w.Widgets.Tracking != nil || slices.Contains(out.Update.Numbers, w.Number)}
		if total, err := ParseMoney(scalar(g.Cost), g.Currency); err == nil {
			o.Total = &total
		}
		for _, it := range w.Widgets.Goods.Items {
			o.Items = append(o.Items, cleanWords(it.Title))
		}
		o.ItemCount = max(o.ItemCount, len(o.Items))
		orders = append(orders, o)
	}
	var page struct {
		More bool `json:"has_more"`
	}
	next := ""
	if json.Unmarshal(out.Page, &page) == nil && page.More {
		next = string(out.Page)
	}
	return orders, next, nil
}

// OrderedItem is one line of an order's details, in Yandex's words.
type OrderedItem struct {
	Name   string `json:"name"`
	Amount string `json:"amount,omitempty"`
	Price  string `json:"price,omitempty"`
	// Replacement marks what the store put in place of something ordered.
	Replacement bool `json:"replacement,omitempty"`
}

// OrderDetail is what Yandex shows of one order.
type OrderDetail struct {
	Number string        `json:"order_number"`
	Date   string        `json:"date"`
	Items  []OrderedItem `json:"items"`
	Lines  []string      `json:"lines,omitempty"` // the other rows, such as the sums
}

// detailText is a text of the details page: words, or an amount.
type detailText struct {
	Value  json.RawMessage `json:"value"`
	Amount json.RawMessage `json:"price_value"`
	Text   *detailText     `json:"text"`
}

func (t *detailText) words(currency string) string {
	switch {
	case t == nil:
		return ""
	case t.Text != nil:
		return t.Text.words(currency)
	}
	if s := scalar(t.Value); s != "" {
		return cleanWords(s)
	}
	if s := scalar(t.Amount); s != "" {
		return cleanWords(s + " " + currency)
	}
	return ""
}

type detailProduct struct {
	Name  string `json:"name"`
	Price struct {
		Actual *detailText `json:"actual_price"`
	} `json:"price"`
	Measurement *detailText `json:"actual_measurement"`
}

// OrderDetails gives one order's details.
func (c *Client) OrderDetails(ctx context.Context, token, orderNr string) (OrderDetail, error) {
	if err := CheckOrderNr(orderNr); err != nil {
		return OrderDetail{}, err
	}
	var out struct {
		Order struct {
			Number   string          `json:"order_nr"`
			Currency json.RawMessage `json:"currency"`
			Header   struct {
				Created string `json:"created_at"`
			} `json:"header"`
			Sections []struct {
				Type    string `json:"type"`
				Payload struct {
					Rows []struct {
						Payload struct {
							Text  *detailText `json:"text"`
							Left  *detailText `json:"left_part"`
							Right *detailText `json:"right_part"`
						} `json:"payload"`
					} `json:"rows"`
					Blocks []struct {
						Payload struct {
							Rows []struct {
								Payload struct {
									Product      detailProduct `json:"product"`
									Replacements []struct {
										Product detailProduct `json:"product"`
									} `json:"replacement_products"`
								} `json:"payload"`
							} `json:"rows"`
						} `json:"payload"`
					} `json:"blocks"`
				} `json:"payload"`
			} `json:"sections"`
		} `json:"order"`
	}
	err := c.operation(ctx)(request{Method: http.MethodPost, Path: "/eats/v1/orders-info/v1/desktop/order-details", Token: token,
		Body: map[string]string{"order_nr": orderNr}}, &out)
	if err != nil {
		return OrderDetail{}, err
	}
	o := out.Order
	if o.Number != orderNr {
		return OrderDetail{}, &shapeError{}
	}
	// A code, or an object with the code in it.
	currency := scalar(o.Currency)
	if currency == "" {
		var named struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(o.Currency, &named)
		currency = named.Code
	}
	d := OrderDetail{Number: o.Number, Date: cleanWords(o.Header.Created), Items: []OrderedItem{}}
	item := func(p detailProduct, replacement bool) {
		d.Items = append(d.Items, OrderedItem{Name: cleanWords(p.Name), Amount: p.Measurement.words(currency),
			Price: p.Price.Actual.words(currency), Replacement: replacement})
	}
	for _, s := range o.Sections {
		for _, r := range s.Payload.Rows {
			p := r.Payload
			line := p.Text.words(currency)
			if line == "" {
				line = strings.Trim(p.Left.words(currency)+": "+p.Right.words(currency), ": ")
			}
			if line != "" {
				d.Lines = append(d.Lines, line)
			}
		}
		for _, b := range s.Payload.Blocks {
			for _, r := range b.Payload.Rows {
				item(r.Payload.Product, false)
				for _, x := range r.Payload.Replacements {
					item(x.Product, true)
				}
			}
		}
	}
	return d, nil
}

// Track gives the live state of an order on its way.
func (c *Client) Track(ctx context.Context, token, orderNr string) (Tracking, error) {
	if err := CheckOrderNr(orderNr); err != nil {
		return Tracking{}, err
	}
	var out struct {
		Order *struct {
			Number   string `json:"order_nr"`
			Title    string `json:"title"`
			Subtitle string `json:"subtitle"`
		} `json:"tracked_order"`
		About struct {
			Store  string `json:"place_name"`
			Slug   string `json:"place_slug"`
			Status string `json:"order_status"`
		} `json:"analytics"`
	}
	err := c.operation(ctx)(request{Method: http.MethodGet, Path: "/eats/v1/eats-orders-tracking/v1/tracking-for-desktop",
		Query: url.Values{"order_nr": {orderNr}}, Token: token}, &out)
	switch {
	case err != nil:
		return Tracking{}, err
	case out.Order == nil:
		return Tracking{}, ErrNotTracked
	case out.Order.Number != orderNr:
		return Tracking{}, &shapeError{}
	}
	return Tracking{Number: orderNr, StoreName: cleanWords(out.About.Store), StoreSlug: cleanWords(out.About.Slug),
		Status: cleanWords(out.About.Status), Arrival: cleanWords(out.Order.Title), Words: cleanWords(out.Order.Subtitle)}, nil
}
