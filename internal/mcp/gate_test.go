//go:build unported

package mcp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rossetv/yandex-mcp/internal/access"
)

func TestAFormRefusedByALimitSaysNothingChangedAndLeadsBack(t *testing.T) {
	t.Parallel()
	d := newDeps(t, &accountsFake{})
	l := NewLimit(d)
	for range callsInLine {
		_, _, forget := l.persons.join(d.IDs.AccountID("alex@example.com"))
		defer forget()
	}
	h := l.Handler(access.Site, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the form was let through") }))
	proof, err := pretend.Proof("alex@example.com", access.Site)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/limit", strings.NewReader("limit=20&currency=EUR"))
	req.Header.Set(access.Header, proof)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Errorf("got %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") || w.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("not one of the site's pages: %v", w.Header())
	}
	for _, want := range []string{"Nothing was changed", `href="/"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("no %q in %s", want, w.Body)
		}
	}
}
