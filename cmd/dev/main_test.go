package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/vault"
)

func start(t *testing.T, ordering bool) *httptest.Server {
	t.Helper()
	fake := httptest.NewServer(devyandex.New())
	t.Cleanup(fake.Close)
	dir := t.TempDir()
	if err := vault.GenerateKeyFile(dir + "/key"); err != nil {
		t.Fatal(err)
	}
	h, err := build(options{site: "http://127.0.0.1", yandexURL: fake.URL, dataDir: dir, keyFile: dir + "/key", ordering: ordering})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func do(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	// build puts the pretend Access in the default transport, so the test brings its own.
	c := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestTheSiteAndMCPAnswerForTheMadeUpPerson(t *testing.T) {
	srv := start(t, false)
	if code, body := do(t, "GET", srv.URL+"/", ""); code != 200 || !strings.Contains(body, "sam@example.com") {
		t.Fatalf("site: %d %.200s", code, body)
	}
	if code, body := do(t, "POST", srv.URL+"/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`); code != 200 || !strings.Contains(body, "serverInfo") { //nolint:misspell // protocol method name
		t.Fatalf("hello: %d %.200s", code, body)
	}
	if code, body := do(t, "POST", srv.URL+"/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); code != 200 || !strings.Contains(body, "find_stores") {
		t.Fatalf("tools/list: %d %.300s", code, body)
	}
}

func post(t *testing.T, url, form string, header map[string]string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	c := &http.Client{Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestTheStateControlShowsThePagesFourStates(t *testing.T) {
	srv := start(t, true)
	for _, c := range []struct{ to, has string }{
		{"linked", `action="/card"`},
		{"unlinked", "Session_id"},
		{"waiting", "Green Crate Market"},
		{"expired", "expired"},
		{"linked", `action="/card"`},
	} {
		if code := post(t, srv.URL+"/dev/state", "to="+c.to, nil); code != http.StatusSeeOther {
			t.Fatalf("%s: %d", c.to, code)
		}
		if _, page := do(t, "GET", srv.URL+"/", ""); !strings.Contains(page, c.has) {
			t.Errorf("the page for %s lacks %q", c.to, c.has)
		}
	}
	if code := post(t, srv.URL+"/dev/state", "to=nonsense", nil); code != http.StatusBadRequest {
		t.Errorf("a made-up state got %d", code)
	}
}

func TestTheWaitingPageNamesTheCardOfTheOrder(t *testing.T) {
	srv := start(t, true)
	post(t, srv.URL+"/dev/state", "to=waiting", nil)
	if _, page := do(t, "GET", srv.URL+"/", ""); !strings.Contains(page, "Card •• 0001") {
		t.Error("the waiting page names no card")
	}
}

func TestTheStoresAreTheMadeUpOnesAndTheirLinksResolveNowhere(t *testing.T) {
	srv := start(t, false)
	code, body := do(t, "POST", srv.URL+"/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_stores","arguments":{}}}`)
	if code != 200 || !strings.Contains(body, "green_crate") || !strings.Contains(body, "https://eda.yandex.invalid/") {
		t.Fatalf("%d %.500s", code, body)
	}
}

func TestAHostThatIsNotLocalIsRefused(t *testing.T) {
	for _, u := range []string{"https://eda.yandex.kz", "http://eda.yandex.kz", "http://192.0.2.1:80", "http://localhost.example.com", ""} {
		if _, err := build(options{yandexURL: u}); err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Errorf("%q: %v", u, err)
		}
	}
}

func TestAnotherWebPageCannotChangeTheState(t *testing.T) {
	srv := start(t, false)
	_, linked := do(t, "GET", srv.URL+"/", "")
	if code, _ := do(t, "GET", srv.URL+"/dev/state?to=expired", ""); code == http.StatusSeeOther {
		t.Error("a link or an image tag can change the state")
	}
	if code := post(t, srv.URL+"/dev/state", "to=expired", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}); code != http.StatusForbidden {
		t.Errorf("a post from another site got %d", code)
	}
	if _, page := do(t, "GET", srv.URL+"/", ""); page != linked {
		t.Error("the state changed")
	}
}

func TestOnlyALoopbackAddressIsServed(t *testing.T) {
	if err := run(t.Context(), "0.0.0.0:0", "", "", false); err == nil {
		t.Fatal("a public address must be refused")
	}
}
