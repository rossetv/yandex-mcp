package yandex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testHost = "yandex.example.com"

func testClient(t *testing.T, h http.HandlerFunc, opts ...ClientOption) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return New(testHost, append([]ClientOption{WithBaseURL(srv.URL), WithPace(1000, 1000)}, opts...)...)
}

func answer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// do is an operation of one request. It is here only, so that the client's own operations take their
// sender once.
func (c *Client) do(ctx context.Context, r request, out any) error { return c.operation(ctx)(r, out) }

// as is a context of the person with that login key.
func as(login string) context.Context {
	return WithIdentity(context.Background(), Identity{LoginKey: login, DeviceID: "device-of-" + login})
}

var layout = request{Method: http.MethodPost, Path: "/eats/v1/layout-constructor/v1/layout", Token: "Session_id=made-up-value", Body: struct{}{}}

type answerA struct{ A int }

func TestACallSendsWhatTheSitesOwnAppSends(t *testing.T) {
	t.Parallel()
	var got []http.Header
	at := time.Date(2030, 1, 2, 12, 30, 0, 0, time.UTC)
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Clone())
		_, _ = io.WriteString(w, `{"A":7}`)
	}, WithLanguage("ru"), WithAppVersion("9.9.9"), WithClock(func() time.Time { return at }))
	device := NewDeviceID()
	ctx := WithIdentity(context.Background(), Identity{UserAgent: "Mozilla/5.0 (made up)", Platform: `"Linux"`, DeviceID: device})

	post := layout
	post.At = &Point{Lat: 51.1283, Lon: 71.4305}
	var out answerA
	if err := c.do(ctx, post, &out); err != nil || out.A != 7 {
		t.Fatalf("out=%v err=%v", out, err)
	}
	if err := c.do(ctx, request{Method: http.MethodGet, Path: "/api/v3/user/addresses", Token: layout.Token}, nil); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"Accept": "application/json, text/plain, */*", "Content-Type": "application/json;charset=UTF-8", "Accept-Language": "ru",
		"User-Agent": "Mozilla/5.0 (made up)", "Sec-Ch-Ua-Platform": `"Linux"`, "Origin": "https://" + testHost,
		"Referer": "https://" + testHost + "/", "Sec-Fetch-Dest": "empty", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Site": "same-origin",
		"X-Platform": "desktop_web", "X-App-Version": "9.9.9", "X-Requested-With": "XMLHttpRequest", "X-Device-Id": device,
		"X-Taxi": "Mozilla/5.0 (made up) platform=eats_desktop_web", "X-Retpath-Y": "https://" + testHost + "/",
		"X-Ya-Client-Time": "2030-01-02T12:30:00.000Z", "X-Ya-Coordinates": "latitude=51.1283,longitude=71.4305",
		"Cookie": "Session_id=made-up-value", "X-Ya-User-Location": "",
	}
	for name, value := range want {
		if got[0].Get(name) != value {
			t.Errorf("%s = %q, want %q", name, got[0].Get(name), value)
		}
	}
	if s := got[0].Get("X-Client-Session"); !idShape.MatchString(s) || s == device {
		t.Errorf("client session = %q", s)
	}
	// A read with no body and no point.
	for _, name := range []string{"Origin", "Content-Type", "X-Ya-Coordinates", "X-Ya-User-Location"} {
		if v := got[1].Get(name); v != "" {
			t.Errorf("a read sends %s = %q", name, v)
		}
	}
}

func TestACallWithNoBrowserGoesOutAsTheStandardOne(t *testing.T) {
	t.Parallel()
	var agent, device string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		agent, device = r.UserAgent(), r.Header.Get("X-Device-Id")
		_, _ = io.WriteString(w, `{}`)
	})
	if err := c.do(context.Background(), layout, nil); err != nil {
		t.Fatal(err)
	}
	if agent != Standard().UserAgent || !idShape.MatchString(device) {
		t.Fatalf("agent=%q device=%q", agent, device)
	}
}

func TestARedirectIsNeverFollowed(t *testing.T) {
	t.Parallel()
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL+"/x", status) })
		var te *TransientError
		if err := c.do(context.Background(), layout, nil); !errors.As(err, &te) {
			t.Errorf("%d: %v", status, err)
		}
	}
	if elsewhere.Load() != 0 {
		t.Fatal("the other address was called")
	}
}

func TestAClientOfSomethingThatIsNotAHostSendsNothing(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"", "yandex.example.com/path", "user@yandex.example.com", "yandex.example.com:81", "localhost"} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
		t.Cleanup(srv.Close)
		if err := New(host, WithBaseURL(srv.URL)).do(context.Background(), layout, nil); err == nil || hits.Load() != 0 {
			t.Errorf("%q: err=%v hits=%d", host, err, hits.Load())
		}
	}
}

func TestOnlyTwoLargeAnswersAreReadAtOnce(t *testing.T) {
	t.Parallel()
	c := testClient(t, answer(200, `{}`))
	c.large <- struct{}{}
	c.large <- struct{}{}
	if err := c.do(context.Background(), layout, nil); err != nil {
		t.Fatalf("a small answer waited: %v", err)
	}
	large := layout
	large.Large = true
	done := make(chan error)
	go func() { done <- c.do(context.Background(), large, nil) }()
	select {
	case err := <-done:
		t.Fatalf("a third large answer was read: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	<-c.large
	if err := <-done; err != nil || len(c.large) != 1 {
		t.Fatalf("err=%v held=%d", err, len(c.large))
	}
}

func TestEachPersonHasTheirOwnPace(t *testing.T) {
	t.Parallel()
	c := testClient(t, answer(200, `{}`), WithPace(0.001, 1))
	if err := c.do(as("a"), layout, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(as("a"), 50*time.Millisecond)
	defer cancel()
	if err := c.do(ctx, layout, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a second call did not wait: %v", err)
	}
	other, cancelOther := context.WithTimeout(as("b"), 5*time.Second)
	defer cancelOther()
	if err := c.do(other, layout, nil); err != nil {
		t.Fatalf("another person waited: %v", err)
	}
}

func TestAnAnswerOverTheLimitIsRefused(t *testing.T) {
	t.Parallel()
	c := testClient(t, answer(200, `{"A":7}`+strings.Repeat(" ", answerLimit)))
	var te *TransientError
	if err := c.do(context.Background(), layout, &answerA{}); !errors.As(err, &te) {
		t.Fatalf("err=%v", err)
	}
}
