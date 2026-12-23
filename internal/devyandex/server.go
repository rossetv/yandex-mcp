// Package devyandex plays Yandex Eats' private web API, with a made-up city behind it, over HTTP.
// Only the development program and tests use it; nothing here ever reaches the real Yandex.
//
// The cart calls sit behind the same visitor rules as the real ones: a signed-in person's carts are
// theirs alone, and an anonymous visitor's hang off the PHPSESSID cookie.
package devyandex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"sync"
	"time"
)

// The Session_id cookies a new Server knows, and the Yandex login each one is for.
const (
	SessionA = "dev-session-a"
	SessionB = "dev-session-b"
	UserA    = "4000000001"
	UserB    = "4000000002"
)

// maxCalls is how many of the latest requests a Server remembers.
const maxCalls = 1000

// Yandex's line ids are numbers of 13 digits.
const firstLineID = 9223441000000

// routes is every call the Server answers, as http.ServeMux patterns. A file adds its calls from init.
var routes = map[string]handler{
	"POST /eats/v1/launch/v2/native": (*Server).launch,
	"GET /api/v3/user/addresses":     (*Server).addresses,
}

// handler answers one call. The Server's lock is held while it runs and while its answer is encoded.
type handler func(s *Server, c *call) (status int, answer any)

// call is the request a handler answers.
type call struct {
	r      *http.Request
	body   []byte
	person *person // nil for an anonymous visitor
	owner  string  // whose carts and orders these are
}

// decode reads the JSON body into v.
func (c *call) decode(v any) bool { return json.Unmarshal(c.body, v) == nil }

// Call is one request the Server received.
type Call struct {
	Method, Path, Query string // Query as it came, still encoded
	Header              http.Header
	Body                []byte
}

// Server is an http.Handler. All its methods are safe for concurrent use.
type Server struct {
	mux *http.ServeMux

	mu       sync.Mutex
	now      func() time.Time
	places   []*place
	people   map[string]*person // by Session_id
	agedOut  map[string]bool    // Session_id cookies
	carts    map[string]map[string]*cart
	seq      int
	failures map[string][]int // by path, in order
	calls    []Call
	counts   map[string]int

	checkout Checkout
	cards    map[string][]string // saved card ids by login, where not the usual one
	payment  Payment
	next     *nextOrder
	orders   []*order // oldest first
}

// New returns a Server with the made-up city and no carts.
func New() *Server {
	s := &Server{
		mux: http.NewServeMux(), now: time.Now, places: newWorld(), people: newPeople(), agedOut: map[string]bool{},
		carts: map[string]map[string]*cart{}, failures: map[string][]int{}, counts: map[string]int{},
		cards: map[string][]string{},
	}
	s.orders = pastOrders(s.places)
	for pattern, h := range routes {
		s.mux.Handle(pattern, s.answer(h))
	}
	s.mux.HandleFunc("GET /images/{number}/{name}", picture)
	s.mux.HandleFunc("GET /get-dev/{number}/{size}", shopPicture)
	return s
}

// SetClock replaces the clock that the Server's times come from.
func (s *Server) SetClock(now func() time.Time) { s.set(func() { s.now = now }) }

// AgeOut makes the Server treat this Session_id as an old one: its owner is answered as an
// anonymous visitor rather than refused.
func (s *Server) AgeOut(session string) { s.set(func() { s.agedOut[session] = true }) }

// FailNext makes the next call to path answer with status and nothing else. Calls queue up.
func (s *Server) FailNext(path string, status int) {
	s.set(func() { s.failures[path] = append(s.failures[path], status) })
}

// SellOut makes an item unavailable. itemID is a dish's number or a product's public_id.
func (s *Server) SellOut(slug, itemID string) {
	s.set(func() { s.mustItem(slug, itemID).soldOut = true })
}

// SellOutOption takes an option off a dish's menu and refuses it in a cart from then on.
func (s *Server) SellOutOption(slug, itemID string, optionID int64) {
	s.set(func() {
		for _, g := range s.mustItem(slug, itemID).groups {
			if o := g.option(optionID); o != nil {
				o.gone, o.soldOut = true, true
				return
			}
		}
		panic(fmt.Sprintf("devyandex: no option %d on %s at %s", optionID, itemID, slug))
	})
}

// SetPrice changes what an item costs, in tenge, and ends any discount on it.
func (s *Server) SetPrice(slug, itemID string, tenge int) {
	s.set(func() {
		it := s.mustItem(slug, itemID)
		it.price, it.promo = tenge, 0
	})
}

// CloseStore closes a restaurant or shop.
func (s *Server) CloseStore(slug string) {
	s.set(func() {
		p := s.place(slug)
		if p == nil {
			panic("devyandex: no place " + slug)
		}
		p.closed = true
	})
}

// Calls returns the latest requests received (at most 1000), in order.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Count is how many requests of this method and path the Server has received.
func (s *Server) Count(method, path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counts[method+" "+path]
}

func (s *Server) set(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *Server) place(slug string) *place {
	for _, p := range s.places {
		if p.slug == slug {
			return p
		}
	}
	return nil
}

func (s *Server) mustItem(slug, itemID string) *item {
	if p := s.place(slug); p != nil {
		for _, it := range p.items {
			if it.id(p) == itemID {
				return it
			}
		}
	}
	panic("devyandex: no item " + itemID + " at " + slug)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		send(w, http.StatusRequestEntityTooLarge, nil)
		return
	}
	s.mu.Lock()
	s.calls = append(s.calls, Call{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body})
	if len(s.calls) > maxCalls {
		s.calls = slices.Delete(s.calls, 0, len(s.calls)-maxCalls)
	}
	s.counts[r.Method+" "+r.URL.Path]++
	var status int
	if q := s.failures[r.URL.Path]; len(q) > 0 {
		status, s.failures[r.URL.Path] = q[0], q[1:]
	}
	s.mu.Unlock()

	if status != 0 {
		send(w, status, nil)
		return
	}
	if len(body) > 0 {
		if t, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); t != "application/json" {
			send(w, http.StatusBadRequest, encode(map[string]any{"code": "400", "err": "Invalid Content-Type, must be one of ['application/json']"}))
			return
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if _, pattern := s.mux.Handler(r); pattern == "" {
		send(w, http.StatusNotFound, nil)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// answer signs the visitor in from the cookies and runs h under the lock.
func (s *Server) answer(h handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, out := func() (int, []byte) {
			s.mu.Lock()
			defer s.mu.Unlock()
			body, _ := io.ReadAll(r.Body) // already in memory
			c := &call{r: r, body: body}
			visit := cookie(r, "PHPSESSID")
			if visit == "" {
				s.seq++
				visit = fmt.Sprintf("dev-visit-%d", s.seq)
			}
			http.SetCookie(w, &http.Cookie{Name: "PHPSESSID", Value: visit, Path: "/", HttpOnly: true, Secure: true})
			http.SetCookie(w, &http.Cookie{Name: "_yasc", Value: "dev-yasc-" + visit, Path: "/", Secure: true})
			c.owner = "visit:" + visit
			if session := cookie(r, "Session_id"); session != "" && !s.agedOut[session] {
				if c.person = s.people[session]; c.person == nil {
					return http.StatusUnauthorized, encode(map[string]any{"err": "Unauthorized"}) //nolint:misspell // wire text
				}
				c.owner = c.person.uid
			}
			status, answer := h(s, c)
			if status == cut {
				panic(http.ErrAbortHandler)
			}
			if answer == nil {
				return status, nil
			}
			return status, encode(answer)
		}()
		send(w, status, out)
	})
}

func cookie(r *http.Request, name string) string {
	if c, err := r.Cookie(name); err == nil {
		return c.Value
	}
	return ""
}

func encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // every answer is built from maps, slices and plain values
	}
	return b
}

func send(w http.ResponseWriter, status int, body []byte) {
	if body != nil {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (s *Server) launch(c *call) (int, any) {
	p := c.person
	if p == nil {
		return http.StatusOK, map[string]any{"profile_from_launch_enabled": false, "payload": map[string]any{}}
	}
	return http.StatusOK, map[string]any{"is_new_created_user": false, "payload": map[string]any{}, "profile": map[string]any{
		"passport_uid": p.uid, "eater_uuid": "dev-eater-" + p.uid, "name": p.name,
		"is_phone_number_exists": true, "is_email_exists": true,
	}}
}

func (s *Server) addresses(c *call) (int, any) {
	if c.person == nil {
		return signedOut()
	}
	return http.StatusOK, c.person.addresses
}
