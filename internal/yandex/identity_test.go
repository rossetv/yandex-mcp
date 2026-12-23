package yandex

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

var idShape = regexp.MustCompile(`^[a-z0-9]{8}-[a-z0-9]{11}-[a-z0-9]{11}-[a-z0-9]{10}$`)

func TestDeviceIDsHaveTheSitesShapeAndDiffer(t *testing.T) {
	t.Parallel()
	a, b := NewDeviceID(), NewDeviceID()
	if !idShape.MatchString(a) || !idShape.MatchString(b) || a == b {
		t.Fatalf("%q %q", a, b)
	}
}

func TestTheClientSessionEndsAfterAnIdleHourOrSixHours(t *testing.T) {
	t.Parallel()
	now := time.Date(2030, 1, 2, 6, 0, 0, 0, time.UTC)
	var session string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		session = r.Header.Get("X-Client-Session")
		_, _ = io.WriteString(w, `{}`)
	}, WithClock(func() time.Time { return now }))
	after := func(d time.Duration) string {
		now = now.Add(d)
		if err := c.do(as("a"), layout, nil); err != nil {
			t.Fatal(err)
		}
		return session
	}
	first := after(0)
	for range 6 { // used every 59 minutes, up to 5h54
		if after(59*time.Minute) != first {
			t.Fatal("a session in use was renewed")
		}
	}
	second := after(6 * time.Minute)
	if second == first {
		t.Fatal("a session of six hours went on")
	}
	if after(time.Hour) == second {
		t.Fatal("a session idle for an hour went on")
	}
}

func TestAPictureRequestCarriesTheBrowserAndNoCookie(t *testing.T) {
	t.Parallel()
	c := New(testHost)
	h := http.Header{}
	c.SetBrowserHeaders(WithIdentity(context.Background(), Identity{UserAgent: "Mozilla/5.0 (made up)"}), h)
	if h.Get("User-Agent") != "Mozilla/5.0 (made up)" || h.Get("Referer") != "https://"+testHost+"/" ||
		h.Get("Sec-Fetch-Dest") != "image" || !strings.HasPrefix(h.Get("Accept"), "image/webp,") || strings.Contains(h.Get("Accept"), "avif") || h.Get("Cookie") != "" || h.Get("X-Device-Id") != "" {
		t.Fatalf("%v", h)
	}
}
