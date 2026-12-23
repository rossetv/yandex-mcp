package wire

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
)

// placeOne fills ann's basket and orders it through the tools, leaving the order waiting for the bank.
func placeOne(t *testing.T, r *identityRig) map[string]any {
	t.Helper()
	ann := identityAnn()
	r.link(t, ann)
	r.call(t, ann, "set_order_limit", `{"amount":"100000","currency":"KZT"}`)
	if err := r.app.Store.Update(r.account(ann), func(rec *accounts.Record) error { rec.Settings.Ordering = true; return nil }); err != nil {
		t.Fatal(err)
	}
	const shop = `"store":"green_crate"`
	r.call(t, ann, "search_items", `{`+shop+`,"searches":["milk"]}`)
	r.call(t, ann, "update_basket", `{`+shop+`,"lines":[{"item_id":"00000000-0000-4000-8000-000000005001","quantity":10}]}`)
	quote := r.call(t, ann, "prepare_order", `{`+shop+`}`)
	total, err := json.Marshal(quote["total"])
	if err != nil {
		t.Fatal(err)
	}
	placed := r.call(t, ann, "place_order", fmt.Sprintf(`{"code":%q,%s,"total":%s}`, quote["code"], shop, total))
	if placed["status"] != "waiting_for_bank" {
		t.Fatalf("placed: %v", placed)
	}
	return placed
}

// eventually gives the first answer of check_payment that done takes.
func eventually(t *testing.T, r *identityRig, done func(map[string]any) bool) map[string]any {
	t.Helper()
	var got map[string]any
	for start := time.Now(); time.Since(start) < 40*time.Second; time.Sleep(100 * time.Millisecond) {
		if got = r.call(t, identityAnn(), "check_payment", `{}`); done(got) {
			return got
		}
	}
	t.Fatalf("still %v", got)
	return nil
}

func settled(answer map[string]any) bool { return answer["status"] != "waiting_for_bank" }

// sent counts the orders and the cancels that reached the made-up Yandex.
func sent(r *identityRig) (orders, cancels int) {
	for _, c := range r.yandex.Calls() {
		switch {
		case c.Method == http.MethodPost && c.Path == "/api/v1/orders":
			orders++
		case c.Method == http.MethodPost && strings.HasSuffix(c.Path, "/cancel"):
			cancels++
		}
	}
	return orders, cancels
}

func rigWith(t *testing.T, script devyandex.Script) *identityRig {
	t.Helper()
	fake := devyandex.New()
	fake.SetPayment(devyandex.Payment{Script: script})
	return startRig(t, testConfig(t, true), fake, io.Discard)
}

func TestABankWaitThatIsApprovedEndsPlaced(t *testing.T) {
	t.Parallel()
	r := rigWith(t, devyandex.BankApproval)
	placeOne(t, r)
	got := eventually(t, r, settled)
	if orders, cancels := sent(r); got["status"] != "placed" || orders != 1 || cancels != 0 {
		t.Errorf("%d orders, %d cancels: %v", orders, cancels, got)
	}
}

func TestADeclinedPaymentIsGivenUpOnceAndSaidNotOrdered(t *testing.T) {
	t.Parallel()
	r := rigWith(t, devyandex.ErrorHeld)
	placeOne(t, r)
	got := eventually(t, r, settled)
	if orders, cancels := sent(r); got["status"] != "not_ordered" || orders != 1 || cancels != 1 {
		t.Errorf("%d orders, %d cancels: %v", orders, cancels, got)
	}
}

func TestAPaymentNobodyApprovesGivesTheBanksLinkAsAFallbackThenIsGivenUp(t *testing.T) {
	t.Parallel()
	var logged lockedLog
	fake := devyandex.New()
	fake.SetPayment(devyandex.Payment{Script: devyandex.NeverApproved})
	r := startRig(t, testConfig(t, true), fake, &logged)
	placeOne(t, r)
	waiting := eventually(t, r, func(a map[string]any) bool { return a["verification_link"] != nil })
	link, _ := waiting["verification_link"].(string)
	notes := fmt.Sprint(waiting["notes"])
	if waiting["status"] != "waiting_for_bank" || !strings.Contains(notes, "banking app") ||
		!strings.Contains(notes, "If no prompt has come after about a minute, offer the verification link") {
		t.Errorf("%v", waiting)
	}
	r.ahead.Add(int64(16 * time.Minute))
	got := eventually(t, r, settled)
	if orders, cancels := sent(r); got["status"] != "not_ordered" || orders != 1 || cancels != 1 || got["verification_link"] != nil {
		t.Errorf("%d orders, %d cancels: %v", orders, cancels, got)
	}
	if line := logged.String(); !strings.Contains(line, "tool=check_payment") || strings.Contains(line, link) {
		t.Errorf("the log holds the bank's link %q: %s", link, line)
	}
}

func TestAWaitCutByARestartIsStillSettledWithOrderingSwitchedOff(t *testing.T) {
	t.Parallel()
	fake := devyandex.New()
	fake.SetPayment(devyandex.Payment{Script: devyandex.Cancelled})
	cfg := testConfig(t, true)
	first := startRig(t, cfg, fake, io.Discard)
	placeOne(t, first)
	first.close(t)
	id := first.account(identityAnn())
	if rec := first.record(t, identityAnn()); rec.Attempts[0].State != accounts.AttemptWaiting {
		t.Fatalf("the order was settled before the restart: %+v", rec.Attempts)
	}
	cfg.Ordering = false
	second := startRig(t, cfg, fake, io.Discard)
	var state accounts.AttemptState
	for start := time.Now(); time.Since(start) < 20*time.Second && state != accounts.AttemptFailed; time.Sleep(50 * time.Millisecond) {
		rec, err := second.app.Store.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		state = rec.Attempts[0].State
	}
	if orders, _ := sent(second); state != accounts.AttemptFailed || orders != 1 {
		t.Errorf("%d orders, state %s", orders, state)
	}
}

type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
