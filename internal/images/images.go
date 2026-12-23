// Package images fetches item pictures from Yandex Eats' image servers and
// downscales them so they are small enough to hand to Claude.
package images

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // registers the PNG decoder with image.DecodeConfig
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // registers the WebP decoder
)

const (
	maxBytes      = 2 << 20
	maxPixels     = 4_000_000
	maxSourceSide = 8192 // the decoder and the scaler hold whole rows, so a thin, very long picture is costly too
	maxSide       = 512
	jpegQuality   = 80
	fetchTimeout  = 20 * time.Second
)

var allowedHosts = map[string]bool{
	"avatars.mds.yandex.net": true,
	"eda.yandex":             true,
}

// slot lets one picture at a time be downloaded, decoded and encoded in the whole process, whichever
// Fetcher asks, so the memory a picture takes is never held twice.
var slot = make(chan struct{}, 1)

// Image is a downscaled JPEG.
type Image struct {
	Data     []byte
	MIMEType string
	Width    int
	Height   int
}

// causedError is an error that can also be named in words safe to log: Cause carries no address and
// no text from the server.
type causedError struct {
	error
	cause string
}

func (e causedError) Cause() string { return e.cause }

func (e causedError) Unwrap() error { return e.error }

// Options configure a Fetcher. The zero value is usable.
type Options struct {
	// Transport overrides the HTTP transport (tests). Default honours proxy env vars.
	Transport http.RoundTripper
	// MinInterval is the gap kept between requests; default 200ms.
	MinInterval time.Duration
	// Headers, when set, adds to the headers of each request before it is sent.
	Headers func(ctx context.Context, h http.Header)
}

// Fetcher downloads and downscales pictures.
type Fetcher struct {
	client  *http.Client
	gap     time.Duration
	headers func(context.Context, http.Header)

	mu   sync.Mutex
	next time.Time
}

// New returns a Fetcher.
func New(o Options) *Fetcher {
	rt := o.Transport
	if rt == nil {
		rt = &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			MaxIdleConns:          2,
			MaxIdleConnsPerHost:   2,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
		}
	}
	gap := o.MinInterval
	if gap == 0 {
		gap = 200 * time.Millisecond
	}
	return &Fetcher{
		gap:     gap,
		headers: o.Headers,
		client: &http.Client{
			Transport:     rt,
			Timeout:       fetchTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// Allowed is ValidateURL as a method, so a Fetcher can be passed where only the address check is wanted too.
func (f *Fetcher) Allowed(raw string) error { return ValidateURL(raw) }

// ValidateURL reports whether raw points at one of Yandex Eats' image servers.
func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return causedError{errors.New("images: invalid picture address"), "address refused"}
	}
	if u.Scheme != "https" || !allowedHosts[u.Hostname()] || u.User != nil || u.Port() != "" || u.Opaque != "" {
		return causedError{fmt.Errorf("images: picture host not allowed: %s", u.Hostname()), "address refused"}
	}
	return nil
}

func (f *Fetcher) wait(ctx context.Context) error {
	f.mu.Lock()
	now := time.Now()
	at := f.next
	if at.Before(now) {
		at = now
	}
	f.next = at.Add(f.gap)
	f.mu.Unlock()
	if d := at.Sub(now); d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Fetch downloads the picture at rawURL and returns it as a JPEG of at most 512 px per side.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (Image, error) {
	if err := ValidateURL(rawURL); err != nil {
		return Image{}, err
	}
	if err := f.wait(ctx); err != nil {
		return Image{}, err
	}
	select {
	case slot <- struct{}{}:
		defer func() { <-slot }()
	case <-ctx.Done():
		return Image{}, ctx.Err()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return Image{}, causedError{errors.New("images: invalid picture address"), "address refused"}
	}
	if f.headers != nil {
		f.headers(ctx, req.Header)
	}
	// The sign-in cookie belongs to the site alone, whatever the caller adds.
	req.Header.Del("Cookie")
	resp, err := f.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Image{}, ctx.Err()
		}
		// Transport errors can embed the full URL; keep the query out of ours.
		msg := err.Error()
		if q := req.URL.RawQuery; q != "" {
			msg = strings.ReplaceAll(msg, q, "REDACTED")
		}
		return Image{}, causedError{errors.New("images: fetch failed: " + msg), "fetch failed"}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		cause := fmt.Sprintf("picture server answered %d", resp.StatusCode)
		return Image{}, causedError{errors.New("images: " + cause), cause}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return Image{}, causedError{fmt.Errorf("images: read failed: %w", err), "fetch failed"}
	}
	if len(body) > maxBytes {
		return Image{}, causedError{errors.New("images: picture larger than 2 MB"), "too large"}
	}
	return process(body)
}

// checkHeader reads the picture's size from its header, before any pixel is decoded.
func checkHeader(body []byte) (image.Config, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		return cfg, causedError{errors.New("images: not a JPEG, PNG or WebP picture"), "unknown format"}
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxSourceSide || cfg.Height > maxSourceSide || cfg.Width*cfg.Height > maxPixels {
		return cfg, causedError{errors.New("images: picture has too many pixels"), "too many pixels"}
	}
	return cfg, nil
}

func process(body []byte) (Image, error) {
	cfg, err := checkHeader(body)
	if err != nil {
		return Image{}, err
	}
	decoded, _, err := image.Decode(bytes.NewReader(body))
	// Every picture the three decoders return is an RGBA64Image.
	src, ok := decoded.(image.RGBA64Image)
	if err != nil || !ok {
		return Image{}, causedError{errors.New("images: picture could not be decoded"), "decoding failed"}
	}
	w, h := cfg.Width, cfg.Height
	if w > maxSide || h > maxSide {
		if w >= h {
			h = max(1, h*maxSide/w)
			w = maxSide
		} else {
			w = max(1, w*maxSide/h)
			h = maxSide
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	// White background so transparent PNG/WebP pixels do not turn black in JPEG.
	draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
	scaleOver(dst, src)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: jpegQuality}); err != nil {
		return Image{}, causedError{errors.New("images: encoding failed"), "encoding failed"}
	}
	return Image{Data: out.Bytes(), MIMEType: "image/jpeg", Width: w, Height: h}, nil
}
