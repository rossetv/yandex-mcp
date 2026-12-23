package accounts

import (
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const madeUpAgent = "Mozilla/5.0 (X11; Linux x86_64) Example/1.0"

func madeUpBrowser() Browser {
	return Browser{UserAgent: madeUpAgent, Language: "en-GB",
		Brands: `"Example";v="1"`, Mobile: "?0", Platform: `"Linux"`}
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
	b := madeUpBrowser()
	b.Language, b.Platform = "en\nx", "\"a\"\n"
	got, ok := CleanBrowser(b)
	if !ok || got.Language != "" || got.Brands != "" || got.Mobile != "" || got.Platform != "" {
		t.Errorf("ok=%v got %+v, want the language and the three hints emptied", ok, got)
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

func TestARecordWithABrowserFieldNoLongerKeptStillLoads(t *testing.T) {
	s, _ := newStore(t)
	old := `{"browser":{"user_agent":"` + madeUpAgent + `","screen_width":1000,"screen_height":700,"color_depth":32,` + //nolint:misspell // as it was stored
		`"time_zone_offset":-60,"time_zone_name":"Europe/Berlin"}}`
	sealed, err := s.v.Seal([]byte(old), []byte("aa"))
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.WriteFileAtomic(s.path("aa"), sealed); err != nil {
		t.Fatal(err)
	}
	rec, err := s.Get("aa")
	if err != nil || rec.Browser == nil || rec.Browser.UserAgent != madeUpAgent {
		t.Fatalf("err=%v browser %+v", err, rec.Browser)
	}
}
