package wolt

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	madeUpClientID  = "aaaaaaaa-1111-4222-8333-bbbbbbbbbbbb"
	madeUpSessionID = "cccccccc-4444-4555-8666-dddddddddddd"
	standardAgent   = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"
)

// person is a browser nothing like the standard one, so that a mix-up of the two shows.
func person() context.Context {
	return WithIdentity(context.Background(), Identity{
		Browser:  BrowserInfo{UserAgent: "Mozilla/5.0 (Example) Browser/1.0", Language: "fi-FI", ScreenWidth: 800, ScreenHeight: 600, ColorDepth: 24},
		Brands:   `"Example";v="1"`,
		Mobile:   "?1",
		Platform: `"Example OS"`,
		ClientID: madeUpClientID, SessionID: madeUpSessionID,
	})
}

// sentHeaders makes one call and returns the headers that arrived.
func sentHeaders(t *testing.T, ctx context.Context, call func(*Client, context.Context), opts ...Option) http.Header {
	t.Helper()
	var got http.Header
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{}`))
	}, opts...)
	call(c, ctx)
	got.Del("Content-Length")
	return got
}

func header(pairs ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(pairs); i += 2 {
		h.Set(pairs[i], pairs[i+1])
	}
	return h
}

func TestDoSendsTheWebAppsHeadersAsTheContextsBrowser(t *testing.T) {
	got := sentHeaders(t, person(), func(c *Client, ctx context.Context) {
		_ = c.Do(ctx, Request{Method: "POST", Host: HostConsumer, Path: "/order-xp/v1/baskets", Body: 1, Token: "tok"}, nil)
	}, WithLanguage("fi"))
	want := header(
		"Accept", "application/json, text/plain, */*",
		// Go's own: set by hand, it would stop the answer being decompressed.
		"Accept-Encoding", "gzip",
		"Accept-Language", "fi",
		"App-Currency-Format", "wqQxLDIzNC41Ng==",
		"App-Language", "fi",
		"Authorization", "Bearer tok",
		"Client-Version", "1.16.169",
		"ClientVersionNumber", "1.16.169",
		"Content-Type", "application/json",
		"Origin", "https://wolt.com",
		"Platform", "Web",
		"Referer", "https://wolt.com/",
		"Sec-Ch-Ua", `"Example";v="1"`,
		"Sec-Ch-Ua-Mobile", "?1",
		"Sec-Ch-Ua-Platform", `"Example OS"`,
		"Sec-Fetch-Dest", "empty",
		"Sec-Fetch-Mode", "cors",
		"Sec-Fetch-Site", "same-site",
		"User-Agent", "Mozilla/5.0 (Example) Browser/1.0",
		"W-Wolt-Session-Id", madeUpSessionID,
		"X-Wolt-Web-Clientid", madeUpClientID,
	)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("headers:\n got %v\nwant %v", got, want)
	}
}

func TestACallOutsideAnAccountIsSentAsTheStandardBrowserWithTheClientsOwnIds(t *testing.T) {
	var seen []http.Header
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Clone())
		_, _ = w.Write([]byte(`{}`))
	})
	_, _ = c.DeliveryInfo(context.Background(), "tok")
	_, _ = c.DeliveryInfo(context.Background(), "tok")
	a, b := seen[0], seen[1]
	if a.Get("User-Agent") != standardAgent || a.Get("Sec-Ch-Ua-Platform") != `"macOS"` {
		t.Fatalf("not the standard browser: %v", a)
	}
	client, session := a.Get("X-Wolt-Web-Clientid"), a.Get("W-Wolt-Session-Id")
	if len(client) != 36 || len(session) != 36 || client == session {
		t.Fatalf("ids %q %q", client, session)
	}
	if b.Get("X-Wolt-Web-Clientid") != client || b.Get("W-Wolt-Session-Id") != session {
		t.Fatal("the ids changed between calls")
	}
}

func TestABrowserThatSendsNoClientHintsGetsNone(t *testing.T) {
	ctx := WithIdentity(context.Background(), Identity{Browser: BrowserInfo{UserAgent: "Mozilla/5.0 (Example)"}})
	got := sentHeaders(t, ctx, func(c *Client, ctx context.Context) { _, _ = c.DeliveryInfo(ctx, "tok") })
	for _, name := range []string{"Sec-Ch-Ua", "Sec-Ch-Ua-Mobile", "Sec-Ch-Ua-Platform"} {
		if _, ok := got[name]; ok {
			t.Errorf("%s was sent", name)
		}
	}
}

func TestAnIdentityWithNoUserAgentIsSentAsTheStandardBrowserWithItsOwnIds(t *testing.T) {
	at := time.Date(2026, 1, 5, 12, 0, 0, 0, time.FixedZone("", 2*60*60))
	clock := WithClock(func() time.Time { return at })
	ctx := WithIdentity(context.Background(), Identity{
		Browser: BrowserInfo{Language: "fi-FI", ScreenWidth: 800},
		Brands:  `"Example";v="1"`, Mobile: "?1", Platform: `"Example OS"`,
		ClientID: madeUpClientID, SessionID: madeUpSessionID,
	})
	std := Standard(at)
	for name, call := range map[string]func(*Client, context.Context){
		"a call":       func(c *Client, ctx context.Context) { _, _ = c.DeliveryInfo(ctx, "tok") },
		"a token call": func(c *Client, ctx context.Context) { _, _ = c.Refresh(ctx, "refresh") },
	} {
		got := sentHeaders(t, ctx, call, clock)
		if got.Get("User-Agent") != standardAgent || got.Get("Sec-Ch-Ua") != std.Brands ||
			got.Get("Sec-Ch-Ua-Mobile") != std.Mobile || got.Get("Sec-Ch-Ua-Platform") != std.Platform {
			t.Errorf("%s is not sent as the standard browser: %v", name, got)
		}
		if name == "a call" && (got.Get("X-Wolt-Web-Clientid") != madeUpClientID || got.Get("W-Wolt-Session-Id") != madeUpSessionID) {
			t.Errorf("%s lost the identity's ids: %v", name, got)
		}
	}
	image := http.Header{}
	New(clock).SetBrowserHeaders(ctx, image)
	if image.Get("User-Agent") != standardAgent {
		t.Errorf("an image is asked for as %q", image.Get("User-Agent"))
	}
	_, browser, _ := sent(t, ctx, goldenRequest(t), 200, `{}`, clock)
	want := std.Browser
	want.Language = "en"
	if browser != want {
		t.Errorf("order body names %+v", browser)
	}
}

func TestTheClientVersionCanBeReplacedButNotEmptied(t *testing.T) {
	for set, want := range map[string]string{"2.3.4": "2.3.4", "": "1.16.169"} {
		got := sentHeaders(t, context.Background(), func(c *Client, ctx context.Context) { _, _ = c.DeliveryInfo(ctx, "tok") },
			WithClientVersion(set))
		if got.Get("Client-Version") != want || got.Get("ClientVersionNumber") != want {
			t.Errorf("version %q sent as %q and %q", set, got.Get("Client-Version"), got.Get("ClientVersionNumber"))
		}
	}
}

func TestOnlyTheOrderListVenueAndCheckoutPageNameTheLocale(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		want string
		call func(*Client)
	}{
		"order list":    {"fi", func(c *Client) { _, _, _ = c.HistoryPage(ctx, "tok", 5) }},
		"venue dynamic": {"fi", func(c *Client) { _, _ = c.VenueDynamic(ctx, "tok", "example-store", 1, 2) }},
		"checkout page": {"fi", func(c *Client) { _, _ = c.CheckoutPreview(ctx, "tok", fixtureRequest(t)) }},
		"delivery info": {"", func(c *Client) { _, _ = c.DeliveryInfo(ctx, "tok") }},
		"baskets":       {"", func(c *Client) { _, _ = c.Baskets(ctx, "tok") }},
	} {
		got := sentHeaders(t, ctx, func(c *Client, _ context.Context) { tc.call(c) }, WithLanguage("fi"))
		if got.Get("App-Locale") != tc.want {
			t.Errorf("%s: App-Locale = %q, want %q", name, got.Get("App-Locale"), tc.want)
		}
	}
}

func TestATokenCallSendsTheBrowsersOwnHeadersOnly(t *testing.T) {
	got := sentHeaders(t, person(), func(c *Client, ctx context.Context) { _, _ = c.Refresh(ctx, "refresh") }, WithLanguage("fi"))
	want := header(
		"Accept", "application/json",
		"Accept-Encoding", "gzip",
		"Accept-Language", "fi",
		"Content-Type", "application/x-www-form-urlencoded",
		"Origin", "https://wolt.com",
		"Referer", "https://wolt.com/",
		"Sec-Ch-Ua", `"Example";v="1"`,
		"Sec-Ch-Ua-Mobile", "?1",
		"Sec-Ch-Ua-Platform", `"Example OS"`,
		"Sec-Fetch-Dest", "empty",
		"Sec-Fetch-Mode", "cors",
		"Sec-Fetch-Site", "same-site",
		"User-Agent", "Mozilla/5.0 (Example) Browser/1.0",
	)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("headers:\n got %v\nwant %v", got, want)
	}
}

func TestSetBrowserHeadersAsksForAnImageAsTheContextsBrowser(t *testing.T) {
	got := http.Header{}
	New(WithLanguage("fi")).SetBrowserHeaders(person(), got)
	want := header(
		"Accept-Language", "fi",
		"Referer", "https://wolt.com/",
		"Sec-Ch-Ua", `"Example";v="1"`,
		"Sec-Ch-Ua-Mobile", "?1",
		"Sec-Ch-Ua-Platform", `"Example OS"`,
		"Sec-Fetch-Dest", "image",
		"Sec-Fetch-Mode", "no-cors",
		"Sec-Fetch-Site", "same-site",
		"User-Agent", "Mozilla/5.0 (Example) Browser/1.0",
	)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("headers:\n got %v\nwant %v", got, want)
	}
}

func TestStandardGivesTheTimeZoneOffsetAsABrowserDoes(t *testing.T) {
	for east, want := range map[int]int{3600: -60, -5 * 3600: 300, 0: 0} {
		at := time.Date(2026, 1, 5, 12, 0, 0, 0, time.FixedZone("", east))
		if got := Standard(at).Browser.TimeZoneOffset; got != want {
			t.Errorf("%d s east: offset %d, want %d", east, got, want)
		}
	}
}

func TestOrderLanguageKeepsTheBrowsersTagOnlyForTheSameLanguage(t *testing.T) {
	for browser, want := range map[string]string{
		"en-GB": "en-GB", "EN-us": "EN-us", "en": "en",
		"fi-FI": "en", "": "en", "en-": "en", "en;q=0.9": "en", "en-" + strings.Repeat("x", 20): "en",
	} {
		if got := OrderLanguage(browser, "en"); got != want {
			t.Errorf("%q: %q, want %q", browser, got, want)
		}
	}
}

func TestIdsAWoltAnswerEchoesAreCutBeforeAnythingReadsIt(t *testing.T) {
	echo := madeUpClientID + " and " + madeUpSessionID
	for status, read := range map[int]func(c *Client) string{
		422: func(c *Client) string {
			_, err := c.DeliveryInfo(person(), "tok")
			var se *StatusError
			if !errors.As(err, &se) {
				t.Fatalf("err = %v", err)
			}
			return se.Words()
		},
		200: func(c *Client) string {
			var out struct{ Message string }
			if err := c.Do(person(), Request{Method: "GET", Host: HostRestaurant, Path: "/v2/delivery/info"}, &out); err != nil {
				t.Fatal(err)
			}
			return out.Message
		},
	} {
		c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"message": "seen ` + echo + ` twice ` + echo + `"}`))
		})
		if got := strings.TrimSpace(read(c)); got != "seen  and  twice  and" {
			t.Errorf("status %d: %q", status, got)
		}
	}
}

const otherDevID = "rjs-9e8d7c6b-5a4f-4e3d-8c2b-1a0f9e8d7c6b"

func withDevices() context.Context {
	id, _ := person().Value(identityKey{}).(Identity)
	id.DeviceIDs = []string{devID, otherDevID}
	return WithIdentity(context.Background(), id)
}

// readBack gives what a caller reads of an answer whose message is text, refused or not.
func readBack(t *testing.T, ctx context.Context, status int, text string) string {
	t.Helper()
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"message": "` + text + `"}`))
	})
	var out struct{ Message string }
	err := c.Do(ctx, Request{Method: "GET", Host: HostRestaurant, Path: "/v2/delivery/info"}, &out)
	var se *StatusError
	switch {
	case errors.As(err, &se):
		return se.Words()
	case err != nil:
		t.Fatal(err)
	}
	return out.Message
}

func TestEveryDeviceIdAndTheUserAgentAreCutFromEveryAnswer(t *testing.T) {
	const agent = "Mozilla/5.0 (Example) Browser/1.0"
	for name, echo := range map[string]string{
		"user agent":               agent,
		"user agent, slashes JSON": strings.ReplaceAll(agent, "/", `\/`),
		"device id":                devID,
		"the other device id":      otherDevID,
		"device id in capitals":    strings.ToUpper(devID),
		"bare UUID":                devID[4:],
		"bare UUID in capitals":    strings.ToUpper(otherDevID[4:]),
		"client id in capitals":    strings.ToUpper(madeUpClientID),
		"session id in capitals":   strings.ToUpper(madeUpSessionID),
		"several times over":       devID + devID[4:] + agent + devID,
	} {
		for _, status := range []int{200, 422} {
			if got := readBack(t, withDevices(), status, "no "+echo+"thanks"); got != "no thanks" {
				t.Errorf("%s, status %d: %q", name, status, got)
			}
		}
	}
}

func TestAnIdentityWithNoUserAgentStillCutsItsDeviceIdsAndTheStandardAgent(t *testing.T) {
	ctx := WithIdentity(context.Background(), Identity{DeviceIDs: []string{devID}})
	if got := readBack(t, ctx, 422, "no "+devID+standardAgent+"thanks"); got != "no thanks" {
		t.Errorf("%q", got)
	}
}

func TestAnIdentityWithoutDeviceIdsCutsNothingElse(t *testing.T) {
	text := "rjs- and RJS-, " + devID[4:] + " in Mozilla/5.0"
	ctx := WithIdentity(context.Background(), Identity{DeviceIDs: []string{"", "rjs-"}})
	for _, ctx := range []context.Context{person(), ctx} {
		if got := readBack(t, ctx, 200, text); got != text {
			t.Errorf("%q", got)
		}
	}
}

const forgottenDevID = "rjs-00000000-0000-4000-8000-00000000000a"

func TestADeviceIdOnNobodysRecordIsCutFromEveryAnswer(t *testing.T) {
	for name, ctx := range map[string]context.Context{"a person": withDevices(), "no identity": context.Background()} {
		for _, echo := range []string{forgottenDevID, strings.ToUpper(forgottenDevID), "Rjs-" + forgottenDevID[4:]} {
			for _, status := range []int{200, 422} {
				if got := readBack(t, ctx, status, "no "+echo+"thanks"); got != "no thanks" {
					t.Errorf("%s, %q, status %d: %q", name, echo, status, got)
				}
			}
		}
	}
}

func TestAnAnswerThatNamesNoDeviceIdIsNotChanged(t *testing.T) {
	// Each is close to a device id without being one; in the last, \r is a carriage return.
	body := `{"a": "rjs-", "b": "rjs-00000000-0000-4000-8000-00000000000", "c": "rjs-0000000g-0000-4000-8000-000000000001",` +
		` "d": "00000000-0000-4000-8000-000000000001", "e": "\rjs-00000000-0000-4000-8000-000000000001"}`
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
	var out json.RawMessage
	if err := c.Do(withDevices(), Request{Method: "GET", Host: HostRestaurant, Path: "/v2/delivery/info"}, &out); err != nil {
		t.Fatal(err)
	}
	if string(out) != body {
		t.Errorf("got %s", out)
	}
}

func TestAUserAgentIsCutAsJSONWritesIt(t *testing.T) {
	for name, agent := range map[string]string{
		"holds a quote":       `Example/1.0 (the "quoted" one)`,
		"ends in a backslash": `Example/1.0 \`,
	} {
		ctx := WithIdentity(context.Background(), Identity{Browser: BrowserInfo{UserAgent: agent}})
		b, err := json.Marshal(agent)
		if err != nil {
			t.Fatal(err)
		}
		written := string(b[1 : len(b)-1])
		for how, echo := range map[string]string{"as is": written, "slashes escaped": strings.ReplaceAll(written, "/", `\/`)} {
			for _, status := range []int{200, 422} {
				// An answer left invalid fails the call or loses the words.
				if got := readBack(t, ctx, status, "no "+echo+"thanks "+echo); strings.TrimSpace(got) != "no thanks" {
					t.Errorf("%s, %s, status %d: %q", name, how, status, got)
				}
			}
		}
	}
}
