package devyandex

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
)

// visitor is one browser talking to a Server.
type visitor struct {
	t       *testing.T
	url     string
	client  *http.Client
	session string // Session_id cookie; none when empty
}

func start(t *testing.T) (*Server, visitor) {
	t.Helper()
	s := New()
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, visitor{t: t, url: ts.URL, client: &http.Client{Jar: jar}, session: SessionA}
}

// newBrowser is the same visitor with no cookies kept from before.
func (v visitor) newBrowser() visitor {
	v.t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		v.t.Fatal(err)
	}
	v.client = &http.Client{Jar: jar}
	return v
}

func (v visitor) as(session string) visitor {
	v.session = session
	return v
}

func (v visitor) send(method, path, contentType, body string) (int, []byte, []*http.Cookie) {
	v.t.Helper()
	req, err := http.NewRequest(method, v.url+path, strings.NewReader(body))
	if err != nil {
		v.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if v.session != "" {
		req.AddCookie(&http.Cookie{Name: "Session_id", Value: v.session})
	}
	res, err := v.client.Do(req)
	if err != nil {
		v.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		v.t.Fatal(err)
	}
	return res.StatusCode, out, res.Cookies()
}

// call sends a JSON body and decodes the answer into into, when there is one.
func (v visitor) call(method, path, body string, into any) int {
	v.t.Helper()
	contentType := ""
	if body != "" {
		contentType = "application/json;charset=UTF-8"
	}
	status, out, _ := v.send(method, path, contentType, body)
	if into != nil && len(out) > 0 {
		if err := json.Unmarshal(out, into); err != nil {
			v.t.Fatalf("%s %s: %v in %s", method, path, err, out)
		}
	}
	return status
}

type launched struct {
	Profile *struct {
		UID string `json:"passport_uid"`
	} `json:"profile"`
}

type addressList []struct {
	ID     string `json:"id"`
	UserID string `json:"user_id"`
}

func (v visitor) whoAmI() (uid string, addresses addressList) {
	v.t.Helper()
	var l launched
	if got := v.call("POST", "/eats/v1/launch/v2/native", "{}", &l); got != 200 {
		v.t.Fatalf("launch = %d", got)
	}
	if l.Profile == nil {
		var out struct {
			Code string `json:"code"`
		}
		if got := v.call("GET", "/api/v3/user/addresses", "", &out); got != http.StatusUnauthorized || out.Code != "USER_UNAUTHORIZED" { //nolint:misspell // wire text
			v.t.Fatalf("addresses signed out = %d %q", got, out.Code)
		}
		return "", nil
	}
	if got := v.call("GET", "/api/v3/user/addresses", "", &addresses); got != 200 {
		v.t.Fatalf("addresses = %d", got)
	}
	return l.Profile.UID, addresses
}

func TestEachSessionCookieSignsInItsOwnPerson(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	a, atA := v.whoAmI()
	b, atB := v.as(SessionB).whoAmI()
	if a != UserA || b != UserB || len(atA) == 0 || len(atB) == 0 {
		t.Fatalf("logins %q and %q with %d and %d addresses", a, b, len(atA), len(atB))
	}
	for _, x := range atA {
		for _, y := range atB {
			if x.ID == y.ID || x.UserID != UserA || y.UserID != UserB {
				t.Errorf("addresses mixed: %+v and %+v", x, y)
			}
		}
	}
}

func TestAWrongCookieIsRefusedAndAnAgedOrMissingOneIsAnonymous(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	if got := v.as("nobody").call("GET", "/api/v3/user/addresses", "", nil); got != http.StatusUnauthorized {
		t.Errorf("wrong cookie = %d", got)
	}
	s.AgeOut(SessionA)
	for _, session := range []string{SessionA, ""} {
		if uid, addresses := v.as(session).whoAmI(); uid != "" || len(addresses) != 0 {
			t.Errorf("cookie %q: login %q, %d addresses", session, uid, len(addresses))
		}
	}
}

func TestTheVisitCookiesAreSetAsYandexSetsThem(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	_, _, cookies := v.send("GET", "/api/v3/user/addresses", "", "") // any route will do
	names := map[string]bool{}
	for _, c := range cookies {
		names[c.Name] = true
	}
	if !names["PHPSESSID"] || !names["_yasc"] {
		t.Errorf("cookies set: %v", names)
	}
}

func TestABodyWithoutTheJSONContentTypeIsRefused(t *testing.T) {
	t.Parallel()
	_, v := start(t)
	for _, contentType := range []string{"", "text/plain"} {
		if got, _, _ := v.send("POST", "/eats/v1/launch/v2/native", contentType, "{}"); got != http.StatusBadRequest {
			t.Errorf("content type %q = %d", contentType, got)
		}
	}
}

func TestAnUnplannedCallAnswers404AndIsRecorded(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	for _, c := range [][2]string{{"POST", "/api/v1/orders/nothing"}, {"PATCH", "/api/v1/cart/7"}} {
		if got := v.call(c[0], c[1]+"?x=1", `{"a":1}`, nil); got != http.StatusNotFound {
			t.Errorf("%s %s = %d", c[0], c[1], got)
		}
		if s.Count(c[0], c[1]) != 1 {
			t.Errorf("%s %s not counted", c[0], c[1])
		}
	}
	calls := s.Calls()
	if len(calls) != 2 || calls[0].Query != "x=1" || string(calls[0].Body) != `{"a":1}` || calls[0].Header.Get("Content-Type") == "" {
		t.Errorf("recorded %+v", calls)
	}
}

func TestFailNextAnswersOneCallWithTheStatus(t *testing.T) {
	t.Parallel()
	s, v := start(t)
	s.FailNext("/eats/v1/cart/v2/full-carts", http.StatusConflict)
	first := v.call("POST", "/eats/v1/cart/v2/full-carts?placeSlug=green_crate", "{}", nil)
	second := v.call("POST", "/eats/v1/cart/v2/full-carts?placeSlug=green_crate", "{}", nil)
	if first != http.StatusConflict || second != http.StatusOK {
		t.Errorf("answers %d then %d", first, second)
	}
}
