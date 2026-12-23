package devaccess

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/access"
)

const team = "example.cloudflareaccess.com"

var (
	audiences = map[access.Part]string{
		access.Site: strings.Repeat("a", 64), access.MCP: strings.Repeat("c", 64),
	}
	pretend *Access
)

// The app's checker has no way to fetch keys but the default transport.
func TestMain(m *testing.M) {
	var err error
	if pretend, err = New(team, audiences); err != nil {
		panic(err)
	}
	http.DefaultTransport = pretend
	os.Exit(m.Run())
}

func TestAProofOpensItsOwnPartOnly(t *testing.T) {
	t.Parallel()
	checker := access.New(team, audiences)
	for made := range audiences {
		proof, err := pretend.Proof("alex@example.com", made)
		if err != nil {
			t.Fatal(err)
		}
		for asked := range audiences {
			email, err := checker.Email(http.Header{access.Header: {proof}}, asked)
			switch {
			case made == asked && (err != nil || email != "alex@example.com"):
				t.Errorf("the proof for %s gave %q and %v", made, email, err)
			case made != asked && err == nil:
				t.Errorf("the proof for %s opened %s", made, asked)
			}
		}
	}
}

func TestAProofOfAnotherMakerIsRefused(t *testing.T) {
	t.Parallel()
	other, err := New(team, audiences)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := other.Proof("alex@example.com", access.Site)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := access.New(team, audiences).Email(http.Header{access.Header: {proof}}, access.Site); err == nil {
		t.Error("a proof signed with another key was taken")
	}
}

func TestEachPageGetsTheProofOfItsPart(t *testing.T) {
	t.Parallel()
	checker := access.New(team, audiences)
	for path, part := range map[string]access.Part{
		"/": access.Site, "/api/week": access.Site, "/connected": access.Site, "/mcpx": access.Site,
		"/mcp": access.MCP, "/mcp/": access.MCP,
	} {
		app := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if email, err := checker.Email(r.Header, part); err != nil || email != "sam@example.com" {
				t.Errorf("%s reached the app as %q: %v", path, email, err)
			}
		})
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set(access.Header, "a proof of the visitor's own")
		pretend.Front(app, "sam@example.com").ServeHTTP(httptest.NewRecorder(), r)
	}
}

func TestACookieSignsInAnotherPersonForThatRequestOnly(t *testing.T) {
	t.Parallel()
	var seen []string
	app := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		email, _ := access.New(team, audiences).Email(r.Header, access.Site)
		seen = append(seen, email)
	})
	front := pretend.Front(app, "sam@example.com")
	as := httptest.NewRequest(http.MethodGet, "/", nil)
	as.AddCookie(&http.Cookie{Name: "dev-as", Value: "alex@example.com"})
	front.ServeHTTP(httptest.NewRecorder(), as)
	front.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if len(seen) != 2 || seen[0] != "alex@example.com" || seen[1] != "sam@example.com" {
		t.Errorf("the app saw %q", seen)
	}
}

func TestNobodyOutsideIsCalled(t *testing.T) {
	t.Parallel()
	for _, address := range []string{"https://elsewhere.example/", "http://" + team + keysPath} {
		if resp, err := http.Get(address); err == nil {
			_ = resp.Body.Close()
			t.Errorf("%s was answered", address)
		}
	}
}
