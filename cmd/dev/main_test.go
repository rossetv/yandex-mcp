//go:build unported

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/devwolt"
	"github.com/rossetv/yandex-mcp/internal/vault"
)

func start(t *testing.T) *httptest.Server {
	t.Helper()
	wolt := httptest.NewServer(devwolt.New(devwolt.Options{}))
	t.Cleanup(wolt.Close)
	dir := t.TempDir()
	if err := vault.GenerateKeyFile(dir + "/key"); err != nil {
		t.Fatal(err)
	}
	h, err := build(options{site: "http://127.0.0.1", woltURL: wolt.URL, dataDir: dir, keyFile: dir + "/key"})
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
	srv := start(t)
	if code, body := do(t, "GET", srv.URL+"/", ""); code != 200 || !strings.Contains(body, "sam@example.com") {
		t.Fatalf("site: %d %.200s", code, body)
	}
	if code, body := do(t, "POST", srv.URL+"/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`); code != 200 || !strings.Contains(body, "serverInfo") { //nolint:misspell // protocol method name
		t.Fatalf("hello: %d %.200s", code, body)
	}
	if code, body := do(t, "POST", srv.URL+"/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`); code != 200 || !strings.Contains(body, "search_items") {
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

func TestTheStateControlChangesWhatTheSiteShows(t *testing.T) {
	srv := start(t)
	_, linked := do(t, "GET", srv.URL+"/", "")
	for _, to := range []string{"not-linked", "expired"} {
		if code := post(t, srv.URL+"/dev/state", "to="+to, nil); code != http.StatusSeeOther {
			t.Fatalf("%s: %d", to, code)
		}
		if _, page := do(t, "GET", srv.URL+"/", ""); page == linked {
			t.Errorf("the page for %s is the page for linked", to)
		}
	}
	if code := post(t, srv.URL+"/dev/state", "to=nonsense", nil); code != http.StatusBadRequest {
		t.Errorf("a made-up state got %d", code)
	}
}

func TestAnotherWebPageCannotChangeTheState(t *testing.T) {
	srv := start(t)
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
