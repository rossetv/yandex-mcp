package images

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color" //nolint:misspell // standard library name
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

func encodePNG(w, h int) []byte {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for x := 0; x < w; x++ {
		m.Set(x, 0, color.RGBA{200, 10, 10, 255}) //nolint:misspell // standard library name
	}
	var b bytes.Buffer
	_ = png.Encode(&b, m)
	return b.Bytes()
}

func encodeJPEG(w, h int) []byte {
	var b bytes.Buffer
	_ = jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)), nil)
	return b.Bytes()
}

// a minimal valid 1x1 lossless WebP
var tinyWebP = []byte{
	0x52, 0x49, 0x46, 0x46, 0x1a, 0x00, 0x00, 0x00, 0x57, 0x45, 0x42, 0x50, 0x56, 0x50, 0x38, 0x4c,
	0x0d, 0x00, 0x00, 0x00, 0x2f, 0x00, 0x00, 0x00, 0x10, 0x07, 0x10, 0x11, 0x11, 0x88, 0x88, 0xfe,
	0x07, 0x00,
}

// newFetcher serves h over TLS and maps every host to it.
func newFetcher(t *testing.T, h http.Handler) *Fetcher {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	}
	return New(Options{Transport: tr, MinInterval: 1})
}

func serve(body []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })
}

const okURL = "https://avatars.mds.yandex.net/a/b.jpg?secret=abc"

// mustNotReach fails the test if a request leaves, so a broken address check never contacts a real host.
type mustNotReach struct{ t *testing.T }

func (m mustNotReach) RoundTrip(r *http.Request) (*http.Response, error) {
	m.t.Errorf("request sent to %s", r.URL.Host)
	return nil, errString("unreachable")
}

func TestRefusesForeignURLs(t *testing.T) {
	f := New(Options{Transport: mustNotReach{t}, MinInterval: 1})
	for _, u := range []string{
		"http://avatars.mds.yandex.net/a.jpg",
		"https://evil.example/a.jpg",
		"https://avatars.mds.yandex.net.evil.example/a.jpg",
		"https://mds.yandex.net/a.jpg",
		"https://eda.yandex.kz/a.jpg",
		"https://eda.yandex./a.jpg",
		"https://user:pw" + "@eda.yandex/a.jpg",
		"https://eda.yandex:8443/a.jpg",
		"//avatars.mds.yandex.net/a.jpg",
		"/images/a.jpg",
		"file:///etc/passwd",
		"",
	} {
		if err := ValidateURL(u); err == nil {
			t.Errorf("%q passes ValidateURL", u)
		}
		_, err := f.Fetch(context.Background(), u)
		var c interface{ Cause() string }
		if !errors.As(err, &c) || c.Cause() != "address refused" {
			t.Errorf("%q: %v", u, err)
		}
	}
}

func TestAcceptsBothHosts(t *testing.T) {
	for _, h := range []string{"avatars.mds.yandex.net", "eda.yandex"} {
		if err := ValidateURL("https://" + h + "/x"); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
}

func TestDownscalesKeepingAspectAndNeverUpscales(t *testing.T) {
	cases := []struct {
		name string
		data []byte
		w, h int
	}{
		{"wide png", encodePNG(1024, 256), 512, 128},
		{"tall jpeg", encodeJPEG(300, 1500), 102, 512},
		{"small stays", encodePNG(40, 30), 40, 30},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			img, err := newFetcher(t, serve(c.data)).Fetch(context.Background(), okURL)
			if err != nil {
				t.Fatal(err)
			}
			if img.MIMEType != "image/jpeg" || img.Width != c.w || img.Height != c.h {
				t.Fatalf("got %s %dx%d", img.MIMEType, img.Width, img.Height)
			}
			cfg, err := jpeg.DecodeConfig(bytes.NewReader(img.Data))
			if err != nil || cfg.Width != c.w || cfg.Height != c.h {
				t.Fatalf("bytes are not the reported jpeg: %v %+v", err, cfg)
			}
		})
	}
}

func TestAcceptsWebP(t *testing.T) {
	img, err := newFetcher(t, serve(tinyWebP)).Fetch(context.Background(), okURL)
	if err != nil || img.Width != 1 {
		t.Fatalf("%v %+v", err, img.Width)
	}
}

func TestFormatIsSniffedNotTrustedFromHeader(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte("<html>not an image</html>"))
	})
	if _, err := newFetcher(t, h).Fetch(context.Background(), okURL); err == nil {
		t.Fatal("html accepted")
	}
}

type countingBody struct{ read, size int }

func (b *countingBody) Read(p []byte) (int, error) {
	n := min(len(p), b.size-b.read)
	b.read += n
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

type answerWith struct{ body io.Reader }

func (a answerWith) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(a.body)}, nil
}

func TestDownloadStopsJustPastTwoMB(t *testing.T) {
	body := &countingBody{size: 8 << 20}
	f := New(Options{Transport: answerWith{body}, MinInterval: 1})
	if _, err := f.Fetch(context.Background(), okURL); err == nil {
		t.Fatal("oversize accepted")
	}
	if body.read > 2<<20+1 {
		t.Fatalf("read %d bytes", body.read)
	}
}

func TestSizeCapIsTwoMB(t *testing.T) {
	// A decodable picture padded with trailing bytes, so that only its size can get it refused.
	pad := func(n int) []byte { p := encodePNG(10, 10); return append(p, make([]byte, n-len(p))...) }
	if _, err := newFetcher(t, serve(pad(2<<20))).Fetch(context.Background(), okURL); err != nil {
		t.Fatalf("2 MB refused: %v", err)
	}
	if _, err := newFetcher(t, serve(pad(2<<20+1))).Fetch(context.Background(), okURL); err == nil {
		t.Fatal("over 2 MB accepted")
	}
}

func TestFetchRefusesTooManyPixels(t *testing.T) {
	// A whole, decodable picture: without the header check it would be resized and returned.
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 2001, 2000))); err != nil {
		t.Fatal(err)
	}
	if _, err := newFetcher(t, serve(b.Bytes())).Fetch(context.Background(), okURL); err == nil {
		t.Fatal("over 4 MP accepted")
	}
}

// pngHeader is the PNG signature and IHDR chunk alone: enough for image.DecodeConfig, no pixels.
func pngHeader(w, h uint32) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 0 // 8-bit grayscale
	chunk := append([]byte("IHDR"), ihdr...)
	out := append([]byte("\x89PNG\r\n\x1a\n"), 0, 0, 0, 13)
	out = append(out, chunk...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(chunk))
}

func TestPixelCapIsFourMegapixels(t *testing.T) {
	// 2000x2000 is exactly 4 MP, 2001x2000 is over.
	// Only the header is checked, so nothing is decoded or resized.
	if _, err := checkHeader(pngHeader(2000, 2000)); err != nil {
		t.Fatalf("4 MP refused: %v", err)
	}
	if _, err := checkHeader(pngHeader(2001, 2000)); err == nil {
		t.Fatal("over 4 MP accepted")
	}
}

func TestPixelsAreCheckedBeforeDecoding(t *testing.T) {
	// A header with no pixels behind it: decoding first would fail with another error.
	if _, err := process(pngHeader(2001, 2000)); err == nil || !strings.Contains(err.Error(), "too many pixels") {
		t.Fatalf("err = %v", err)
	}
}

func TestEachSideIsCappedAt8192(t *testing.T) {
	for _, c := range []struct {
		w, h uint32
		ok   bool
	}{{8192, 1, true}, {1, 8192, true}, {8193, 1, false}, {1, 8193, false}} {
		if _, err := checkHeader(pngHeader(c.w, c.h)); (err == nil) != c.ok {
			t.Errorf("%dx%d: %v", c.w, c.h, err)
		}
	}
}

func TestOnlyOnePictureIsHandledAtATimeAcrossFetchers(t *testing.T) {
	var now, peak atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := now.Add(1)
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		now.Add(-1)
		_, _ = w.Write(encodePNG(10, 10))
	})
	a, b := newFetcher(t, h), newFetcher(t, h)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		f := a
		if i%2 == 1 {
			f = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.Fetch(context.Background(), okURL); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() != 1 {
		t.Fatalf("%d pictures in flight at once", peak.Load())
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	hit := false
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/final" {
			hit = true
			_, _ = w.Write(encodePNG(5, 5))
			return
		}
		http.Redirect(w, r, "https://evil.example/final", http.StatusFound)
	})
	if _, err := newFetcher(t, h).Fetch(context.Background(), okURL); err == nil || hit {
		t.Fatalf("redirect followed: err=%v hit=%v", err, hit)
	}
}

func TestErrorsNeverLeakQuery(t *testing.T) {
	f := newFetcher(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusNotFound)
	}))
	closed := New(Options{Transport: roundTripFail{}, MinInterval: 1})
	for _, ff := range []*Fetcher{f, closed} {
		_, err := ff.Fetch(context.Background(), okURL)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("err = %v", err)
		}
	}
}

type roundTripFail struct{}

func (roundTripFail) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, &net.OpError{Op: "dial", Err: errString("boom " + r.URL.String())}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestErrorsNameTheirCauseInFixedWords(t *testing.T) {
	answering := func(status int, body []byte) *Fetcher {
		return newFetcher(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write(body)
		}))
	}
	truncated := encodePNG(40, 30)
	truncated = truncated[:len(truncated)/2]
	for want, f := range map[string]*Fetcher{
		"fetch failed":                New(Options{Transport: roundTripFail{}, MinInterval: 1}),
		"picture server answered 403": answering(http.StatusForbidden, []byte("secret words")),
		"too large":                   answering(http.StatusOK, make([]byte, 2<<20+1)),
		"too many pixels":             answering(http.StatusOK, pngHeader(2001, 2000)),
		"unknown format":              answering(http.StatusOK, []byte("secret words")),
		"decoding failed":             answering(http.StatusOK, truncated),
	} {
		_, err := f.Fetch(context.Background(), okURL)
		var c interface{ Cause() string }
		if !errors.As(err, &c) || c.Cause() != want {
			t.Errorf("want cause %q from %v", want, err)
		}
	}
}

func TestReadFailureKeepsItsErrorAndNamesACause(t *testing.T) {
	f := New(Options{Transport: answerWith{iotest.ErrReader(io.ErrUnexpectedEOF)}, MinInterval: 1})
	_, err := f.Fetch(context.Background(), okURL)
	var c interface{ Cause() string }
	if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.As(err, &c) || c.Cause() != "fetch failed" {
		t.Fatalf("err = %v", err)
	}
}

type deadlineSpy struct{ deadline *time.Time }

func (s deadlineSpy) RoundTrip(r *http.Request) (*http.Response, error) {
	*s.deadline, _ = r.Context().Deadline()
	return nil, errString("unreachable")
}

func TestEveryDownloadHasATimeLimit(t *testing.T) {
	var deadline time.Time
	_, _ = New(Options{Transport: deadlineSpy{&deadline}}).Fetch(context.Background(), okURL)
	if deadline.IsZero() || time.Until(deadline) > fetchTimeout {
		t.Fatalf("deadline %v", deadline)
	}
}

func TestPicturesAreAskedForAGapApart(t *testing.T) {
	t.Parallel()
	f := New(Options{Transport: roundTripFail{}})
	start := time.Now()
	for range 2 {
		_, _ = f.Fetch(context.Background(), okURL)
	}
	if took := time.Since(start); took < 200*time.Millisecond {
		t.Fatalf("two pictures in %v", took)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// sentHeaders fetches one picture in ctx and returns the headers the request left with.
func sentHeaders(ctx context.Context, t *testing.T, headers func(context.Context, http.Header)) http.Header {
	t.Helper()
	var sent http.Header
	f := New(Options{Headers: headers, MinInterval: 1, Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		sent = r.Header.Clone()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(tinyWebP))}, nil
	})})
	if _, err := f.Fetch(ctx, okURL); err != nil {
		t.Fatal(err)
	}
	return sent
}

func TestTheCallersHeadersGoOnTheRequestWithTheFetchsContext(t *testing.T) {
	type key struct{}
	ctx := context.WithValue(context.Background(), key{}, "made-up-browser/1.0")
	sent := sentHeaders(ctx, t, func(ctx context.Context, h http.Header) {
		agent, _ := ctx.Value(key{}).(string)
		h.Set("User-Agent", agent)
	})
	if got := sent.Get("User-Agent"); got != "made-up-browser/1.0" {
		t.Fatalf("User-Agent %q", got)
	}
}

func TestWithoutHeadersNoneAreAdded(t *testing.T) {
	if sent := sentHeaders(context.Background(), t, nil); len(sent) != 0 {
		t.Fatalf("headers %v", sent)
	}
}

func TestAPictureRequestNeverCarriesACookie(t *testing.T) {
	sent := sentHeaders(context.Background(), t, func(_ context.Context, h http.Header) {
		h.Set("cookie", "Session_id=made-up")
		h.Set("User-Agent", "browser")
	})
	if sent.Get("Cookie") != "" || sent.Get("User-Agent") != "browser" {
		t.Fatalf("sent %v", sent)
	}
}
