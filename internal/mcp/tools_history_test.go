//go:build unported

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

// historyEnv is a signed-in call against the dev Yandex Eats, with an order on its way and a delivered one.
func historyEnv(t *testing.T) (e basketEnv, onItsWay, delivered string) {
	return historyWorld(t, true)
}

// wraps stand between the client and the dev Yandex Eats, to make single answers go wrong.
func historyWorld(t *testing.T, active bool, wraps ...func(*devwolt.Server) http.Handler) (e basketEnv, onItsWay, delivered string) {
	t.Helper()
	srv := devwolt.New(devwolt.Options{})
	var h http.Handler = srv
	for _, wrap := range wraps {
		h = wrap(srv)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	var opts []wolt.Option
	for _, h := range []wolt.Host{wolt.HostRestaurant, wolt.HostConsumer, wolt.HostAuth, wolt.HostPayment} {
		opts = append(opts, wolt.WithBaseURL(h, ts.URL))
	}
	w := wolt.New(append(opts, wolt.WithLimiter(wolt.NewLimiter(1000, 1000, time.Now)))...)
	tk, err := w.Refresh(t.Context(), devwolt.DevRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	delivered = srv.AddOrder(northsideID, map[string]int{beerID: 1}, devwolt.StatusDelivered, day)
	if active {
		onItsWay = srv.AddOrder(northsideID, map[string]int{milkID: 2}, devwolt.StatusAcknowledged, day.Add(time.Hour))
	}
	acc := &basketAccounts{token: tk.Access}
	d := newDeps(t, acc)
	d.Wolt = w
	return basketEnv{c: &Call{ID: "ann", d: d}, w: w, tok: tk.Access}, onItsWay, delivered
}

func TestOrderHistoryShowsItemsAndLiveStateOnlyForOrdersOnTheirWay(t *testing.T) {
	t.Parallel()
	e, onItsWay, delivered := historyEnv(t)
	out, said, err := orderHistory(t.Context(), e.c, historyIn{})
	if err != nil {
		t.Fatal(err)
	}
	os := out.(historyOut).Orders
	if len(os) != 2 || os[0].OrderID != onItsWay || os[1].OrderID != delivered || !strings.Contains(said, "update_basket") {
		t.Fatalf("orders %+v said %q", os, said)
	}
	a, d := os[0], os[1]
	if !a.OnItsWay || a.Status.Text != "Being prepared" || a.ArrivesInMin == nil || a.ArrivesInMin.Text != "30-40" ||
		a.Link != "https://wolt.com/en/me/order-tracking/"+onItsWay || a.Total == nil || a.Total.Currency != "EUR" ||
		len(a.Items) != 1 || a.Items[0].ID != milkID || a.Items[0].Quantity != 2 {
		t.Fatalf("order on its way = %+v", a)
	}
	if d.OnItsWay || d.Link != "" || d.ArrivesInMin != nil || d.Status.Text != "Delivered" {
		t.Fatalf("delivered order = %+v", d)
	}
	if a.DeliveryCode != nil {
		t.Fatal("history gave a delivery code")
	}
}

func TestOrderHistoryTellsFailedPaymentsApartFromOrders(t *testing.T) {
	t.Parallel()
	var srv *devwolt.Server
	broken := false
	e, _, _ := historyWorld(t, true, func(s *devwolt.Server) http.Handler {
		srv = s
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if broken && r.URL.Path == "/order-tracking-api/v1/order_history/" {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			s.ServeHTTP(w, r)
		})
	})
	failed := srv.AddOrder(northsideID, map[string]int{milkID: 1}, devwolt.StatusUnpaid, time.Now())
	srv.AddOrder(northsideID, map[string]int{milkID: 1}, devwolt.StatusUnpaid, time.Now().Add(-8*24*time.Hour))
	out, said, err := orderHistory(t.Context(), e.c, historyIn{})
	if err != nil {
		t.Fatal(err)
	}
	h := out.(historyOut)
	if len(h.Orders) != 2 || len(h.Failed) != 1 || !strings.Contains(said, "payment of 1 order(s) failed") {
		t.Fatalf("%+v said %q", h, said)
	}
	if f := h.Failed[0]; f.OrderID != failed || f.Number != "512" || f.Provider != "devpay" || f.Untrusted.Text != "Payment authorization failed" || f.Total == nil {
		t.Errorf("failed = %+v", f)
	}
	broken = true
	if out, said, err = orderHistory(t.Context(), e.c, historyIn{}); err != nil || len(out.(historyOut).Orders) != 2 || !strings.Contains(said, "could not be read") {
		t.Errorf("%+v said %q, %v", out, said, err)
	}
}

func TestOrderHistoryHonoursTheLimit(t *testing.T) {
	t.Parallel()
	e, _, _ := historyEnv(t)
	out, _, err := orderHistory(t.Context(), e.c, historyIn{Limit: 1})
	if err != nil || len(out.(historyOut).Orders) != 1 {
		t.Fatalf("out %+v err %v", out, err)
	}
}

func TestTrackOrderWithoutAnIDFollowsOnlyOrdersOnTheirWay(t *testing.T) {
	t.Parallel()
	e, onItsWay, _ := historyEnv(t)
	out, _, err := trackOrder(t.Context(), e.c, trackIn{})
	if err != nil {
		t.Fatal(err)
	}
	os := out.(trackOut).Orders
	if len(os) != 1 || os[0].OrderID != onItsWay || os[0].Status.Text != "Being prepared" ||
		os[0].DeliveryCode == nil || os[0].DeliveryCode.Text != "482" || os[0].Link == "" || os[0].Store != "northside-market" {
		t.Fatalf("orders = %+v", os)
	}
}

func TestTrackOrderByIDOfADeliveredOrderHasNoCodeAndSaysDelivered(t *testing.T) {
	t.Parallel()
	e, _, delivered := historyEnv(t)
	out, _, err := trackOrder(t.Context(), e.c, trackIn{OrderID: delivered})
	if err != nil {
		t.Fatal(err)
	}
	o := out.(trackOut).Orders[0]
	if o.Status.Text != "Order delivered" || o.OnItsWay || o.DeliveryCode != nil || o.ArrivesInMin != nil {
		t.Fatalf("order = %+v", o)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(strings.ToLower(string(raw)), "address") {
		t.Fatalf("answer mentions an address: %s", raw)
	}
}

func TestTrackOrderSaysSoWhenNothingIsOnItsWay(t *testing.T) {
	t.Parallel()
	e, _, _ := historyWorld(t, false)
	out, said, err := trackOrder(t.Context(), e.c, trackIn{})
	if err != nil || len(out.(trackOut).Orders) != 0 || !strings.Contains(said, "No orders are on their way") {
		t.Fatalf("out %+v said %q err %v", out, said, err)
	}
}

func TestTrackOrderRefusesABadOrUnknownID(t *testing.T) {
	t.Parallel()
	e, _, _ := historyEnv(t)
	for _, id := range []string{"../x", "ffffffffffffffffffffffff"} {
		if _, _, err := trackOrder(t.Context(), e.c, trackIn{OrderID: id}); err == nil {
			t.Fatalf("id %q was not refused", id)
		} else if !errors.As(err, new(refusal)) {
			t.Fatalf("id %q: err %v is not a plain refusal", id, err)
		}
	}
}

func TestOrderHistoryShowsGramsForAWeighedLineAndAnUnambiguousDate(t *testing.T) {
	t.Parallel()
	e, _, _ := historyEnv(t)
	out, said, err := orderHistory(t.Context(), e.c, historyIn{})
	if err != nil {
		t.Fatal(err)
	}
	d := out.(historyOut).Orders[1]
	if d.Placed == nil || d.Placed.Text != "1 Dec 2026, 12:00 local time, no zone given" {
		t.Fatalf("placed = %+v", d.Placed)
	}
	if !strings.Contains(said, "grams") {
		t.Fatalf("said %q", said)
	}
}

func TestPlacedTextKeepsAnUnreadableDateAsItIs(t *testing.T) {
	t.Parallel()
	if got := placedText("14/03/2027, 19:05"); got != "14 Mar 2027, 19:05 local time, no zone given" {
		t.Fatalf("got %q", got)
	}
	if got := placedText("Today"); got != "Today" {
		t.Fatalf("got %q", got)
	}
}

func TestWeighedLineInHistoryCarriesGramsNotQuantity(t *testing.T) {
	t.Parallel()
	v := historyView("en", wolt.Order{ID: "x", Items: []wolt.OrderItem{{ID: "a", Name: "Apples", Count: 1, Grams: 500}, {ID: "b", Name: "Milk", Count: 2}}})
	b, _ := json.Marshal(v.Items)
	if !strings.Contains(string(b), `"grams":500`) || strings.Contains(string(b), `"quantity":1`) || !strings.Contains(string(b), `"quantity":2`) {
		t.Fatalf("items = %s", b)
	}
}

// twoOnTheirWay has two orders on their way, the newer of which answers its live state with live.
func twoOnTheirWay(t *testing.T, live http.HandlerFunc) (e basketEnv, bad, good string) {
	t.Helper()
	var srv *devwolt.Server
	var failing atomic.Value
	failing.Store("")
	e, good, _ = historyWorld(t, true, func(s *devwolt.Server) http.Handler {
		srv = s
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/order_details/by_ids" && r.URL.Query().Get("purchases") == failing.Load() {
				live(w, r)
				return
			}
			s.ServeHTTP(w, r)
		})
	})
	bad = srv.AddOrder(northsideID, map[string]int{milkID: 1}, devwolt.StatusAcknowledged, time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC))
	failing.Store(bad)
	return e, bad, good
}

func answering(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
}

func hanging(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

func TestOrderHistoryAndTrackingKeepTheRestWhenOneLiveStatusFails(t *testing.T) {
	t.Parallel()
	for name, live := range map[string]http.HandlerFunc{
		"fails": answering(http.StatusBadGateway), "runs out of time": hanging,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, bad, good := twoOnTheirWay(t, live)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			out, said, err := orderHistory(ctx, e.c, historyIn{})
			if err != nil {
				t.Fatal(err)
			}
			os := out.(historyOut).Orders
			if len(os) != 3 || os[0].OrderID != bad || os[0].Problem == "" || os[0].Total == nil || len(os[0].Items) != 1 ||
				os[2].Problem != "" || !strings.Contains(said, "problem") {
				t.Fatalf("orders %+v said %q", os, said)
			}

			ctx, cancel = context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			out, said, err = trackOrder(ctx, e.c, trackIn{})
			if err != nil {
				t.Fatal(err)
			}
			tr := out.(trackOut).Orders
			if len(tr) != 2 || tr[0].OrderID != bad || tr[0].Problem == "" || tr[0].Untrusted.Name == "" ||
				tr[1].OrderID != good || !strings.Contains(said, "problem") {
				t.Fatalf("orders %+v said %q", tr, said)
			}
		})
	}
}

func TestAnOrderWoltHasNoLiveStatusForIsNotCalledPartial(t *testing.T) {
	t.Parallel()
	e, bad, good := twoOnTheirWay(t, answering(http.StatusNotFound))
	out, said, err := orderHistory(t.Context(), e.c, historyIn{})
	if err != nil {
		t.Fatal(err)
	}
	os := out.(historyOut).Orders
	if len(os) != 3 || os[0].OrderID != bad || os[0].Problem != "" || strings.Contains(said, "partial") {
		t.Fatalf("orders %+v said %q", os, said)
	}
	out, said, err = trackOrder(t.Context(), e.c, trackIn{})
	if err != nil {
		t.Fatal(err)
	}
	tr := out.(trackOut).Orders
	if len(tr) != 2 || tr[0].OrderID != bad || tr[0].Problem != "" || tr[0].Untrusted.Name == "" ||
		tr[1].OrderID != good || strings.Contains(said, "partial") {
		t.Fatalf("orders %+v said %q", tr, said)
	}
}

func TestLiveOrdersPastTheCapAreListedWithAProblem(t *testing.T) {
	t.Parallel()
	var srv *devwolt.Server
	e, oldest, _ := historyWorld(t, true, func(s *devwolt.Server) http.Handler {
		srv = s
		return s
	})
	for i := range maxLive {
		srv.AddOrder(northsideID, map[string]int{milkID: 1}, devwolt.StatusAcknowledged, time.Date(2026, 12, 2, i, 0, 0, 0, time.UTC))
	}
	out, _, err := orderHistory(t.Context(), e.c, historyIn{Limit: maxOrders})
	if err != nil {
		t.Fatal(err)
	}
	history := out.(historyOut).Orders
	out, said, err := trackOrder(t.Context(), e.c, trackIn{})
	if err != nil {
		t.Fatal(err)
	}
	for name, os := range map[string][]orderView{"history": history[:maxLive+1], "tracking": out.(trackOut).Orders} {
		if len(os) != maxLive+1 || os[maxLive-1].Problem != "" || os[maxLive].OrderID != oldest || os[maxLive].Problem == "" {
			t.Errorf("%s: %+v", name, os)
		}
	}
	if !strings.Contains(said, "partial") {
		t.Errorf("said %q", said)
	}
}

func TestOrderHistoryAndTrackingStopOnARefusedToken(t *testing.T) {
	t.Parallel()
	e, _, _ := twoOnTheirWay(t, answering(http.StatusUnauthorized))
	if _, _, err := orderHistory(t.Context(), e.c, historyIn{}); !errors.Is(err, wolt.ErrUnauthorized) {
		t.Fatalf("history err = %v", err)
	}
	if _, _, err := trackOrder(t.Context(), e.c, trackIn{}); !errors.Is(err, wolt.ErrUnauthorized) {
		t.Fatalf("track err = %v", err)
	}
}

func TestTrackOrderByIDGivesItsOwnError(t *testing.T) {
	t.Parallel()
	e, bad, _ := twoOnTheirWay(t, answering(http.StatusBadGateway))
	var tr *wolt.TransientError
	if _, _, err := trackOrder(t.Context(), e.c, trackIn{OrderID: bad}); !errors.As(err, &tr) {
		t.Fatalf("err = %v", err)
	}
}

func TestOrdersInAnUnknownCurrencyAreShownWithoutATotal(t *testing.T) {
	t.Parallel()
	var srv *devwolt.Server
	e, onItsWay, delivered := historyWorld(t, true, func(s *devwolt.Server) http.Handler {
		srv = s
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, r)
			body := rec.Body.Bytes()
			switch r.URL.Path {
			case "/order-xp/web/v1/pages/orders": // only the newest order's total
				body = bytes.Replace(body, []byte(`"EUR`), []byte(`"UAH`), 1)
			case "/v2/order_details/by_ids":
				body = bytes.ReplaceAll(body, []byte(`"EUR"`), []byte(`"UAH"`))
			}
			maps.Copy(w.Header(), rec.Header())
			w.Header().Del("Content-Length")
			w.WriteHeader(rec.Code)
			_, _ = w.Write(body)
		})
	})
	out, said, err := orderHistory(t.Context(), e.c, historyIn{})
	if err != nil {
		t.Fatal(err)
	}
	os := out.(historyOut).Orders
	if len(os) != 2 || os[0].Total != nil || !strings.Contains(os[0].Problem, "currency") || os[1].OrderID != delivered ||
		os[1].Total == nil || os[1].Problem != "" || !strings.Contains(said, "problem") {
		t.Fatalf("orders %+v said %q", os, said)
	}
	out, _, err = trackOrder(t.Context(), e.c, trackIn{OrderID: onItsWay})
	if err != nil {
		t.Fatal(err)
	}
	if o := out.(trackOut).Orders[0]; o.Total != nil || !strings.Contains(o.Problem, "currency") {
		t.Fatalf("order = %+v", o)
	}
}

func TestOrderHistoryNamesTheStoreTheOtherToolsTake(t *testing.T) {
	t.Parallel()
	e, _, _ := historyEnv(t)
	out, _, err := orderHistory(t.Context(), e.c, historyIn{})
	if err != nil {
		t.Fatal(err)
	}
	o := out.(historyOut).Orders[0]
	if _, err := e.w.VenueDynamic(t.Context(), e.tok, o.Store, 0, 0); err != nil || o.StoreID == "" {
		t.Fatalf("store %q of order %+v: %v", o.Store, o, err)
	}
	b, _ := json.Marshal(historyView("en", wolt.Order{ID: "x"}))
	if strings.Contains(string(b), `"store":`) {
		t.Fatalf("an order without a slug gave %s", b)
	}
}

func TestAnOrderOnItsWayIsTimedInUTCAsOrderMessagesAre(t *testing.T) {
	t.Parallel()
	e, _, _ := historyEnv(t)
	out, said, err := orderHistory(t.Context(), e.c, historyIn{})
	if err != nil {
		t.Fatal(err)
	}
	if o := out.(historyOut).Orders[0]; o.PlacedUTC != "2026-12-01 13:00 UTC" || !strings.Contains(said, "placed_utc") {
		t.Errorf("history: %q, said %q", o.PlacedUTC, said)
	}
	out, _, err = trackOrder(t.Context(), e.c, trackIn{})
	if err != nil {
		t.Fatal(err)
	}
	if o := out.(trackOut).Orders[0]; o.PlacedUTC != "2026-12-01 13:00 UTC" {
		t.Errorf("tracking: %q", o.PlacedUTC)
	}
}

func TestAFinishedOrdersUTCTimeComesFromTrackOrderByID(t *testing.T) {
	t.Parallel()
	e, _, delivered := historyEnv(t)
	out, said, err := orderHistory(t.Context(), e.c, historyIn{})
	if err != nil {
		t.Fatal(err)
	}
	if o := out.(historyOut).Orders[1]; o.PlacedUTC != "" || !strings.Contains(said, "track_order with its id") {
		t.Errorf("history: %q, said %q", o.PlacedUTC, said)
	}
	out, _, err = trackOrder(t.Context(), e.c, trackIn{OrderID: delivered})
	if err != nil {
		t.Fatal(err)
	}
	if o := out.(trackOut).Orders[0]; o.PlacedUTC != "2026-12-01 12:00 UTC" {
		t.Errorf("tracking: %q", o.PlacedUTC)
	}
}

func TestAnAnswerWithoutAListOfOrdersIsNotCalledNoOrders(t *testing.T) {
	t.Parallel()
	for body, listed := range map[string]bool{`{}`: false, `{"orders":[]}`: true} {
		e, _, _ := historyWorld(t, false, func(next *devwolt.Server) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/pages/orders") {
					_, _ = w.Write([]byte(body))
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		_, history, err := orderHistory(t.Context(), e.c, historyIn{})
		if err != nil {
			t.Fatal(err)
		}
		_, tracked, err := trackOrder(t.Context(), e.c, trackIn{})
		if err != nil {
			t.Fatal(err)
		}
		for said, none := range map[string]string{history: "There are no orders yet.", tracked: "No orders are on their way."} {
			if (said == none) != listed || strings.Contains(said, "no list of orders") == listed {
				t.Errorf("%s: said %q", body, said)
			}
		}
	}
}

func TestOrderHistoryWalksBackThroughEveryOrderByCursor(t *testing.T) {
	t.Parallel()
	var srv *devwolt.Server
	e, _, _ := historyWorld(t, true, func(s *devwolt.Server) http.Handler { srv = s; return s })
	want := 2*devwolt.OrdersPerPage + 7
	day := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for range want - 2 {
		srv.AddOrder(northsideID, map[string]int{milkID: 1}, devwolt.StatusDelivered, day)
	}
	newest := srv.AddOrder(northsideID, map[string]int{milkID: 1}, devwolt.StatusAcknowledged, day)
	want++
	srv.AddOrder(northsideID, map[string]int{milkID: 1}, devwolt.StatusUnpaid, time.Now())

	seen, cursor, said := map[string]bool{}, "", ""
	for call := 0; ; call++ {
		out, s, err := orderHistory(t.Context(), e.c, historyIn{Limit: maxOrders, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		h := out.(historyOut)
		if call == 0 && (h.Orders[0].OrderID != newest || h.Orders[0].Status.Text != "Being prepared" || len(h.Failed) != 1) {
			t.Fatalf("the newest orders = %+v, failed %+v", h.Orders[0], h.Failed)
		}
		if call > 0 && (len(h.Failed) != 0 || strings.Contains(s, "failed")) {
			t.Fatalf("older orders came with failed payments: %+v, said %q", h.Failed, s)
		}
		for _, o := range h.Orders {
			if seen[o.OrderID] {
				t.Fatalf("order %s was listed twice", o.OrderID)
			}
			seen[o.OrderID] = true
		}
		if cursor, said = h.Next, s; cursor == "" {
			break
		}
		if !strings.Contains(s, "pass next_cursor as cursor") || strings.Contains(cursor, "older-than") {
			t.Fatalf("said %q with cursor %q", s, cursor)
		}
		if call > want {
			t.Fatal("the cursor never ends")
		}
	}
	if len(seen) != want || !strings.Contains(said, "These are the oldest") {
		t.Fatalf("%d of %d orders listed, last said %q", len(seen), want, said)
	}
}

func TestOrderHistoryRefusesACursorItDidNotGive(t *testing.T) {
	t.Parallel()
	e, _, _ := historyEnv(t)
	for name, cursor := range map[string]string{
		"not a cursor":                   "next",
		"a cursor to nowhere":            historyCursor{}.String(),
		"a page Yandex Eats gave no one": historyCursor{Page: "older-than-ffffffffffffffffffffffff"}.String(),
		"a page of no shape":             historyCursor{Page: "a\nb"}.String(),
	} {
		_, _, err := orderHistory(t.Context(), e.c, historyIn{Cursor: cursor})
		var r refusal
		if !errors.As(err, &r) || !strings.Contains(r.Error(), "Leave cursor out") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestOrderHistorySaysSoWhenOlderOrdersCannotBeFollowed(t *testing.T) {
	t.Parallel()
	e, _, _ := historyWorld(t, false, func(next *devwolt.Server) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/pages/orders") {
				_, _ = w.Write([]byte(`{"orders":[],"next_page_token":{"page":2}}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	out, said, err := orderHistory(t.Context(), e.c, historyIn{})
	if err != nil || out.(historyOut).Next != "" || !strings.Contains(said, "cannot be followed here") {
		t.Fatalf("out %+v said %q, %v", out, said, err)
	}
}
