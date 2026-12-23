package yandex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSessionTokenIsTheCookieHeader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ one, two, want string }{
		{"3:17.5.0:Ab-_|c*=1", "4:de.f", "Session_id=3:17.5.0:Ab-_|c*=1; sessionid2=4:de.f"},
		{" abc\n", "", "Session_id=abc"},
	} {
		if got, err := SessionToken(tc.one, tc.two); err != nil || got != tc.want {
			t.Errorf("%q %q: %q %v", tc.one, tc.two, got, err)
		}
	}
}

func TestSessionTokenRefusesWhatIsNotACookieValueWithoutQuotingIt(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"pa\rsted", "pa\nsted", "pa;sted=1", "pa,sted", "pa sted", `"pasted"`, `pa\sted`, "pastéd", "pasted\x00x",
		strings.Repeat("p", maxCookie+1)} {
		for _, pair := range [][2]string{{bad, ""}, {"fine", bad}} {
			token, err := SessionToken(pair[0], pair[1])
			if err == nil || token != "" || strings.Contains(err.Error(), "pa") && strings.Contains(err.Error(), "sted") {
				t.Errorf("%.20q: token=%.20q err=%v", bad, token, err)
			}
		}
	}
	if _, err := SessionToken("", "fine"); err == nil {
		t.Error("a missing Session_id was accepted")
	}
}

// cookieServer sets cookies naming whoever calls, and records what each call sent.
func cookieServer(sent *[]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		*sent = append(*sent, r.Header.Get("Cookie"))
		who, _, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Cookie"), "Session_id="), ";")
		for _, name := range []string{"PHPSESSID", "_yasc", "yandexuid", "Session_id", "sessionid2"} {
			http.SetCookie(w, &http.Cookie{Name: name, Value: who + "-" + name})
		}
		_, _ = io.WriteString(w, `{}`)
	}
}

func TestOnlyTheTwoVisitCookiesAreKeptAndEachPersonGetsTheirOwn(t *testing.T) {
	t.Parallel()
	var sent []string
	c := testClient(t, cookieServer(&sent))
	call := func(login, token string) string {
		r := layout
		r.Token = token
		if err := c.do(as(login), r, nil); err != nil {
			t.Fatal(err)
		}
		return sent[len(sent)-1]
	}
	call("a", "Session_id=alice")
	if got := call("b", "Session_id=bob"); got != "Session_id=bob" {
		t.Errorf("bob's first call sent %q", got)
	}
	if got := call("a", "Session_id=alice"); got != "Session_id=alice; PHPSESSID=alice-PHPSESSID; _yasc=alice-_yasc" {
		t.Errorf("alice's second call sent %q", got)
	}
	c.Forget("a")
	if got := call("a", "Session_id=alice"); got != "Session_id=alice" {
		t.Errorf("after Forget: %q", got)
	}
	if got := call("b", "Session_id=bob"); !strings.Contains(got, "PHPSESSID=bob-PHPSESSID") {
		t.Errorf("forgetting one dropped another: %q", got)
	}
}

func TestPeopleNotYetKnownByLoginShareNothingYandexCouldTellThemBy(t *testing.T) {
	t.Parallel()
	for name, device := range map[string]func(who string) string{
		"with a device id": func(who string) string { return "device-of-" + who },
		"with none":        func(string) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			cookies, sessions, devices := map[string]string{}, map[string]string{}, map[string]string{}
			reply := cookieServer(new([]string))
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				token, _, _ := strings.Cut(r.Header.Get("Cookie"), ";")
				cookies[r.Header.Get("Cookie")] = token
				sessions[r.Header.Get("X-Client-Session")] = token
				devices[r.Header.Get("X-Device-Id")] = token
				reply(w, r)
			})
			var wg sync.WaitGroup
			for _, who := range []string{"alice", "bob"} {
				wg.Go(func() {
					call := layout
					call.Token = "Session_id=" + who
					for range 3 {
						if err := c.do(WithIdentity(context.Background(), Identity{DeviceID: device(who)}), call, nil); err != nil {
							t.Error(err)
						}
					}
				})
			}
			wg.Wait()
			for sent, token := range cookies {
				if sent != token {
					t.Errorf("sent %q", sent)
				}
			}
			// Six calls, each with a client session of its own; a device id given is one a person.
			if want := map[bool]int{true: 2, false: 6}[device("alice") != ""]; len(sessions) != 6 || len(devices) != want {
				t.Errorf("%d client sessions, %d device ids", len(sessions), len(devices))
			}
			if len(c.logins) != 0 {
				t.Errorf("%d records kept", len(c.logins))
			}
		})
	}
}

func TestCallsWithNoLoginShareOnePace(t *testing.T) {
	t.Parallel()
	c := testClient(t, answer(200, `{}`), WithPace(0.001, 1))
	if err := c.do(WithIdentity(context.Background(), Identity{DeviceID: "one"}), layout, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(WithIdentity(context.Background(), Identity{DeviceID: "two"}), 20*time.Millisecond)
	defer cancel()
	if err := c.do(ctx, layout, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the second did not wait: %v", err)
	}
}

func TestForgetDuringACallLeavesNothing(t *testing.T) {
	t.Parallel()
	full := request{Method: http.MethodPost, Path: pathFullCarts, Token: layout.Token}
	for name, status := range map[string]int{"answered": 200, "sent again": 409} {
		var c *Client
		c = testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			if status != 200 || name == "answered" {
				c.Forget("a")
			}
			http.SetCookie(w, &http.Cookie{Name: "_yasc", Value: "v"})
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{}`)
			status = 200
		})
		if err := c.do(as("a"), full, nil); err != nil || len(c.logins) != 0 {
			t.Errorf("%s: err=%v kept=%d", name, err, len(c.logins))
		}
	}
}

func TestACookieThatHasExpiredIsDropped(t *testing.T) {
	t.Parallel()
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	var sent []string
	expires := now.Add(time.Hour)
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Cookie"))
		http.SetCookie(w, &http.Cookie{Name: "_yasc", Value: "v", Expires: expires})
		_, _ = io.WriteString(w, `{}`)
	}, WithClock(func() time.Time { return now }))
	for range 3 {
		if err := c.do(as("a"), layout, nil); err != nil {
			t.Fatal(err)
		}
		expires = now.Add(-time.Hour)
	}
	if sent[1] != layout.Token+"; _yasc=v" || sent[2] != layout.Token {
		t.Fatalf("sent %q", sent)
	}
}

func TestACookieYandexTakesBackIsDropped(t *testing.T) {
	t.Parallel()
	var sent []string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header.Get("Cookie"))
		age := 0
		if len(sent) == 2 {
			age = -1
		}
		http.SetCookie(w, &http.Cookie{Name: "_yasc", Value: "v", MaxAge: age})
		_, _ = io.WriteString(w, `{}`)
	})
	for range 3 {
		if err := c.do(as("a"), layout, nil); err != nil {
			t.Fatal(err)
		}
	}
	if sent[1] != layout.Token+"; _yasc=v" || sent[2] != layout.Token {
		t.Fatalf("sent %q", sent)
	}
}

func TestPrintingWhatHoldsACookieDoesNotShowIt(t *testing.T) {
	t.Parallel()
	var sent []string
	c := testClient(t, cookieServer(&sent))
	r := layout
	r.Token = "Session_id=hidden-value"
	if err := c.do(as("a"), r, nil); err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{r, &r, c, *c.logins["a"], c.logins["a"], c.logins} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
			if s := fmt.Sprintf(verb, v); strings.Contains(s, "hidden-value") {
				t.Errorf("%s of %T shows the cookie", verb, v)
			}
		}
	}
}

func TestForgetBetweenTwoRequestsOfOneOperationLeavesNothing(t *testing.T) {
	t.Parallel()
	at := Point{Lat: 51.1283, Lon: 71.4305}
	const slug = "made_up_place"
	for name, tc := range map[string]struct {
		requests int
		run      func(*Client) error
	}{
		"list the baskets": {2, func(c *Client) error {
			_, err := c.Carts(as("a"), layout.Token, at)
			return err
		}},
		"empty a basket": {2, func(c *Client) error {
			return c.EmptyCart(as("a"), layout.Token, at, slug)
		}},
		"search a store": {2, func(c *Client) error {
			_, _, err := c.SearchStore(as("a"), layout.Token, slug, "tea", at)
			return err
		}},
		"learn a store's kind": {2, func(c *Client) error {
			_, err := c.StoreKind(as("a"), layout.Token, slug, at)
			return err
		}},
		"read items": {2, func(c *Client) error {
			_, err := c.ItemsByID(as("a"), layout.Token, slug, []string{"1"}, at)
			return err
		}},
	} {
		var c *Client
		requests := 0
		c = testClient(t, func(w http.ResponseWriter, r *http.Request) {
			if requests++; requests == 1 {
				c.Forget("a")
			}
			http.SetCookie(w, &http.Cookie{Name: "_yasc", Value: "v"})
			switch r.URL.Path {
			case pathMultiCarts:
				_, _ = io.WriteString(w, `{"carts":[{"cart_id":"1","place_slug":"made_up_place","place_business":"shop",`+
					`"items_cost_decimal":"1","country":{"currency":{"code":"KZT"}}}]}`)
			case pathFullCarts:
				_, _ = io.WriteString(w, `{"cart":{}}`)
			case pathShopSearch:
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"code":"place_not_found"}`)
			case menuPrefix + slug:
				_, _ = io.WriteString(w, `{"payload":{"categories":[]}}`)
			}
		})
		if err := tc.run(c); err != nil || requests != tc.requests || len(c.logins) != 0 {
			t.Errorf("%s: err=%v requests=%d kept=%d", name, err, requests, len(c.logins))
		}
	}
}
