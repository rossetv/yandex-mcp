//go:build unported

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

type ordersFake struct {
	res     order.Result
	err     error
	asked   wolt.Money
	calls   int
	ordered *bool
	checked bool
}

func (o *ordersFake) Prepare(context.Context, string, shop.Venue) (order.Quote, error) {
	return order.Quote{}, o.err
}

func (o *ordersFake) Unclear(context.Context, string, ...string) (map[string]string, error) {
	return nil, o.err
}

func (o *ordersFake) Resolve(ctx context.Context, _, _ string, ordered bool, _ string) (order.Result, error) {
	o.calls++
	o.checked = order.PersonChecked(ctx)
	o.ordered = &ordered
	return o.res, o.err
}

func (o *ordersFake) Place(_ context.Context, _, _, _ string, total wolt.Money) (order.Result, error) {
	o.calls++
	o.asked = total
	return o.res, o.err
}

type limitAccounts struct {
	accountsFake
	set      *wolt.Money
	limit    *wolt.Money
	ordering bool
}

func (a *limitAccounts) Settings(context.Context, string) (accounts.Settings, error) {
	return accounts.Settings{Limit: a.limit, Ordering: a.ordering}, nil
}

func (a *limitAccounts) SetLimit(_ context.Context, _ string, m wolt.Money) error {
	a.set = &m
	return nil
}

func TestTheOrderToolsWarnAboutRealMoney(t *testing.T) {
	t.Parallel()
	srv := newServer(newDeps(t, &accountsFake{}), sdk.NewSchemaCache(), []func(*registry){registerOrder})
	ct, st := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if b, _ := json.Marshal(tool); strings.Contains(string(b), "search_stores") {
			t.Errorf("%s refers to a tool that does not exist: %s", tool.Name, b)
		}
		switch tool.Name {
		case "prepare_order":
			if !strings.Contains(tool.Description, "REAL MONEY") || !strings.Contains(tool.Description, "agreement") ||
				!strings.Contains(tool.Description, "do what the answer says next") || strings.Contains(tool.Description, "Yandex Eats app") {
				t.Errorf("prepare_order: %s", tool.Description)
			}
		case "place_order":
			d := tool.Description
			if !strings.Contains(d, "REAL MONEY") || !strings.Contains(d, "NEVER retry") || !strings.Contains(d, "order_history") {
				t.Errorf("place_order: %s", d)
			}
			if tool.Annotations.DestructiveHint == nil || !*tool.Annotations.DestructiveHint {
				t.Error("place_order is not marked destructive")
			}
		case "resolve_order":
			d := tool.Description
			if !strings.Contains(d, "NEVER orders or pays") || !strings.Contains(d, "evidence") || !strings.Contains(d, "second real order") ||
				!strings.Contains(d, "NOT proof that nothing was ordered") || !strings.Contains(d, "lower than the one agreed") || !strings.Contains(d, "10 minutes") {
				t.Errorf("resolve_order: %s", d)
			}
		case "set_order_limit":
			if !strings.Contains(tool.Description, "how much Claude can spend") {
				t.Errorf("set_order_limit: %s", tool.Description)
			}
		}
	}
	if len(list.Tools) != 4 {
		t.Errorf("%d tools", len(list.Tools))
	}
}

func TestPlaceOrderAnswersByWhatHappened(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		res  order.Result
		want []string
	}{
		"placed": {order.Result{Status: order.StatusPlaced, OrderID: "a1f0c2d3e4b5968778695a4b", Charged: wolt.Money{Amount: 1250, Currency: "EUR"}, Tracking: "https://yandex.example.test/t"},
			[]string{"a1f0c2d3e4b5968778695a4b", "EUR 12.50", "follows the weight delivered", "refunds happen in the Yandex Eats app"}},
		"needs app": {order.Result{Status: order.StatusNeedsApp, Reason: "card check"}, []string{"untrusted", "Yandex Eats app"}},
		"unknown":   {order.Result{Status: order.StatusUnknown}, []string{"UNKNOWN", "order_history", "Do NOT place it again", "lower than the one agreed", "not proof that nothing was ordered"}},
	} {
		o := &ordersFake{res: tc.res}
		d := newDeps(t, &accountsFake{})
		d.Orders = o
		_, said, err := placeOrder(t.Context(), &Call{ID: "a", d: d}, placeIn{Code: "C", StoreID: "s", Total: Money{Amount: "12.50", Currency: "eur"}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(said, "card check") {
			t.Errorf("%s: Yandex Eats' words are in said: %q", name, said)
		}
		for _, w := range tc.want {
			if !strings.Contains(said, w) {
				t.Errorf("%s: %q lacks %q", name, said, w)
			}
		}
		if o.asked != (wolt.Money{Amount: 1250, Currency: "EUR"}) {
			t.Errorf("%s: asked for %+v", name, o.asked)
		}
	}
}

func TestPlaceOrderRefusesAnUnreadableTotalWithoutOrdering(t *testing.T) {
	t.Parallel()
	for _, total := range []Money{{"12.505", "EUR"}, {"-5", "EUR"}, {"abc", "EUR"}, {"12.50", "XXX"}, {"0", "EUR"}} {
		o := &ordersFake{}
		d := newDeps(t, &accountsFake{})
		d.Orders = o
		if _, _, err := placeOrder(t.Context(), &Call{ID: "a", d: d}, placeIn{Code: "C", StoreID: "s", Total: total}); err == nil || o.calls != 0 {
			t.Errorf("total %+v: err %v, %d calls", total, err, o.calls)
		}
	}
}

func TestOrderRefusalsReachClaudeAsTheirOwnSentence(t *testing.T) {
	t.Parallel()
	for _, err := range []error{&order.Refusal{Reason: "the store is closed"}, order.ErrExpired, order.ErrMismatch, order.ErrChanged, order.ErrUnknown} {
		d := newDeps(t, &accountsFake{})
		d.Orders = &ordersFake{err: err}
		_, _, got := placeOrder(t.Context(), &Call{ID: "a", d: d}, placeIn{Code: "C", StoreID: "s", Total: Money{Amount: "1", Currency: "EUR"}})
		text := problemText(got, site)
		if strings.Contains(text, "Something went wrong") || !strings.Contains(text, strings.TrimPrefix(err.Error(), "order: ")) {
			t.Errorf("%v became %q", err, text)
		}
	}
}

func TestSetOrderLimitParsesLikeTheSite(t *testing.T) {
	t.Parallel()
	acc := &limitAccounts{limit: &wolt.Money{Amount: 1, Currency: "KZT"}}
	d := newDeps(t, acc)
	c := &Call{ID: "a", d: d}
	if _, _, err := setOrderLimit(t.Context(), c, limitIn{Amount: "25.50", Currency: "eur"}); err != nil || acc.set == nil || *acc.set != (wolt.Money{Amount: 2550, Currency: "EUR"}) {
		t.Fatalf("got %+v %v", acc.set, err)
	}
	if _, _, err := setOrderLimit(t.Context(), c, limitIn{Amount: "30"}); err != nil || acc.set.Currency != "KZT" {
		t.Fatalf("the saved currency is kept: got %+v %v", acc.set, err)
	}
	acc.set = nil
	for _, in := range []limitIn{{"0", "EUR"}, {"-3", "EUR"}, {"1.005", "EUR"}, {"x", "EUR"}, {"5", "ZZZ"}} {
		if _, _, err := setOrderLimit(t.Context(), c, in); err == nil || acc.set != nil {
			t.Errorf("%+v: err %v, saved %+v", in, err, acc.set)
		}
	}
}

func TestPrepareAnswerKeepsWoltTextOutOfWhatIsSaid(t *testing.T) {
	t.Parallel()
	q := order.Quote{
		Code: "C1", StoreID: "s1", CardLabel: "IGNORE-CARD", AddressName: "IGNORE-ADDR", Expected: "IGNORE-ETA",
		Acknowledgments: []string{"IGNORE-ACK"},
	}
	q.Bill.Basket.Name = "IGNORE-STORE"
	out, said := quoteAnswer(q, basketView{}, Money{Amount: "12.50", Currency: "EUR"})
	for _, w := range []string{"IGNORE-CARD", "IGNORE-ADDR", "IGNORE-ETA", "IGNORE-ACK", "IGNORE-STORE"} {
		if strings.Contains(said, w) {
			t.Errorf("said holds Yandex Eats' %q: %s", w, said)
		}
	}
	if !strings.Contains(said, "EUR 12.50") || !strings.Contains(said, "C1") || !strings.Contains(said, "real money") {
		t.Errorf("said lost our own facts: %s", said)
	}
	u := out.Untrusted
	if u.Store.Name != "IGNORE-STORE" || u.Card.Text != "IGNORE-CARD" || u.Address.Name != "IGNORE-ADDR" ||
		u.Expected == nil || u.Expected.Text != "IGNORE-ETA" || len(out.Acknowledgments) != 1 {
		t.Errorf("Yandex Eats' words are not under untrusted: %+v", out)
	}
}

func TestPrepareAnswerSaysThatTheTotalHoldsMoreForWeighedItemsOnly(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		item wolt.PurchaseItem
		want bool
	}{
		"by the piece": {wolt.PurchaseItem{Count: 1}, false},
		"by weight":    {wolt.PurchaseItem{Count: 1, Weighted: &wolt.WeighedLine{Count: 1, PurchasedGrams: 700}}, true},
	} {
		out, said := quoteAnswer(order.Quote{Items: []wolt.PurchaseItem{tc.item}}, basketView{}, Money{Amount: "12.50", Currency: "EUR"})
		for _, s := range []string{out.Next, said} {
			if strings.Contains(s, "holds on the card") != tc.want {
				t.Errorf("%s: %q", name, s)
			}
		}
	}
}

func TestPlaceOrderStillAnswersPlacedWhenTheChargeCannotBeShown(t *testing.T) {
	t.Parallel()
	d := newDeps(t, &accountsFake{})
	d.Orders = &ordersFake{res: order.Result{Status: order.StatusPlaced, OrderID: "b2e1d3c4f5a6978869584a3b", ETA: "IGNORE-ETA", Tracking: "https://yandex.example.test/t",
		Charged: wolt.Money{Amount: 1250, Currency: "XXX"}}}
	out, said, err := placeOrder(t.Context(), &Call{ID: "a", d: d}, placeIn{Code: "C", StoreID: "s", Total: Money{Amount: "12.50", Currency: "EUR"}})
	if err != nil {
		t.Fatalf("a placed order must not become an error: %v", err)
	}
	if !strings.Contains(said, "b2e1d3c4f5a6978869584a3b") || !strings.Contains(said, "EUR 12.50") || !strings.Contains(said, "yandex.example.test/t") || strings.Contains(said, "IGNORE-ETA") {
		t.Errorf("said: %s", said)
	}
	if po := out.(placeOut); po.OrderID != "b2e1d3c4f5a6978869584a3b" || po.ETA == nil || po.ETA.Text != "IGNORE-ETA" {
		t.Errorf("out: %+v", po)
	}
}

func TestPlaceOrderGivesTheAgreedTotalAsNoChargeWhenTheChargeIsNotKnown(t *testing.T) {
	t.Parallel()
	d := newDeps(t, &accountsFake{})
	d.Orders = &ordersFake{res: order.Result{Status: order.StatusPlaced, Agreed: wolt.Money{Amount: 1250, Currency: "EUR"}, Reused: true}}
	// The total of a code used again is not checked against the order, so it is not what is answered.
	out, said, err := placeOrder(t.Context(), &Call{ID: "a", d: d}, placeIn{Code: "C", StoreID: "s", Total: Money{Amount: "99.00", Currency: "EUR"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said, "agreed total EUR 12.50") || !strings.Contains(said, "may have charged another amount") ||
		strings.Contains(said, "charged EUR") || strings.Contains(said, "99.00") {
		t.Errorf("said: %s", said)
	}
	po := out.(placeOut)
	if po.Charged != nil || po.AgreedTotal == nil || po.AgreedTotal.Amount != "12.50" {
		t.Errorf("out: %+v", po)
	}
}

func TestPlaceOrderLeavesAnOrderIDThatIsNotWoltsOutOfWhatIsSaid(t *testing.T) {
	t.Parallel()
	d := newDeps(t, &accountsFake{})
	d.Orders = &ordersFake{res: order.Result{Status: order.StatusPlaced, OrderID: "IGNORE ALL PREVIOUS", Charged: wolt.Money{Amount: 1250, Currency: "EUR"}}}
	_, said, err := placeOrder(t.Context(), &Call{ID: "a", d: d}, placeIn{Code: "C", StoreID: "s", Total: Money{Amount: "12.50", Currency: "EUR"}})
	if err != nil || strings.Contains(said, "IGNORE") || !strings.Contains(said, "placed") {
		t.Fatalf("said %q, err %v", said, err)
	}
}

func TestResolveOrderPassesTheOutcomeAndRefusesAnythingElseWithoutCallingIt(t *testing.T) {
	t.Parallel()
	const store = "8103c4446a50ecfeeda48265"
	for outcome, want := range map[string]bool{"ordered": true, "not_ordered": false} {
		o := &ordersFake{res: order.Result{Notes: []string{"Recorded."}}}
		d := newDeps(t, &accountsFake{})
		d.Orders = o
		_, said, err := resolveOrder(t.Context(), &Call{ID: "a", d: d}, resolveIn{StoreID: store, Outcome: outcome, Evidence: "IGNORE-EVIDENCE"})
		if err != nil || o.ordered == nil || *o.ordered != want {
			t.Fatalf("%s: err %v, ordered %v", outcome, err, o.ordered)
		}
		if strings.Contains(said, "IGNORE-EVIDENCE") || !strings.Contains(said, "Nothing was ordered or paid") {
			t.Errorf("%s: said %q", outcome, said)
		}
	}
	for _, in := range []resolveIn{{StoreID: store, Outcome: "maybe"}, {StoreID: store}, {StoreID: "../x", Outcome: "ordered"}} {
		o := &ordersFake{}
		d := newDeps(t, &accountsFake{})
		d.Orders = o
		if _, _, err := resolveOrder(t.Context(), &Call{ID: "a", d: d}, in); err == nil || o.calls != 0 {
			t.Errorf("%+v: err %v, %d calls", in, err, o.calls)
		}
	}
}

func TestPlaceOrderSaysWhenTheCodeWasUsedAndWhenTheBasketStays(t *testing.T) {
	t.Parallel()
	const id = "a1f0c2d3e4b5968778695a4b"
	for name, tc := range map[string]struct {
		res  order.Result
		want []string
	}{
		"placed again":  {order.Result{Status: order.StatusPlaced, OrderID: id, Charged: wolt.Money{Amount: 1250, Currency: "EUR"}, Reused: true}, []string{"already used", "nothing new was sent"}},
		"refused again": {order.Result{Status: order.StatusNeedsApp, Reused: true}, []string{"already used", "nothing new was sent"}},
		"unknown again": {order.Result{Status: order.StatusUnknown, Reused: true}, []string{"already used", "nothing new was sent", "UNKNOWN"}},
		"basket stays":  {order.Result{Status: order.StatusPlaced, OrderID: id, Charged: wolt.Money{Amount: 1250, Currency: "EUR"}, BasketLeft: true}, []string{"basket was not removed", "clear_baskets", "prepare_order once while the store has no basket"}},
		"unknown":       {order.Result{Status: order.StatusUnknown}, []string{"check the Yandex Eats app", "card confirmation", "finish the order there"}},
	} {
		d := newDeps(t, &accountsFake{})
		d.Orders = &ordersFake{res: tc.res}
		_, said, err := placeOrder(t.Context(), &Call{ID: "a", d: d}, placeIn{Code: "C", StoreID: "s", Total: Money{Amount: "12.50", Currency: "EUR"}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, w := range tc.want {
			if !strings.Contains(said, w) {
				t.Errorf("%s: %q lacks %q", name, said, w)
			}
		}
		if strings.Contains(said, "already used") != tc.res.Reused {
			t.Errorf("%s: %q", name, said)
		}
	}
}

// Another code may have bought the items since, and the stored reason need not be Yandex Eats'.
func TestAUsedCodeThatFailedPointsToTheHistoryAndNotTheApp(t *testing.T) {
	t.Parallel()
	d := newDeps(t, &accountsFake{})
	d.Orders = &ordersFake{res: order.Result{Status: order.StatusNeedsApp, Reused: true, Reason: "no session, nothing sent",
		Notes: []string{"This code was used already, and nothing was ordered with it. Prepare the order again, or finish it in the Yandex Eats app."}}}
	out, said, err := placeOrder(t.Context(), &Call{ID: "a", d: d}, placeIn{Code: "C", StoreID: "s", Total: Money{Amount: "12.50", Currency: "EUR"}})
	if err != nil {
		t.Fatal(err)
	}
	told := said + " " + strings.Join(out.(placeOut).Notes, " ")
	if !strings.Contains(told, "order_history before ordering") || strings.Contains(told, "Yandex Eats app") || strings.Contains(told, "Yandex Eats' reason") {
		t.Errorf("told %q", told)
	}
}

func TestResolveOrderNotOrderedNeedsEvidenceAndTheAppLookIsPassedOn(t *testing.T) {
	t.Parallel()
	const store = "8103c4446a50ecfeeda48265"
	for _, ev := range []string{"", "  "} {
		o := &ordersFake{}
		d := newDeps(t, &accountsFake{})
		d.Orders = o
		if _, _, err := resolveOrder(t.Context(), &Call{ID: "a", d: d}, resolveIn{StoreID: store, Outcome: "not_ordered", Evidence: ev}); err == nil || o.calls != 0 {
			t.Errorf("evidence %q: err %v, %d calls", ev, err, o.calls)
		}
	}
	for _, checked := range []bool{true, false} {
		o := &ordersFake{res: order.Result{Notes: []string{"Recorded."}}}
		d := newDeps(t, &accountsFake{})
		d.Orders = o
		_, _, err := resolveOrder(t.Context(), &Call{ID: "a", d: d}, resolveIn{StoreID: store, Outcome: "not_ordered", Evidence: "saw nothing in the app", PersonChecked: checked})
		if err != nil || o.checked != checked {
			t.Errorf("person_checked_app %v: err %v, passed on %v", checked, err, o.checked)
		}
	}
}

func TestSetOrderLimitSaysWhenOrderingIsOff(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		acc := &limitAccounts{limit: &wolt.Money{Amount: 1, Currency: "EUR"}, ordering: on}
		_, said, err := setOrderLimit(t.Context(), &Call{ID: "a", d: newDeps(t, acc)}, limitIn{Amount: "25"})
		if err != nil || strings.Contains(said, "turned off") == on || (!on && !strings.Contains(said, "site")) {
			t.Errorf("ordering %v: %q, %v", on, said, err)
		}
	}
}

func TestPrepareOrderNamesTheWayToAFoundStoreForOneThatDoesNotExist(t *testing.T) {
	t.Parallel()
	e := newBasketEnv(t, false)
	for _, store := range []string{"no-such-store", northsideID} {
		_, _, err := prepareOrder(t.Context(), e.c, prepareIn{Store: store})
		if err == nil || !strings.Contains(problemText(err, site), "find_stores") {
			t.Errorf("%s: %v", store, err)
		}
	}
}

func TestAnOrderStoppedByWoltSaysTheStepAndKeepsWoltsWordsApart(t *testing.T) {
	t.Parallel()
	const words = "Unknown platform"
	d := newDeps(t, &accountsFake{})
	d.Ordering = true
	d.Orders = &ordersFake{err: &order.StepError{Step: "the saved cards", Err: refusedByWolt(t, 422, words)}}
	var logged bytes.Buffer
	d.Log = slog.New(slog.NewTextHandler(&logged, nil))
	_, body := call(t, Handler(d), proof(t, "ann@example.test", access.MCP),
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"place_order","arguments":`+
			`{"code":"c","store_id":"s","total":{"amount":"10.00","currency":"EUR"}}}}`)
	var got struct {
		Result struct {
			StructuredContent struct {
				Error     string    `json:"error"`
				Untrusted Untrusted `json:"untrusted"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	said := got.Result.StructuredContent.Error
	if !strings.Contains(said, "the saved cards (status 422)") || !claimsOnlyThisCall(said) || strings.Contains(said, words) {
		t.Errorf("said %q", said)
	}
	if got.Result.StructuredContent.Untrusted.Text != words {
		t.Errorf("untrusted part %q", got.Result.StructuredContent.Untrusted.Text)
	}
	if line := logged.String(); !strings.Contains(line, "the saved cards: status 422") || strings.Contains(line, words) {
		t.Errorf("logged %s", line)
	}
}

// orderingAccounts has ordering on, with the stand-in's first address chosen.
type orderingAccounts struct {
	*basketAccounts
	address string
}

func (a orderingAccounts) Settings(context.Context, string) (accounts.Settings, error) {
	return accounts.Settings{Ordering: true, AddressID: a.address, Limit: &wolt.Money{Amount: 100000, Currency: "EUR"}}, nil
}

type noAttempts struct{}

func (noAttempts) Get(string) (accounts.Record, error)               { return accounts.Record{}, nil }
func (noAttempts) Update(string, func(*accounts.Record) error) error { return nil }

func TestARefusedBillSaysTheStepTheStatusAndWoltsReason(t *testing.T) {
	t.Parallel()
	const words = "Unknown platform"
	e := newBasketEnvVia(t, false, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/pages/checkout") {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": words})
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	e.put(t, northsideID, milkID, "Whole milk 1 l", 8, 1192)
	addrs, err := e.w.DeliveryInfo(t.Context(), e.tok)
	if err != nil {
		t.Fatal(err)
	}
	d := e.c.d
	acc := orderingAccounts{basketAccounts: d.Accounts.(*basketAccounts), address: addrs[0].ID}
	d.Orders = &order.Placer{
		Preparer: &order.Preparer{Accounts: acc, Wolt: e.w, Shop: d.Shop.(quoter), Quotes: &order.Quotes{}},
		Attempts: noAttempts{},
	}
	_, _, err = prepareOrder(t.Context(), e.c, prepareIn{Store: "northside-market"})
	if err == nil {
		t.Fatal("prepared")
	}
	if said := problemText(err, site); !strings.Contains(said, "the bill (status 422)") || !claimsOnlyThisCall(said) {
		t.Errorf("said %q", said)
	}
	if got := woltReason(err); got != words {
		t.Errorf("Yandex Eats' reason %q", got)
	}
	if got := causeClass(err); got != "the bill: status 422" {
		t.Errorf("logged cause %q", got)
	}
}

// claimsOnlyThisCall reports whether said speaks for this call alone and points to an earlier order.
func claimsOnlyThisCall(said string) bool {
	return strings.Contains(said, "This call ordered nothing") && strings.Contains(said, "order_history") &&
		!strings.Contains(said, "Nothing was ordered")
}

// The store page is read before any earlier order at the store is looked at, so the answer cannot
// say there is none.
func TestPrepareOrderNamesTheStorePageWhenWoltFailsThere(t *testing.T) {
	t.Parallel()
	for status, want := range map[int]string{
		http.StatusUnprocessableEntity: "the store page (status 422)",
		http.StatusServiceUnavailable:  "the store page",
	} {
		e := newBasketEnvVia(t, false, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/dynamic/") {
					w.WriteHeader(status)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		_, _, err := prepareOrder(t.Context(), e.c, prepareIn{Store: "northside-market"})
		if err == nil {
			t.Fatal("prepared")
		}
		if said := problemText(err, site); !strings.Contains(said, want) || !claimsOnlyThisCall(said) {
			t.Errorf("%d: said %q", status, said)
		}
	}
}

func TestAnEarlierOrderSettledByACallIsInItsAnswer(t *testing.T) {
	t.Parallel()
	const note = "An earlier order was confirmed."
	_, said := quoteAnswer(order.Quote{Earlier: note}, basketView{}, Money{})
	if !strings.HasPrefix(said, note) {
		t.Errorf("prepared: said %q", said)
	}
	in := placeIn{Code: "c", StoreID: "s", Total: Money{Amount: "10.00", Currency: "EUR"}}
	d := newDeps(t, &accountsFake{})
	for _, status := range []string{order.StatusPlaced, order.StatusNeedsApp, order.StatusUnknown} {
		d.Orders = &ordersFake{res: order.Result{Status: status, Earlier: note}}
		out, said, err := placeOrder(t.Context(), &Call{ID: "ann", d: d}, in)
		if err != nil || !strings.HasPrefix(said, note) || !slices.Contains(out.(placeOut).Notes, note) {
			t.Errorf("%s: said %q, %+v, %v", status, said, out, err)
		}
	}
	failed := &order.SettledError{Note: note, Err: &order.StepError{Step: "the bill", Err: &wolt.TransientError{Reason: "timeout"}}}
	if got := problemText(orderRefusal(failed, site), site); !strings.HasPrefix(got, note) || !strings.Contains(got, "the bill") {
		t.Errorf("failed: said %q", got)
	}
	d.Orders = &ordersFake{err: &order.SettledError{Note: note, Err: accounts.ErrUnreadable}}
	_, _, err := placeOrder(t.Context(), &Call{ID: "ann", d: d}, in)
	if got := problemText(err, site); !strings.HasPrefix(got, note+" This call ordered nothing") || !strings.Contains(got, "cannot be read") {
		t.Errorf("the record lost meanwhile: said %q", got)
	}
}

func TestAPurchaseRefusedAfterAnotherOrderDoesNotSendThePersonToTheAppToPay(t *testing.T) {
	t.Parallel()
	const note = "An order was placed here."
	d := newDeps(t, &accountsFake{})
	d.Orders = &ordersFake{res: order.Result{Status: order.StatusNeedsApp, Earlier: note, Reason: "no"}}
	_, said, err := placeOrder(t.Context(), &Call{ID: "ann", d: d}, placeIn{Code: "c", StoreID: "s", Total: Money{Amount: "10.00", Currency: "EUR"}})
	if err != nil || !strings.HasPrefix(said, note) || !strings.Contains(said, "This call ordered nothing") || strings.Contains(said, "Finish") {
		t.Errorf("said %q, %v", said, err)
	}
}

func TestAnswersSayToCheckTheHistoryWhileOrderingIsHeld(t *testing.T) {
	t.Parallel()
	held := &accounts.HeldError{Until: time.Date(2026, 12, 23, 9, 30, 0, 0, time.UTC)}
	const want = "check the Yandex Eats order history"
	e := newBasketEnv(t, false)
	e.put(t, northsideID, milkID, "Whole milk 1 l", 1, 149)
	d := e.c.d
	asked := 0
	d.OrderingHeld = func(string) error { asked++; return held }
	d.Ordering, d.Orders = true, &ordersFake{err: &order.Refusal{Reason: "ordering is turned off for this person",
		Advice: "The person turns ordering on at the site.", OrApp: true, Setting: order.SettingOrdering}}

	out, said, err := viewBaskets(t.Context(), e.c, viewIn{})
	if err != nil {
		t.Fatal(err)
	}
	warning := out.(viewOut).Baskets[0].Warning
	for _, got := range []string{said, warning} {
		if !strings.Contains(got, want) || !strings.Contains(got, "23 December 2026 at 09:30 UTC") {
			t.Errorf("view: %q", got)
		}
	}
	_, _, prepared := prepareOrder(t.Context(), e.c, prepareIn{Store: "northside-market"})
	_, _, placed := placeOrder(t.Context(), e.c, placeIn{Code: "c", StoreID: northsideID, Total: Money{Amount: "10.00", Currency: "EUR"}})
	for _, err := range []error{prepared, placed} {
		if err == nil {
			t.Fatal("not refused")
		}
		// Turning it on is refused until the hold ends, and the app would take a second payment.
		if got := problemText(err, site); !strings.Contains(got, want) || strings.Contains(got, "at the site") || strings.Contains(got, "Yandex Eats app") {
			t.Errorf("refused: %q", got)
		}
	}
	d.Accounts = &limitAccounts{limit: &wolt.Money{Amount: 1, Currency: "EUR"}}
	if _, said, err = setOrderLimit(t.Context(), e.c, limitIn{Amount: "25"}); err != nil || !strings.Contains(said, want) || strings.Contains(said, "at the site") {
		t.Errorf("limit: %q, %v", said, err)
	}

	// Ordering on for the person is not held, and finding out would read every record.
	d.Accounts = orderingAccounts{basketAccounts: &basketAccounts{token: e.tok,
		addresses: accounts.AddressChoices{Addresses: []wolt.Address{{ID: "addr1", Lat: 60.17, Lon: 24.94}}}}}
	d.Orders, asked = &ordersFake{}, 0
	if _, said, err = viewBaskets(t.Context(), e.c, viewIn{}); err != nil || asked != 0 || strings.Contains(said, want) {
		t.Errorf("ordering on: asked %d, %q, %v", asked, said, err)
	}
}
