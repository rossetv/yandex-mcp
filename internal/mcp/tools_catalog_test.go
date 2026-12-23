package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/access"
	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/devyandex"
	"github.com/rossetv/yandex-mcp/internal/images"
	"github.com/rossetv/yandex-mcp/internal/order"
	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const bob = "bob@example.test"

// shopRig is the tools over real sessions and the made-up Yandex, with ann and bob both linked.
type shopRig struct {
	yandex *devyandex.Server
	d      *Deps
	h      http.Handler
	// lost makes every write to a basket go unanswered and every reading of a basket after it fail.
	lost, wrote atomic.Bool
	// ahead is how far the ordering clock runs before the real one.
	ahead atomic.Int64
	hook  atomic.Pointer[func(http.ResponseWriter, *http.Request) bool]
}

// fakePictures gives a tiny picture for any address the real fetcher would accept.
type fakePictures struct{}

func (fakePictures) Allowed(u string) error { return images.ValidateURL(u) }

func (fakePictures) Fetch(context.Context, string) (images.Image, error) {
	return images.Image{Data: []byte("jpeg"), MIMEType: "image/jpeg"}, nil
}

func newShopRig(t *testing.T, opts ...yandex.ClientOption) *shopRig {
	t.Helper()
	r := &shopRig{yandex: devyandex.New()}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.lost.Load() && strings.Contains(req.URL.Path, "cart") {
			if strings.HasPrefix(req.URL.Path, "/api/v1/cart") {
				r.wrote.Store(true)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if r.wrote.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		if hook := r.hook.Load(); hook != nil && (*hook)(w, req) {
			return
		}
		r.yandex.ServeHTTP(w, req)
	}))
	t.Cleanup(fake.Close)
	v, err := vault.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	store := accounts.New(v, t.TempDir(), 5)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	client := yandex.New("yandex.example.com", append(opts, yandex.WithBaseURL(fake.URL), yandex.WithPace(1000, 1000))...)
	sessions := accounts.NewSessions(store, client, accounts.Config{Log: log})
	r.d = newDeps(t, testAccounts{sessions, store})
	r.d.Orders = &order.Placer{Attempts: store, OrderingOff: true}
	r.d.Pictures = fakePictures{}
	r.h = handler(r.d, groups(false))
	for email, who := range map[string]struct{ cookie, address string }{ann: {devyandex.SessionA, "101"}, bob: {devyandex.SessionB, "201"}} {
		id := r.d.IDs.AccountID(email)
		if err := store.Create(id, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := sessions.LinkWithCookie(t.Context(), id, who.cookie, "", nil); err != nil {
			t.Fatal(err)
		}
		if err := sessions.ChooseAddress(t.Context(), id, who.address); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

type reply struct {
	said     string
	isError  bool
	raw      []byte // the structured content
	pictures int
}

func (r *shopRig) tool(t *testing.T, email, name, args string) reply {
	t.Helper()
	code, body := call(t, r.h, proof(t, email, access.MCP),
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+name+`","arguments":`+args+`}}`)
	var a struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Structured json.RawMessage `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &a); err != nil || code != http.StatusOK || len(a.Result.Content) == 0 {
		t.Fatalf("%d %v: %.500s", code, err, body)
	}
	got := reply{said: a.Result.Content[0].Text, isError: a.Result.IsError, raw: a.Result.Structured}
	for _, c := range a.Result.Content {
		if c.Type == "image" {
			got.pictures++
		}
	}
	return got
}

// ask calls a tool for ann that must succeed, and decodes its answer.
func ask[T any](t *testing.T, r *shopRig, name, args string) (T, reply) {
	t.Helper()
	got := r.tool(t, ann, name, args)
	var out T
	if got.isError {
		t.Fatalf("%s %s: %s", name, args, got.said)
	}
	if err := json.Unmarshal(got.raw, &out); err != nil {
		t.Fatal(err)
	}
	return out, got
}

// trusted gives every text of an answer that is not marked as written by strangers.
func trusted(t *testing.T, got reply) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(got.raw, &v); err != nil {
		t.Fatal(err)
	}
	var strip func(any) any
	strip = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			delete(x, "untrusted")
			delete(x, "delivered_to")
			for k := range x {
				x[k] = strip(x[k])
			}
		case []any:
			for i := range x {
				x[i] = strip(x[i])
			}
		}
		return v
	}
	rest, err := json.Marshal(strip(v))
	if err != nil {
		t.Fatal(err)
	}
	return got.said + string(rest)
}

// wantUnmarked fails when text a store wrote is in the answer outside the untrusted parts.
func wantUnmarked(t *testing.T, got reply, words ...string) {
	t.Helper()
	outside := trusted(t, got)
	for _, w := range words {
		if !bytes.Contains(got.raw, []byte(w)) {
			t.Errorf("the answer does not hold %q at all: %s", w, got.raw)
		}
		if strings.Contains(outside, w) {
			t.Errorf("%q is not marked untrusted: %s", w, outside)
		}
	}
}

func byName(items []itemOut) map[string]itemOut {
	m := map[string]itemOut{}
	for _, it := range items {
		m[it.Untrusted.Name] = it
	}
	return m
}

func TestSearchItemsAnswersAWholeListForAShop(t *testing.T) {
	t.Parallel()
	out, got := ask[searchItemsOut](t, newShopRig(t), "search_items",
		`{"store":"green_crate","searches":["milk","apples","crispbread","tea blend"],"limit":3}`)
	if len(out.Results) != 4 || out.Kind != yandex.KindShop {
		t.Fatalf("%+v", out)
	}
	milk := byName(out.Results[0].Items)["Whole milk"]
	if milk.Price.Amount != "560.00" || milk.ID == "" || !milk.InStock || milk.Stock == nil || milk.ByWeight == nil || *milk.ByWeight || milk.HasChoices == nil || *milk.HasChoices {
		t.Errorf("milk %+v", milk)
	}
	if a := byName(out.Results[1].Items)["Red apples"]; a.ByWeight == nil || !*a.ByWeight || a.GramsPerStep != 500 || a.PricePerKg == nil {
		t.Errorf("apples %+v", a)
	}
	if c := byName(out.Results[2].Items)["Rye crispbread"]; c.InStock {
		t.Errorf("sold out crispbread %+v", c)
	}
	tea := out.Results[3]
	if len(tea.Items) != 3 || !tea.Cut || tea.Matches <= 3 || !strings.Contains(got.said, "cut to the best") || out.Results[0].Cut {
		t.Errorf("tea: cut %v of %d, said %q", tea.Cut, tea.Matches, got.said)
	}
	wantUnmarked(t, got, "Whole milk", "Red apples", "500 g")
}

// false would read as a promise that anyone may buy it.
func TestSearchItemsSaysAnItemIsAgeRestrictedOnlyWhenYandexDoes(t *testing.T) {
	t.Parallel()
	out, got := ask[searchItemsOut](t, newShopRig(t), "search_items", `{"store":"green_crate","searches":["milk","lager"]}`)
	if beer := byName(out.Results[1].Items)["Lager beer"]; !beer.Restricted {
		t.Errorf("beer %+v", beer)
	}
	if strings.Contains(string(got.raw), `"age_restricted":false`) {
		t.Errorf("%s", got.raw)
	}
}

func TestSearchItemsSaysWhichDishesNeedAChoice(t *testing.T) {
	t.Parallel()
	out, _ := ask[searchItemsOut](t, newShopRig(t), "search_items", `{"store":"paper_lantern_north","searches":["lunch set","jasmine"]}`)
	if out.Kind != yandex.KindRestaurant {
		t.Fatalf("kind %q", out.Kind)
	}
	set, tea := out.Results[0].Items[0], out.Results[1].Items[0]
	if set.ID != "1002" || !*set.HasChoices || !set.MustChoose || *tea.HasChoices || tea.MustChoose {
		t.Errorf("set %+v tea %+v", set, tea)
	}
}

func TestSearchItemsRefusesAnUnknownStoreAndTooManySearches(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	if got := r.tool(t, ann, "search_items", `{"store":"no_such_store","searches":["milk"]}`); !got.isError || !strings.Contains(got.said, "find_stores") {
		t.Errorf("unknown store: %q", got.said)
	}
	many := `"milk"` + strings.Repeat(`,"milk"`, maxSearches)
	if got := r.tool(t, ann, "search_items", `{"store":"green_crate","searches":[`+many+`]}`); !got.isError {
		t.Errorf("too many searches: %q", got.said)
	}
}

func TestSearchItemsOutOfTimeKeepsTheFinishedSearches(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(`"slow`)) {
			<-req.Context().Done()
			return
		}
		r.yandex.ServeHTTP(w, req)
	}))
	t.Cleanup(hang.Close)
	d := *r.d
	store := accounts.New(d.IDs.(*vault.Vault), t.TempDir(), 5)
	client := yandex.New("yandex.example.com", yandex.WithBaseURL(hang.URL), yandex.WithPace(1000, 1000))
	sessions := accounts.NewSessions(store, client, accounts.Config{Log: d.Log})
	d.Accounts = testAccounts{sessions, store}
	if err := store.Create("acct", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := sessions.LinkWithCookie(t.Context(), "acct", devyandex.SessionB, "", nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), answerMargin+200*time.Millisecond)
	t.Cleanup(cancel)
	// Three slow ones fill every place, so the last search is never started.
	out, said, err := searchItems(ctx, &Call{ID: "acct", d: &d},
		searchItemsIn{Store: "blue_door", Searches: []string{"milk", "slow1", "slow2", "slow3", "bread"}})
	if err != nil {
		t.Fatal(err)
	}
	results := out.(searchItemsOut).Results
	if results[0].Problem != "" || len(results[0].Items) == 0 || !strings.Contains(said, "partial") {
		t.Fatalf("%q %+v", said, results)
	}
	for _, res := range results[1:] {
		if res.Problem != notInTime {
			t.Errorf("%+v", res)
		}
	}
}

func TestSearchAllStoresListsEachStoresMatchesWithoutClaimingToBeComplete(t *testing.T) {
	t.Parallel()
	out, got := ask[searchAllOut](t, newShopRig(t), "search_all_stores", `{"query":"milk"}`)
	prices := map[string]string{}
	for _, s := range out.Stores {
		if !strings.Contains(s.Link, "yandex.example.com") || len(s.Items) == 0 {
			t.Errorf("%+v", s)
			continue
		}
		prices[s.Slug] = s.Items[0].Price.Amount
	}
	if prices["green_crate"] != "560.00" || prices["blue_door"] != "520.00" || prices["lavka_dev"] != "" {
		t.Errorf("prices %v", prices)
	}
	if strings.Contains(string(got.raw), "sold_by_weight") {
		t.Errorf("the search across stores does not say what is weighed: %s", got.raw)
	}
	if !strings.Contains(got.said, "not proof") {
		t.Errorf("said %q", got.said)
	}
	wantUnmarked(t, got, "Whole milk", "Green Crate Market")
	if !strings.Contains(got.said, "Open now: ") {
		t.Errorf("said %q, without how many are open now", got.said)
	}
}

func TestGetItemImagesAttachesTheDishesPicturesAndNamesUnknownIds(t *testing.T) {
	t.Parallel()
	out, got := ask[itemImagesOut](t, newShopRig(t), "get_item_images", `{"store":"paper_lantern_north","item_ids":["1002","1003","99999"]}`)
	if got.pictures != 2 || len(out.Pictures) != 2 || !out.Pictures[0].Shown || !strings.HasPrefix(out.Pictures[0].Link, "https://") {
		t.Errorf("%d attached, %+v", got.pictures, out)
	}
	if len(out.NotFound) != 1 || out.NotFound[0] != "99999" {
		t.Errorf("not found %v", out.NotFound)
	}
	wantUnmarked(t, got, "Lunch set")
}

func TestOnlyWhatAnAnswerListedIsKept(t *testing.T) {
	t.Parallel()
	for tool, args := range map[string]string{
		"search_items":      `{"store":"green_crate","searches":["tea blend"],"limit":2}`,
		"search_all_stores": `{"query":"tea blend","kind":"shop"}`,
	} {
		r := newShopRig(t)
		if got := r.tool(t, ann, tool, args); got.isError {
			t.Fatal(got.said)
		}
		listed, unlisted := "00000000-0000-4000-8000-000000006000", "00000000-0000-4000-8000-000000006100"
		out, _ := ask[itemImagesOut](t, r, "get_item_images", `{"store":"green_crate","item_ids":["`+listed+`","`+unlisted+`"]}`)
		if len(out.Pictures) != 1 || out.Pictures[0].ID != listed || len(out.NotFound) != 1 {
			t.Errorf("%s: %+v", tool, out)
		}
	}
}

func TestARestaurantsMenuIsReadOnceForAWholeListOfSearches(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	out, _ := ask[searchItemsOut](t, r, "search_items", `{"store":"paper_lantern_north","searches":["lunch set","jasmine","ramen"]}`)
	for _, res := range out.Results {
		if len(res.Items) != 1 || res.Problem != "" {
			t.Errorf("%+v", res)
		}
	}
	if n := r.yandex.Count("GET", "/api/v2/menu/retrieve/paper_lantern_north"); n != 1 {
		t.Errorf("the menu was read %d times", n)
	}
}

func TestSearchItemsStopsAtARobotCheckOrA429(t *testing.T) {
	t.Parallel()
	for name, answer := range map[string]func(http.ResponseWriter){
		"captcha": func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"type":"captcha"}`) },
		"429":     func(w http.ResponseWriter) { w.WriteHeader(http.StatusTooManyRequests) },
	} {
		r := newShopRig(t)
		refused := make(chan struct{})
		var once sync.Once
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			body, _ := io.ReadAll(req.Body)
			req.Body = io.NopCloser(bytes.NewReader(body))
			switch {
			case bytes.Contains(body, []byte(`"robot`)):
				answer(w)
				once.Do(func() { close(refused) })
				return
			case bytes.Contains(body, []byte(`"slow`)):
				<-refused
				time.Sleep(20 * time.Millisecond)
			}
			r.yandex.ServeHTTP(w, req)
		}))
		t.Cleanup(front.Close)
		d := *r.d
		store := accounts.New(d.IDs.(*vault.Vault), t.TempDir(), 5)
		client := yandex.New("yandex.example.com", yandex.WithBaseURL(front.URL), yandex.WithPace(1000, 1000))
		sessions := accounts.NewSessions(store, client, accounts.Config{Log: d.Log})
		d.Accounts = testAccounts{sessions, store}
		if err := store.Create("acct", time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := sessions.LinkWithCookie(t.Context(), "acct", devyandex.SessionB, "", nil); err != nil {
			t.Fatal(err)
		}
		out, said, err := searchItems(t.Context(), &Call{ID: "acct", d: &d},
			searchItemsIn{Store: "blue_door", Searches: []string{"milk", "robot", "slow1", "slow2", "bread", "eggs"}})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		results := out.(searchItemsOut).Results
		if results[0].Problem != "" || len(results[0].Items) == 0 || !strings.Contains(said, "not made") {
			t.Errorf("%s: %q %+v", name, said, results[0])
		}
		for _, i := range []int{1, 4, 5} {
			if results[i].Problem != notMade {
				t.Errorf("%s: %+v", name, results[i])
			}
		}
	}
}

func TestSearchItemsFindsADishByAChoiceAndSaysItIsOnlyAChoice(t *testing.T) {
	t.Parallel()
	out, got := ask[searchItemsOut](t, newShopRig(t), "search_items",
		`{"store":"paper_lantern_north","searches":["chicken noodles","lunch set","shashlik"]}`)
	if len(out.Results[0].Items) != 1 {
		t.Fatalf("chicken noodles: %+v", out.Results[0])
	}
	byChoice, byName := out.Results[0].Items[0], out.Results[1].Items[0]
	if byChoice.ID != "1002" || !byChoice.ChoiceOnly || !slices.Equal(byChoice.Untrusted.Choices, []string{"Chicken noodles"}) {
		t.Errorf("by a choice: %+v", byChoice)
	}
	if byName.ChoiceOnly || len(byName.Untrusted.Choices) != 0 {
		t.Errorf("by its name: %+v", byName)
	}
	wantAll(t, got.said, "only by a choice inside the dish", "1 search(es) found nothing", "no name, description or choice",
		"Russian or Kazakh", "shorter", "Do not tell the person")
}

func TestSearchAllStoresSaysThatItsPricesLeaveOutTheCharges(t *testing.T) {
	t.Parallel()
	_, got := ask[searchAllOut](t, newShopRig(t), "search_all_stores", `{"query":"milk"}`)
	wantAll(t, got.said, "item prices alone", "delivery", "service fee", "minimum")
}

// on has f answer a request to Yandex, or let it through by returning false.
func (r *shopRig) on(f func(w http.ResponseWriter, req *http.Request) bool) { r.hook.Store(&f) }

// editCart rewrites the baskets Yandex answers with.
func (r *shopRig) editCart(edit func(cart map[string]any)) {
	r.on(func(w http.ResponseWriter, req *http.Request) bool {
		if req.URL.Path != "/eats/v1/cart/v2/full-carts" {
			return false
		}
		rec := httptest.NewRecorder()
		r.yandex.ServeHTTP(rec, req)
		var out map[string]map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			panic(err)
		}
		edit(out["cart"])
		_ = json.NewEncoder(w).Encode(out)
		return true
	})
}

func TestSearchItemsWithNoWordsGivesARestaurantsMenu(t *testing.T) {
	t.Parallel()
	r := newShopRig(t)
	out, got := ask[searchItemsOut](t, r, "search_items", `{"store":"`+north+`"}`)
	if len(out.Menu) < 2 || out.Menu[0].Untrusted.Name == "" || len(out.Menu[0].Dishes) == 0 ||
		out.Menu[0].Dishes[0].Untrusted.Name == "" || out.Menu[0].Dishes[0].Price.Amount == "" {
		t.Fatalf("%s %+v", got.said, out.Menu)
	}
	wantUnmarked(t, got, out.Menu[0].Untrusted.Name, out.Menu[0].Dishes[0].Untrusted.Name)
	one, _ := ask[searchItemsOut](t, r, "search_items", `{"store":"`+north+`","category":"`+out.Menu[1].Untrusted.Name+`"}`)
	if len(one.Menu) != 1 || one.Menu[0].Untrusted.Name != out.Menu[1].Untrusted.Name {
		t.Errorf("%+v", one.Menu)
	}
	for name, args := range map[string]string{
		"a shop":               `{"store":"green_crate"}`,
		"no such category":     `{"store":"` + north + `","category":"made up"}`,
		"a category and words": `{"store":"` + north + `","category":"made up","searches":["tea"]}`,
	} {
		if got := r.tool(t, ann, "search_items", args); !got.isError {
			t.Errorf("%s: %s", name, got.said)
		}
	}
}

func TestALongMenuIsCutAndSaysSo(t *testing.T) {
	t.Parallel()
	sections := []yandex.MenuSection{{Name: "Soups", Items: make([]yandex.Item, maxMenuDishes)}, {Name: "Teas", Items: make([]yandex.Item, 2)}}
	for _, s := range sections {
		for i := range s.Items {
			s.Items[i].Price = yandex.Money{Amount: 100, Currency: "KZT"}
		}
	}
	menu, cut, err := menuViews(sections)
	if err != nil || cut != 2 || len(menu) != 2 || len(menu[0].Dishes) != maxMenuDishes || len(menu[1].Dishes) != 0 {
		t.Error(err, cut, len(menu))
	}
}
