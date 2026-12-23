package devyandex

import (
	"fmt"
	"testing"
	"time"
)

type historyAnswer struct {
	Orders []struct {
		Nr      string `json:"order_nr"`
		Widgets struct {
			General struct {
				Status struct {
					Text string `json:"text"`
				} `json:"status"`
			} `json:"general"`
		} `json:"widgets"`
	} `json:"orders"`
	Page struct {
		Cursor string `json:"cursor"`
		More   bool   `json:"has_more"`
	} `json:"pagination_settings"`
}

func (v visitor) history(cursor string) historyAnswer {
	v.t.Helper()
	body := `{"goods_items_limit":6}`
	if cursor != "" {
		body = fmt.Sprintf(`{"goods_items_limit":6,"pagination_settings":{"cursor":%q,"has_more":true}}`, cursor)
	}
	var out historyAnswer
	if status := v.call("POST", "/eats/v1/orders-info/v1/orders", body, &out); status != 200 {
		v.t.Fatalf("orders = %d", status)
	}
	return out
}

func TestHistoryComesInPagesByCursor(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	first := v.history("")
	second := v.history(first.Page.Cursor)
	seen := map[string]bool{}
	for _, o := range append(first.Orders, second.Orders...) {
		seen[o.Nr] = true
	}
	if !first.Page.More || second.Page.More || len(seen) != 7 {
		t.Errorf("pages of %d and %d, more %v then %v", len(first.Orders), len(second.Orders), first.Page.More, second.Page.More)
	}
}

func TestOnePersonNeverSeesAnothersOrders(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	_, nr := v.order(v.basket())
	other := v.as(SessionB)
	mine := map[string]bool{}
	for _, o := range v.history("").Orders {
		mine[o.Nr] = true
	}
	if !mine[nr] {
		t.Fatalf("own order %s not listed", nr)
	}
	for _, o := range other.history("").Orders {
		if mine[o.Nr] {
			t.Errorf("the other person sees %s", o.Nr)
		}
	}
	if o := other.awaiting(); o.Nr != "" {
		t.Errorf("awaiting for the other: %s", o.Nr)
	}
	body := fmt.Sprintf(`{"order_nr":%q}`, nr)
	for name, status := range map[string]int{
		"reading":  other.call("POST", "/eats/v1/eats-payments/v1/order/tracking", fmt.Sprintf(`{"order_id":%q}`, nr), nil),
		"cancel":   other.cancel(nr),
		"details":  other.call("POST", "/eats/v1/orders-info/v1/desktop/order-details", body, nil),
		"tracking": other.call("GET", "/eats/v1/eats-orders-tracking/v1/tracking-for-desktop?order_nr="+nr, "", nil),
	} {
		if status != 404 {
			t.Errorf("%s of another's order = %d", name, status)
		}
	}
	for name, status := range map[string]int{
		"details":  v.call("POST", "/eats/v1/orders-info/v1/desktop/order-details", body, nil),
		"tracking": v.call("GET", "/eats/v1/eats-orders-tracking/v1/tracking-for-desktop?order_nr="+nr, "", nil),
	} {
		if status != 200 {
			t.Errorf("own %s = %d", name, status)
		}
	}
}

// Where the real tracking tells when the order will arrive, its list tells the status.
func TestAPaidOrdersTrackingTellsTheArrivalAndTheListTheStatus(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	s.SetPayment(Payment{Script: PaidAtOnce})
	s.SetClock(func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) })
	_, nr := v.order(v.basket())
	v.reading(nr)
	var tracked struct {
		Order struct {
			Title    string `json:"title"`
			Subtitle string `json:"subtitle"`
		} `json:"tracked_order"`
	}
	v.call("GET", "/eats/v1/eats-orders-tracking/v1/tracking-for-desktop?order_nr="+nr, "", &tracked)
	// 12:00 UTC is 17:00 by the stores' clocks.
	if got := tracked.Order; got.Title != "Will arrive at 17:35−17:45" || got.Subtitle == "" || got.Subtitle == "Green Crate Market" {
		t.Errorf("tracking %+v", got)
	}
	var list struct {
		Orders []struct {
			Widgets struct {
				General struct {
					Status struct {
						Text string `json:"text"`
					} `json:"status"`
				} `json:"general"`
			} `json:"widgets"`
		} `json:"orders"`
	}
	v.call("POST", "/eats/v1/orders-info/v1/orders", `{"goods_items_limit":3}`, &list)
	if len(list.Orders) == 0 || list.Orders[0].Widgets.General.Status.Text != "Paid" {
		t.Errorf("list %+v", list.Orders)
	}
}
