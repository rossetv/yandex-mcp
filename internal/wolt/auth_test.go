package wolt

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

var noon = time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)

func authClient(t *testing.T, status int, body string, seen *url.Values) *Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			_ = r.ParseForm()
			if r.Method != http.MethodPost || r.URL.Path != pathToken || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
				t.Errorf("unexpected request %s %s %s", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
			}
			*seen = r.PostForm
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	fixed := func() time.Time { return noon }
	return New(WithBaseURL(HostAuth, s.URL), WithClock(fixed), WithLimiter(NewLimiter(1000, 1000, fixed)))
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRefreshSendsFormAndReadsTokens(t *testing.T) {
	var form url.Values
	c := authClient(t, 200, fixture(t, "auth_refresh.json"), &form)
	got, err := c.Refresh(context.Background(), "old-refresh")
	if err != nil {
		t.Fatal(err)
	}
	if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "old-refresh" {
		t.Fatalf("form %v", form)
	}
	if got.Access != "example-access-token-0123456789" || got.Refresh != "example-refresh-token-9876543210" || !got.ExpiresAt.Equal(noon.Add(1800*time.Second)) {
		t.Fatalf("tokens %+v", got)
	}
}

func TestRefreshKeepsOldRefreshTokenWhenAnswerHasNone(t *testing.T) {
	c := authClient(t, 200, fixture(t, "auth_refresh_same.json"), nil)
	got, err := c.Refresh(context.Background(), "old-refresh")
	if err != nil || got.Refresh != "old-refresh" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestExchangeSignInTokenSendsEmailLoginGrant(t *testing.T) {
	var form url.Values
	c := authClient(t, 200, fixture(t, "auth_refresh.json"), &form)
	if _, err := c.ExchangeSignInToken(context.Background(), "tok"); err != nil {
		t.Fatal(err)
	}
	if form.Get("grant_type") != "email_login" || form.Get("token") != "tok" || form.Get("audience") != "wolt-com" {
		t.Fatalf("form %v", form)
	}
}

func TestRefusalIsSignedOutAndEverythingElseIsTransient(t *testing.T) {
	grant := fixture(t, "auth_invalid_grant.json")
	credentials := fixture(t, "auth_invalid_credentials.json")
	cases := []struct {
		name      string
		status    int
		body      string
		signedOut bool
	}{
		{"400 invalid_grant", 400, grant, true},
		{"401 invalid_grant", 401, grant, true},
		{"400 invalid_token", 400, `{"error":"invalid_token"}`, true},
		{"401 invalid credentials", 401, credentials, true},
		{"400 invalid credentials", 400, credentials, false},
		{"401 other error_code", 401, `{"error_code":1,"msg":"nope"}`, false},
		{"400 other error", 400, `{"error":"invalid_request"}`, false},
		{"401 no json", 401, `<html>nope</html>`, false},
		{"403 firewall", 403, grant, false},
		{"429", 429, grant, false},
		{"500", 500, grant, false},
		{"200 html", 200, `<html></html>`, false},
		{"200 cut off", 200, `{"access_token":"a`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := authClient(t, tc.status, tc.body, nil).Refresh(context.Background(), "secret-refresh-value")
			if err == nil {
				t.Fatal("want error")
			}
			if errors.Is(err, ErrSignedOut) != tc.signedOut {
				t.Fatalf("unexpected classification: %v", err)
			}
			var tr *TransientError
			if !tc.signedOut && !errors.As(err, &tr) {
				t.Fatalf("want transient, got %T", err)
			}
			if strings.Contains(err.Error(), "secret-refresh-value") || strings.Contains(err.Error(), "expired") {
				t.Fatalf("error leaks: %v", err)
			}
		})
	}
}

func TestRefreshTimeoutIsNeverSignedOut(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer s.Close()
	defer close(release)
	c := New(WithBaseURL(HostAuth, s.URL))
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Refresh(ctx, "x")
	if errors.Is(err, ErrSignedOut) || err == nil {
		t.Fatalf("got %v", err)
	}
}

func TestTokenLifetimeIsClamped(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want time.Duration
	}{
		{`{"access_token":"a"}`, 5 * time.Minute},
		{`{"access_token":"a","expires_in":90}`, 5 * time.Minute},
		{`{"access_token":"a","expires_in":9223372036854775807}`, 24 * time.Hour},
		{`{"access_token":"a","expires_in":1800}`, 30 * time.Minute},
	} {
		got, err := authClient(t, 200, tc.in, nil).Refresh(context.Background(), "r")
		if err != nil || !got.ExpiresAt.Equal(noon.Add(tc.want)) {
			t.Errorf("%s: %v %v", tc.in, got.ExpiresAt, err)
		}
	}
}

func TestTokenAnswerOfTheWrongShapeIsNotRetried(t *testing.T) {
	for _, body := range []string{`{"expires_in":5}`, `{"access_token":"a","expires_in":"soon"}`, `[]`} {
		_, err := authClient(t, 200, body, nil).Refresh(context.Background(), "r")
		var tr *TransientError
		if err == nil || errors.As(err, &tr) || errors.Is(err, ErrSignedOut) {
			t.Errorf("%s: %v", body, err)
		}
	}
}

func TestSignInWithoutARefreshTokenFails(t *testing.T) {
	got, err := authClient(t, 200, `{"access_token":"a","expires_in":1800}`, nil).ExchangeSignInToken(context.Background(), "tok")
	if !errors.Is(err, ErrSignedOut) || got != (Tokens{}) {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestRefreshReadsNoTokenAnswerPastTheLimit(t *testing.T) {
	c := authClient(t, 200, `{"access_token":"a","refresh_token":"b","pad":"`+strings.Repeat("x", tokenAnswerLimit)+`"}`, nil)
	if got, err := c.Refresh(context.Background(), "old-refresh"); !isTransient(err) {
		t.Fatalf("%+v %v", got, err)
	}
}
