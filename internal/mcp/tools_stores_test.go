package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const ann = "ann@example.test"

// storesRig is the tools over real sessions and the made-up Yandex; a linked ann delivers to her home.
type storesRig struct {
	yandex   *devyandex.Server
	h        http.Handler
	sessions *accounts.Sessions
	id       string
}

func newStoresRig(t *testing.T, link bool) *storesRig {
	t.Helper()
	made := devyandex.New()
	fake := httptest.NewServer(made)
	t.Cleanup(fake.Close)
	v, err := vault.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	store := accounts.New(v, t.TempDir(), 5)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := yandex.New("yandex.example.com", yandex.WithBaseURL(fake.URL), yandex.WithPace(1000, 1000))
	sessions := accounts.NewSessions(store, client, accounts.Config{Log: log})
	d := newDeps(t, testAccounts{sessions, store})
	r := &storesRig{yandex: made, h: handler(d, groups(false)), sessions: sessions, id: d.IDs.AccountID(ann)}
	if err := store.Create(r.id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if link {
		if err := sessions.LinkWithCookie(t.Context(), r.id, devyandex.SessionA, "", nil); err != nil {
			t.Fatal(err)
		}
		if err := sessions.ChooseAddress(t.Context(), r.id, "101"); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

type found struct {
	said    string
	isError bool
	out     findStoresOut
}

func (r *storesRig) find(t *testing.T, args string) found {
	t.Helper()
	code, body := call(t, r.h, proof(t, ann, access.MCP),
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"find_stores","arguments":`+args+`}}`)
	var a struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			Structured json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &a); err != nil || code != http.StatusOK || len(a.Result.Content) == 0 {
		t.Fatalf("%d %v: %.500s", code, err, body)
	}
	f := found{said: a.Result.Content[0].Text, isError: a.Result.IsError}
	if !f.isError {
		if err := json.Unmarshal(a.Result.Structured, &f.out); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f found) bySlug() map[string]storeOut {
	m := map[string]storeOut{}
	for _, s := range f.out.Stores {
		m[s.Slug] = s
	}
	return m
}

func TestFindStoresListsShopsAndRestaurantsThatDeliverToTheAddress(t *testing.T) {
	t.Parallel()
	got := newStoresRig(t, true).find(t, `{}`)
	stores := got.bySlug()
	for _, slug := range []string{"green_crate", "paper_lantern_north", "tin_kettle"} {
		s, ok := stores[slug]
		if !ok {
			t.Fatalf("%s is missing: %+v", slug, got.out)
		}
		if !strings.HasPrefix(s.Link, "https://yandex.example.com/") || !strings.HasSuffix(s.Link, "placeSlug="+slug) {
			t.Errorf("%s: link %q", slug, s.Link)
		}
		if s.Open == nil || s.Untrusted.Name == "" || s.Untrusted.DeliveryTime == "" {
			t.Errorf("%s: facts missing: %+v", slug, s)
		}
	}
	if want := fmt.Sprintf("Open now: %d; closed now: 1.", len(stores)-1); !strings.Contains(got.said, want) {
		t.Errorf("said %q, want %q in it", got.said, want)
	}
	if *stores["tin_kettle"].Open || !*stores["green_crate"].Open {
		t.Error("open and closed stores are told apart wrongly")
	}
	for _, never := range []string{"lavka_dev", "faraway_grill"} {
		if _, ok := stores[never]; ok {
			t.Errorf("%s is listed", never)
		}
	}
	if got.out.DeliveredTo.Name != "home" || strings.Contains(got.said, "home") {
		t.Errorf("address %q, said %q", got.out.DeliveredTo.Name, got.said)
	}
}

func TestFindStoresKeepsToTheKindAndSearchesByName(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t, true)
	for args, want := range map[string]struct{ has, lacks string }{
		`{"kind":"shop"}`:           {"green_crate", "paper_lantern_north"},
		`{"kind":"restaurant"}`:     {"paper_lantern_north", "green_crate"},
		`{"query":"Paper Lantern"}`: {"paper_lantern_north", "green_crate"},
	} {
		stores := r.find(t, args).bySlug()
		if _, ok := stores[want.has]; !ok {
			t.Errorf("%s: no %s in %v", args, want.has, stores)
		}
		if _, ok := stores[want.lacks]; ok {
			t.Errorf("%s: %s is listed", args, want.lacks)
		}
	}
	if got := r.find(t, `{"kind":"pharmacy"}`); !got.isError {
		t.Errorf("an unknown kind was accepted: %q", got.said)
	}
}

func TestOpenCountsKeepTheStoresNotSaidApart(t *testing.T) {
	t.Parallel()
	open, shut := true, false
	got := openCounts([]*bool{&open, &shut, nil, &open})
	if got != "Open now: 2; closed now: 1; not said: 1." {
		t.Errorf("%q", got)
	}
}

func TestSearchByWordsTellsAStoreThatDeliversLaterAsClosed(t *testing.T) {
	t.Parallel()
	got := newStoresRig(t, true).find(t, `{"query":"Tin Kettle"}`)
	s := got.bySlug()["tin_kettle"]
	if s.Open == nil || *s.Open || s.OpensAt == "" || s.ClosesAt != "" {
		t.Errorf("%+v", got.out)
	}
}

func TestFindStoresTellsAPersonWhoIsNotLinkedToLink(t *testing.T) {
	t.Parallel()
	if got := newStoresRig(t, false).find(t, `{}`); !got.isError || !strings.Contains(got.said, "Link your Yandex account at "+site) {
		t.Errorf("not linked: %q", got.said)
	}
}

func TestFindStoresTellsAPersonWhoseSignInEndedToLinkAgain(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t, true)
	r.yandex.AgeOut(devyandex.SessionA)
	if got := r.find(t, `{}`); !got.isError || !strings.Contains(got.said, "sign-in has expired") || !strings.Contains(got.said, site) {
		t.Errorf("said %q", got.said)
	}
}

func TestFindStoresAsksWhereToDeliverWhenSeveralAddressesAreSavedAndNoneIsChosen(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t, true)
	// Linking again clears the choice.
	if err := r.sessions.LinkWithCookie(t.Context(), r.id, devyandex.SessionA, "", nil); err != nil {
		t.Fatal(err)
	}
	got := r.find(t, `{}`)
	if !got.isError || !strings.Contains(got.said, "choose where deliveries go on the account page at "+site) {
		t.Errorf("said %q", got.said)
	}
}
