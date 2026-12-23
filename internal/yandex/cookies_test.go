package yandex

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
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

func TestPeopleNotYetKnownByLoginDoNotShareCookies(t *testing.T) {
	t.Parallel()
	var sent []string
	c := testClient(t, cookieServer(&sent))
	for _, device := range []string{"one", "two"} {
		if err := c.do(WithIdentity(context.Background(), Identity{DeviceID: device}), layout, nil); err != nil {
			t.Fatal(err)
		}
	}
	if sent[1] != layout.Token {
		t.Fatalf("second person sent %q", sent[1])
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
