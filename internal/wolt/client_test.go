package wolt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func testClient(t *testing.T, h http.HandlerFunc, opts ...Option) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	all := []Option{WithLimiter(NewLimiter(1000, 1000, time.Now))}
	for _, h := range []Host{HostRestaurant, HostConsumer, HostAuth, HostPayment} {
		all = append(all, WithBaseURL(h, srv.URL))
	}
	return New(append(all, opts...)...)
}

func get(c *Client) error {
	var out struct{ A int }
	return c.Do(context.Background(), Request{
		Method: "GET", Host: HostRestaurant, Path: "/v2/delivery/info",
		Query: url.Values{"lat": {"12.34567"}}, Token: "secret-token-value",
	}, &out)
}

func TestDoSendsTokenAndDecodes(t *testing.T) {
	var auth, lang, platform string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		auth, lang = r.Header.Get("Authorization"), r.Header.Get("Accept-Language")
		platform = r.Header.Get("Platform")
		_, _ = w.Write([]byte(`{"A":7}`))
	}, WithLanguage("fi"))
	var out struct{ A int }
	err := c.Do(context.Background(), Request{Method: "GET", Host: HostRestaurant, Path: "/v2/delivery/info", Token: "tok"}, &out)
	if err != nil || out.A != 7 || auth != "Bearer tok" || lang != "fi" || platform != "Web" {
		t.Fatalf("err=%v out=%v auth=%q lang=%q platform=%q", err, out, auth, lang, platform)
	}
}

func TestDoErrors(t *testing.T) {
	cases := []struct {
		name    string
		handler http.HandlerFunc
		check   func(error) bool
	}{
		{"401", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }, func(e error) bool { return errors.Is(e, ErrUnauthorized) }},
		{"500", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502) }, isTransient},
		{"403 firewall", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) }, isTransient},
		{"html body", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>blocked</html>")) }, isTransient},
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://elsewhere.test/x", http.StatusFound)
		}, isTransient},
		{"404", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404) }, func(e error) bool { var s *StatusError; return errors.As(e, &s) }},
		{"too large", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"A":"` + strings.Repeat("x", answerLimit) + `"}`))
		}, isTransient},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := get(testClient(t, tc.handler))
			if err == nil || !tc.check(err) {
				t.Fatalf("unexpected error %v", err)
			}
			for _, bad := range []string{"secret-token-value", "12.34567", "http", "blocked", "elsewhere"} {
				if strings.Contains(err.Error(), bad) {
					t.Fatalf("error leaks %q: %v", bad, err)
				}
			}
		})
	}
}

func isTransient(e error) bool { var t *TransientError; return errors.As(e, &t) }

func TestDoConnectionErrorHoldsNoURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	c := New(WithBaseURL(HostRestaurant, base), WithLimiter(NewLimiter(100, 100, time.Now)))
	err := get(c)
	if !isTransient(err) || strings.Contains(err.Error(), "12.34567") || strings.Contains(err.Error(), "http://") {
		t.Fatalf("got %v", err)
	}
}

func TestDoRefusesOutsideAllowlist(t *testing.T) {
	hit := false
	c := testClient(t, func(http.ResponseWriter, *http.Request) { hit = true })
	err := c.Do(context.Background(), Request{Method: "POST", Host: HostRestaurant, Path: "/v2/purchases"}, nil)
	var refused *RefusedError
	if !errors.As(err, &refused) || hit {
		t.Fatalf("err=%v hit=%v", err, hit)
	}
	err = testClient(t, func(http.ResponseWriter, *http.Request) { hit = true }, WithOrdering()).
		Do(context.Background(), Request{Method: "POST", Host: HostRestaurant, Path: "/v2/purchases"}, nil)
	if err != nil || !hit {
		t.Fatalf("ordering client should send: %v", err)
	}
}

func TestDoDecodeFailures(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		transient bool
	}{
		{"truncated body is transient", `{"A":`, true},
		{"wrong type is definite", `{"A":"seven"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := get(testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			if err == nil || isTransient(err) != tc.transient {
				t.Fatalf("transient=%v, got %v", tc.transient, err)
			}
		})
	}
}

func TestStatusErrorKeepsWoltsWordsButDoesNotPrintThem(t *testing.T) {
	err := get(testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(422)
		_, _ = w.Write([]byte(`{"pad":"` + strings.Repeat("x", 9000) + `","message":"Card declined"}`))
	}))
	var se *StatusError
	if !errors.As(err, &se) || se.Words() != "Card declined" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "declined") {
		t.Fatalf("Error leaks the body: %v", err)
	}
}

func TestErrorsNameTheirCauseInFixedWords(t *testing.T) {
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	slow := testClient(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	slow.http.Timeout = 50 * time.Millisecond
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	refresh := func(status int, body string) error {
		_, err := authClient(t, status, body, nil).Refresh(context.Background(), "r")
		return err
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{get(testClient(t, answer(503, "secret"))), "wolt answered 503"},
		{get(testClient(t, answer(302, ""))), "wolt answered 302"},
		{get(slow), "wolt timed out"},
		{get(New(WithBaseURL(HostRestaurant, gone.URL))), "network error reaching wolt"},
		{get(testClient(t, answer(200, "<html>secret"))), "wolt's answer was not JSON"},
		{get(testClient(t, answer(200, `{"A":"secret"}`))), "wolt's answer has the wrong shape"},
		{refresh(500, "secret"), "wolt answered 500"},
		{refresh(200, "<html>"), "wolt's answer was not JSON"},
		{refresh(200, `[]`), "wolt's answer has the wrong shape"},
	} {
		var c interface{ Cause() string }
		if !errors.As(tc.err, &c) || c.Cause() != tc.want {
			t.Errorf("want %q, got %v", tc.want, tc.err)
		}
	}
}

func TestStatusErrorReadsAValidationErrorsDetailButNotWhatWasSent(t *testing.T) {
	for body, want := range map[string]string{
		`{"detail":[{"loc":["body","country"],"msg":"Input should be 'FIN'","input":"secret"},{"loc":["body","items",0],"msg":"Field required"}]}`: "country: Input should be 'FIN'; items.0: Field required",
		`{"details":"platform is not an allowed value"}`: "platform is not an allowed value",
		`{"detail":[{"input":"secret"}]}`:                "",
		`{"type":"about:blank","title":"Validation error","status":422,"detail":"Validation error: 1 validation error for RegattaEligibilityOptions\nplatform\n  none is not an allowed value (type=type_error.none.not_allowed)"}`: "Validation error: 1 validation error for RegattaEligibilityOptions platform   none is not an allowed value (type=type_error.none.not_allowed)",
		`{"title":"Validation error","detail":"platform is missing"}`: "Validation error: platform is missing",
	} {
		err := get(testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(422)
			_, _ = w.Write([]byte(body))
		}))
		var se *StatusError
		if !errors.As(err, &se) || se.Words() != want {
			t.Errorf("%s: words = %q", body, se.Words())
		}
	}
}

type endlessBody struct{ read, size int }

func (b *endlessBody) Read(p []byte) (int, error) {
	n := min(len(p), b.size-b.read)
	b.read += n
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

func (b *endlessBody) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(b)}, nil
}

func TestDoStopsReadingJustPastTheAnswerLimit(t *testing.T) {
	body := &endlessBody{size: 2 * answerLimit}
	c := testClient(t, nil)
	c.http.Transport = body
	if err := get(c); err == nil || body.read > answerLimit+1 {
		t.Fatalf("err=%v read=%d", err, body.read)
	}
}

func TestDoRefusesAnAnswerOverTheLimitThatStartsAsOne(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"A":7}` + strings.Repeat(" ", answerLimit)))
	})
	if err := get(c); !isTransient(err) {
		t.Fatalf("err=%v", err)
	}
}
