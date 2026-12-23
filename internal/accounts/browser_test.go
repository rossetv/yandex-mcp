package accounts

import (
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/yandex"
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
	for name, spoil := range map[string]func(*Browser){
		"no width":    func(b *Browser) { b.ScreenWidth = 0 },
		"huge height": func(b *Browser) { b.ScreenHeight = 16385 },
		"deep colour": func(b *Browser) { b.ColorDepth = 65 },
		"far zone":    func(b *Browser) { b.TimeZoneOffset = -841 },
	} {
		b := madeUpBrowser()
		spoil(&b)
		got, ok := CleanBrowser(b)
		_, east := time.Now().Zone()
		if !ok || got.ScreenWidth != 1920 || got.ScreenHeight != 1080 || got.ColorDepth != 24 || got.TimeZoneOffset != -east/60 {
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

// The calls say they come from the desktop site, which no phone's browser does.
func TestAPhonesBrowserIsNeitherRecordedNorSent(t *testing.T) {
	phones := map[string]func(*Browser){
		"an iPhone":              func(b *Browser) { b.UserAgent = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) Example/1.0" },
		"an iPad":                func(b *Browser) { b.UserAgent = "Mozilla/5.0 (iPad; CPU OS 18_0 like Mac OS X) Example/1.0" },
		"an Android tablet":      func(b *Browser) { b.UserAgent = "Mozilla/5.0 (Linux; Android 15) Example/1.0" },
		"a mobile Firefox":       func(b *Browser) { b.UserAgent = "Mozilla/5.0 (Mobile; rv:140.0) Gecko Firefox/140.0" },
		"one that only hints it": func(b *Browser) { b.Mobile = "?1" },
	}
	for name, make := range phones {
		b := madeUpBrowser()
		make(&b)
		if _, ok := CleanBrowser(b); ok {
			t.Errorf("%s: recorded", name)
		}
		// One recorded before is not sent either.
		if got := identity(&b); got != (yandex.Identity{}) {
			t.Errorf("%s: sent as %+v", name, got)
		}
	}
}
