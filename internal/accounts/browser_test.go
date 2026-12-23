package accounts

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

const madeUpAgent = "Mozilla/5.0 (X11; Linux x86_64) Example/1.0"

func madeUpBrowser() Browser {
	return Browser{UserAgent: madeUpAgent, Language: "en-GB", ScreenWidth: 1000, ScreenHeight: 700, ColorDepth: 32,
		TimeZoneOffset: -60, Brands: `"Example";v="1"`, Mobile: "?0", Platform: `"Linux"`}
}

func TestCleanBrowserKeepsAGoodBrowser(t *testing.T) {
	got, ok := CleanBrowser(madeUpBrowser())
	if !ok || got != madeUpBrowser() {
		t.Fatalf("ok=%v got %+v", ok, got)
	}
}

func TestCleanBrowserRefusesWhatIsNotABrowsersUserAgent(t *testing.T) {
	for _, ua := range []string{"", "curl/8.0", "Mozilla/5.0 a\r\nX-Injected: 1", "Mozilla/5.0 é", "Mozilla/5.0 " + strings.Repeat("a", 512)} {
		b := madeUpBrowser()
		b.UserAgent = ua
		if _, ok := CleanBrowser(b); ok {
			t.Errorf("%q was accepted", ua)
		}
	}
}

func TestCleanBrowserReplacesWhatCannotBeSent(t *testing.T) {
	std := wolt.Standard(time.Now()).Browser
	for name, spoil := range map[string]func(*Browser){
		"no width":    func(b *Browser) { b.ScreenWidth = 0 },
		"huge height": func(b *Browser) { b.ScreenHeight = 16385 },
		"deep colour": func(b *Browser) { b.ColorDepth = 65 },
		"far zone":    func(b *Browser) { b.TimeZoneOffset = -841 },
	} {
		b := madeUpBrowser()
		spoil(&b)
		got, ok := CleanBrowser(b)
		if !ok || got.ScreenWidth != std.ScreenWidth || got.ScreenHeight != std.ScreenHeight ||
			got.ColorDepth != std.ColorDepth || got.TimeZoneOffset != std.TimeZoneOffset {
			t.Errorf("%s: ok=%v got %+v, want the standard browser's four numbers", name, ok, got)
		}
	}
	b := madeUpBrowser()
	b.Language, b.Platform = "en\nx", "\"a\"\n"
	got, ok := CleanBrowser(b)
	if !ok || got.Language != "" || got.Brands != "" || got.Mobile != "" || got.Platform != "" {
		t.Errorf("ok=%v got %+v, want the language and the three hints emptied", ok, got)
	}
}

func TestTheOffsetFollowsTheNamedZonesClock(t *testing.T) {
	winter, summer := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC), time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		b              Browser
		winter, summer int
	}{
		"a named zone":                     {Browser{TimeZoneName: "Europe/Berlin", TimeZoneOffset: 300}, -60, -120},
		"no name":                          {Browser{TimeZoneOffset: 300}, 300, 300},
		"a name this server does not have": {Browser{TimeZoneName: "Nowhere/At_All", TimeZoneOffset: 300}, 300, 300},
	} {
		if w, s := tt.b.OffsetAt(winter), tt.b.OffsetAt(summer); w != tt.winter || s != tt.summer {
			t.Errorf("%s: %d in winter and %d in summer, want %d and %d", name, w, s, tt.winter, tt.summer)
		}
	}
}

func TestCleanBrowserKeepsOnlyAZoneNameItCanUse(t *testing.T) {
	for name, kept := range map[string]bool{
		"Europe/Berlin": true, "America/Argentina/Buenos_Aires": true, "Etc/GMT+3": true,
		"": false, "Local": false, "Nowhere/At_All": false, "../zone": false, "/etc/localtime": false,
		"Europe/Berlin\n": false, strings.Repeat("a", 65): false,
	} {
		b := madeUpBrowser()
		b.TimeZoneName = name
		got, ok := CleanBrowser(b)
		if !ok || (got.TimeZoneName == name) != (kept || name == "") || !kept && got.TimeZoneName != "" {
			t.Errorf("%q: ok=%v kept %q", name, ok, got.TimeZoneName)
		}
	}
	b := madeUpBrowser()
	b.TimeZoneName, b.ScreenWidth = "Europe/Berlin", 0
	if got, _ := CleanBrowser(b); got.TimeZoneName != "" {
		t.Errorf("kept %q beside numbers that cannot be trusted", got.TimeZoneName)
	}
}

func TestAPersonsRequestsNameTheOffsetTheirZoneHasNow(t *testing.T) {
	var body []byte
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if b, _ := io.ReadAll(r.Body); strings.Contains(string(b), `"browser_info"`) {
				body = b
			}
		}
		_, _ = w.Write([]byte(`{"required_consents": []}`))
	}))
	t.Cleanup(echo.Close)
	opts := []wolt.Option{wolt.WithOrdering()}
	for _, h := range []wolt.Host{wolt.HostAuth, wolt.HostConsumer, wolt.HostPayment, wolt.HostRestaurant} {
		opts = append(opts, wolt.WithBaseURL(h, echo.URL))
	}
	client := wolt.New(opts...)
	s, _ := newStore(t)
	summer := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	sess := NewSessions(s, client, Config{IdleAfter: time.Hour, PurgeAfter: 2 * time.Hour, Now: func() time.Time { return summer }})
	b := madeUpBrowser()
	b.TimeZoneName = "Europe/Berlin"

	ctx := sess.as(context.Background(), Record{ID: "aa11bb22cc33dd44", ClientID: "made-up-client", Browser: &b})
	client.Purchase(ctx, "made-up-token", wolt.PurchaseRequest{VenueID: strings.Repeat("a", 24), DeliveryInfoID: strings.Repeat("b", 24),
		CardID: strings.Repeat("c", 32), Currency: "EUR", Total: 100, CheckoutID: strings.Repeat("d", 32),
		Items: []wolt.PurchaseItem{{ID: strings.Repeat("e", 24), Count: 1}}})
	if !strings.Contains(string(body), `-120`) || strings.Contains(string(body), "Berlin") {
		t.Errorf("sent %s", body)
	}
}

func TestDeviceIDIsThePastedOneWhenThereIsOne(t *testing.T) {
	rec := Record{}
	own := DeviceID(&rec, "login")
	rec.Pasted = &PastedDevice{ID: "rjs-00000000-1111-4222-8333-444444444444"}
	if got := DeviceID(&rec, "login"); got != rec.Pasted.ID {
		t.Fatalf("got %q, want the pasted id", got)
	}
	rec.Pasted = nil
	if got := DeviceID(&rec, "login"); got != own {
		t.Fatalf("got %q, want the login's own id again", got)
	}
}

func TestARecordSavedWithoutTheBrowserFieldsStillLoads(t *testing.T) {
	s, _ := newStore(t)
	const id = "aa11bb22cc33dd44"
	sealed, err := s.v.Seal([]byte(`{"id":"`+id+`","state":"not_linked","settings":{}}`), []byte(id))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Create(id, noon); err != nil {
		t.Fatal(err)
	}
	if err := vault.WriteFileAtomic(s.path(id), sealed); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Get(id)
	if err != nil || rec.Browser != nil || rec.ClientID != "" || rec.Pasted != nil {
		t.Fatalf("err=%v rec=%+v", err, rec)
	}
}

// What the client cuts from an answer is what the identity names, so echoed ids show what it named.
func TestAPersonsIdentityNamesTheirDeviceIdsAndNobodyElses(t *testing.T) {
	const (
		pasted = "rjs-00000000-0000-4000-8000-00000000000a"
		first  = "rjs-00000000-0000-4000-8000-00000000000b"
		second = "rjs-00000000-0000-4000-8000-00000000000c"
		theirs = "rjs-00000000-0000-4000-8000-00000000000d"
	)
	e := newEnv(t).linked(t)
	e.edit(t, e.id, func(r *Record) {
		r.Pasted = &PastedDevice{ID: pasted}
		r.Devices = map[string]string{"one login": first, "another": second}
	})
	const other = "bb22cc33dd44ee55"
	if err := e.store.Create(other, noon); err != nil {
		t.Fatal(err)
	}
	e.edit(t, other, func(r *Record) { r.Devices = map[string]string{"one login": theirs} })

	// Anything shaped rjs- and a UUID is cut whoever's it is, so only a bare UUID tells whose ids the identity names.
	bare := func(id string) string { return strings.TrimPrefix(id, "rjs-") }
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"message": "` + bare(pasted) + " " + bare(first) + " " + bare(second) + " " + bare(theirs) + `"}`))
	}))
	t.Cleanup(echo.Close)
	client := wolt.New(wolt.WithBaseURL(wolt.HostRestaurant, echo.URL), wolt.WithClock(e.clk.Now))
	sess := NewSessions(e.store, client, Config{IdleAfter: time.Hour, PurgeAfter: 2 * time.Hour, Now: e.clk.Now})
	var out struct{ Message string }
	err := sess.WithSession(context.Background(), e.id, func(ctx context.Context, tok string) error {
		return client.Do(ctx, wolt.Request{Method: http.MethodGet, Host: wolt.HostRestaurant, Path: "/v2/delivery/info", Token: tok}, &out)
	})
	if err != nil || strings.TrimSpace(out.Message) != bare(theirs) {
		t.Fatalf("err=%v, the answer kept %q, want only the other person's id", err, out.Message)
	}
}
