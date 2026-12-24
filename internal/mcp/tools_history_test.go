package mcp

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

func numbers(orders []orderView) []string {
	var out []string
	for _, o := range orders {
		out = append(out, o.Number)
	}
	return out
}

func TestOrderHistoryWalksEveryOrderNewestFirstAndKeepsYandexsWordsMarked(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	whole, got := ask[historyOut](t, r, "order_history", `{"limit":20}`)
	if len(whole.Orders) != 7 || whole.Next != "" {
		t.Fatalf("%d orders, next %q", len(whole.Orders), whole.Next)
	}
	first := whole.Orders[0]
	if first.Total == nil || first.Total.Currency != "KZT" || first.OnItsWay || len(first.Untrusted.Items) == 0 || first.Untrusted.Status == "" {
		t.Fatalf("%+v", first)
	}
	wantUnmarked(t, got, first.Untrusted.Store, first.Untrusted.Items[0])

	var walked []string
	cursor := ""
	for range 8 {
		out, _ := ask[historyOut](t, r, "order_history", `{"limit":3,"cursor":"`+cursor+`"}`)
		walked = append(walked, numbers(out.Orders)...)
		if cursor = out.Next; cursor == "" {
			break
		}
	}
	if !slices.Equal(walked, numbers(whole.Orders)) {
		t.Errorf("walked %v, want %v", walked, numbers(whole.Orders))
	}
	if got := r.tool(t, ann, "order_history", `{"cursor":"nonsense"}`); !got.isError {
		t.Errorf("a made-up cursor was taken: %s", got.said)
	}
}

func TestOnePersonNeverSeesAnothersOrders(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	mine, _ := ask[historyOut](t, r, "order_history", `{"limit":20}`)
	theirs := r.tool(t, bob, "order_history", `{"limit":20}`)
	var out historyOut
	if err := json.Unmarshal(theirs.raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Orders) != 1 || slices.Contains(numbers(mine.Orders), out.Orders[0].Number) {
		t.Fatalf("bob has %v, ann %v", numbers(out.Orders), numbers(mine.Orders))
	}
	for _, name := range []string{ann, bob} {
		number := mine.Orders[0].Number
		if name == ann {
			number = out.Orders[0].Number
		}
		got := r.tool(t, name, "track_order", `{"order_number":"`+number+`"}`)
		if !got.isError || !strings.Contains(got.said, "no order with that number") {
			t.Errorf("%s asking for another's order: %v %s", name, got.isError, got.said)
		}
	}
}

func TestTrackOrderByNumberTellsADeliveredOrderAndNothingIsOnItsWay(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	all, _ := ask[historyOut](t, r, "order_history", `{"limit":20}`)
	oldest := all.Orders[len(all.Orders)-1]
	for name, o := range map[string]orderView{"newest": all.Orders[0], "past the pages looked at": oldest} {
		out, got := ask[trackOut](t, r, "track_order", `{"order_number":"`+o.Number+`"}`)
		if len(out.Orders) != 1 || out.Orders[0].OnItsWay || out.Orders[0].Untrusted.Store == "" && len(out.Orders[0].Untrusted.Items) == 0 ||
			!strings.Contains(out.Orders[0].Link, "yandex.example.com/orders?orderNr="+o.Number) {
			t.Errorf("%s: %s %+v", name, got.said, out.Orders)
		}
	}
	out, got := ask[trackOut](t, r, "track_order", `{}`)
	if len(out.Orders) != 0 || !strings.Contains(got.said, "thin or late") {
		t.Errorf("%s %+v", got.said, out.Orders)
	}
	if got := r.tool(t, ann, "track_order", `{"order_number":"../x"}`); !got.isError {
		t.Errorf("a number that is none was taken: %s", got.said)
	}
}

func TestTrackOrderByNumberGivesAPastOrdersLinesWithHowMany(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	all, _ := ask[historyOut](t, r, "order_history", `{"limit":20}`)
	past := all.Orders[0]
	if past.DifferentItems != 2 {
		t.Fatalf("%+v", past)
	}
	out, got := ask[trackOut](t, r, "track_order", `{"order_number":"`+past.Number+`"}`)
	o := out.Orders[0]
	lines := o.Untrusted.Lines
	if len(lines) != 2 || lines[0].Name == "" || !strings.HasPrefix(lines[0].Amount, "2 × ") || lines[0].Price == "" ||
		strings.HasPrefix(lines[1].Amount, "2 × ") || len(o.Untrusted.Items) != 0 || o.Untrusted.Placed != past.Untrusted.Placed {
		t.Errorf("%+v", o)
	}
	wantAll(t, got.said, "choices", "ask")
	wantUnmarked(t, got, lines[0].Name)
}

// failTracking has Yandex answer every reading of an order's live state badly.
func (r *shopRig) failTracking() {
	r.on(func(w http.ResponseWriter, req *http.Request) bool {
		if !strings.Contains(req.URL.Path, "tracking") {
			return false
		}
		w.WriteHeader(http.StatusInternalServerError)
		return true
	})
}

func TestAListedOrderWhoseTrackingCannotBeReadIsStillTold(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	all, _ := ask[historyOut](t, r, "order_history", `{}`)
	r.failTracking()
	out, got := ask[trackOut](t, r, "track_order", `{"order_number":"`+all.Orders[0].Number+`"}`)
	o := out.Orders[0]
	if o.Total == nil || o.OnItsWay || !strings.Contains(o.Problem, "live status could not be read") || len(o.Untrusted.Lines) == 0 {
		t.Errorf("%s %+v", got.said, o)
	}
}

func TestAnOrderIsOnItsWayOnlyWhenBothTheListAndTheTrackingSaySo(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		listed, onItsWay bool
		status           string
		want             bool
	}{
		"listed as tracked":       {true, true, "cooking", true},
		"listed as tracked, over": {true, true, "delivered", false},
		"listed with no tracking": {true, false, "some_old_word", false},
		"not listed yet":          {false, false, "cooking", true},
	} {
		v := orderView{OnItsWay: c.onItsWay}
		v.live("yandex.example.com", c.listed, yandex.Tracking{Number: "261208-00000001", Status: c.status})
		if v.OnItsWay != c.want {
			t.Errorf("%s: %v", name, v.OnItsWay)
		}
	}
}

func TestAListedOrderThatIsNotTrackedIsNotOnItsWay(t *testing.T) {
	t.Parallel()
	r := orderRig(t)
	r.fill(t, ann)
	r.yandex.SetCheckout(devyandex.Checkout{KeepBasket: true})
	placed := decode[orderOut](t, r.place(t, ann, r.prepare(t, ann, grocer)))
	r.on(func(w http.ResponseWriter, req *http.Request) bool {
		if !strings.Contains(req.URL.Path, "tracking") {
			return false
		}
		w.WriteHeader(http.StatusNotFound)
		return true
	})
	all, got := ask[historyOut](t, r, "order_history", `{}`)
	if all.Orders[0].Number != placed.OrderNumber || all.Orders[0].OnItsWay {
		t.Errorf("%s %+v", got.said, all.Orders[0])
	}
}

func TestATrackedOrderTheNewestPagesLackSaysWhyItHasNoTotal(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	all, _ := ask[historyOut](t, r, "order_history", `{"limit":20}`)
	// A list that is late with the order.
	r.on(func(w http.ResponseWriter, req *http.Request) bool {
		if req.URL.Path != "/eats/v1/orders-info/v1/orders" {
			return false
		}
		_, _ = w.Write([]byte(`{"orders":[]}`))
		return true
	})
	out, got := ask[trackOut](t, r, "track_order", `{"order_number":"`+all.Orders[0].Number+`"}`)
	if o := out.Orders[0]; o.Total != nil || !strings.Contains(o.Problem, "total is not shown") {
		t.Errorf("%s %+v", got.said, o)
	}
}

func TestAnEmptyHistoryIsToldAsYandexListingNoOrdersForTheAccount(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	r.on(func(w http.ResponseWriter, req *http.Request) bool {
		if req.URL.Path != "/eats/v1/orders-info/v1/orders" {
			return false
		}
		_, _ = w.Write([]byte(`{"orders":[]}`))
		return true
	})
	_, got := ask[historyOut](t, r, "order_history", `{}`)
	wantAll(t, got.said, "Yandex Eats lists no orders for this account.", thinList)
}

func TestACancelledOrderThatIsStillFollowedIsNotOnItsWay(t *testing.T) {
	t.Parallel()
	r := orderRig(t)
	r.fill(t, ann)
	placed := decode[orderOut](t, r.place(t, ann, r.prepare(t, ann, grocer)))
	r.yandex.CancelLastOrder()
	all, _ := ask[historyOut](t, r, "order_history", `{}`)
	if o := all.Orders[0]; o.Number != placed.OrderNumber || o.OnItsWay || o.Untrusted.Status != "Cancelled" {
		t.Errorf("listed as %+v", o)
	}
	live, got := ask[trackOut](t, r, "track_order", `{}`)
	if len(live.Orders) != 0 {
		t.Errorf("tracked: %+v", live.Orders)
	}
	wantAll(t, got.said, "No order shows as on its way", "1 order(s) just ended")
	one, _ := ask[trackOut](t, r, "track_order", `{"order_number":"`+placed.OrderNumber+`"}`)
	if len(one.Orders) != 1 || one.Orders[0].OnItsWay || one.Orders[0].Untrusted.Status != "Cancelled" {
		t.Errorf("by its number: %+v", one.Orders)
	}
}
