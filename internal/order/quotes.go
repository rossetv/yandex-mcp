// Package order prepares an order for a person to agree to and keeps the single-use codes that
// later place it.
package order

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rossetv/yandex-mcp/internal/accounts"
	"github.com/rossetv/yandex-mcp/internal/shop"
	"github.com/rossetv/yandex-mcp/internal/yandex"
)

const (
	// DefaultTTL is how long a code can be used after it is made.
	DefaultTTL = 5 * time.Minute
	// MaxLive is how many unused, unexpired codes one account can hold; the oldest go first.
	MaxLive = 5
	// maxKept bounds all entries of one account, used ones included.
	maxKept = 20
	// usedKept is how long a used code goes on answering with its first outcome.
	usedKept = time.Hour
)

var (
	// ErrUnknown means no such code for this account; it may never have existed or been dropped.
	ErrUnknown = errors.New("order: that code is not known; prepare the order again")
	// ErrMismatch means the store or total is not what the code was made for. The code is not spent, so it still works
	// with the right store and total; the message tells the person to prepare again, which is also safe.
	ErrMismatch = errors.New("order: the store or total is not the one that was shown; prepare the order again")
	// ErrChanged is matched by the error that says what is no longer as it was shown. The code is spent.
	ErrChanged = errors.New("order: the order changed; prepare the order again")
)

// changedError says what differs from what the person agreed to.
type changedError struct{ what []string }

func (e *changedError) reason() string {
	return "what was agreed to has changed (" + strings.Join(e.what, ", ") + ")"
}

func (e *changedError) Error() string {
	return VerbPlace + ": " + e.reason() + ", so nothing was sent. " + prepareAgain
}

func (e *changedError) Is(target error) bool { return target == ErrChanged }

// Quote is everything a person agrees to, and everything placing the order needs.
type Quote struct {
	Code      string
	Account   string
	Store     string // its slug
	StoreName string
	Bill      shop.Bill    // the basket with Yandex's bill for it
	Total     yandex.Money // Offer.Total: what the person agrees to and place_order names
	Offer     yandex.Offer // the offer the order takes: its total, hold, card and speed
	// Other is the offer at the other speed, to show its price; nil when it is not offered.
	Other           *yandex.Offer
	Address         yandex.Address
	Acknowledgments []string // what Yandex requires the person to accept, and age checks
	Warnings        []string // what today's menu says of the lines
	Expires         time.Time
	// Earlier names an order placed at the store within the last day; it is not kept.
	Earlier string
	// placed holds the keys of the attempts at the store that the record showed as placed before the
	// order was priced: an order it does not name went through without the person knowing of it.
	placed []string
	terms  terms
}

// terms is what must still be equal when the order is placed.
type terms struct {
	Cart       string
	Lines      string // accounts.LinesFingerprint
	LineTotals []yandex.Money
	RequestID  string
	Total      yandex.Money
	Hold       yandex.Money
	Speed      yandex.Speed
	Card       string
	Address    string // the whole object that is sent
	Agreements []string
	Phone      string
	AtDoor     bool
	Login      string
}

func termsOf(cart yandex.Cart, o yandex.Offer, a yandex.Address) terms {
	t := terms{
		Cart: cart.ID, Lines: accounts.LinesFingerprint(cart.Lines), RequestID: o.RequestID, Total: o.Total, Hold: o.Hold,
		Speed: o.Speed, Card: o.CardID, Address: string(a.Full), Phone: o.Phone, AtDoor: o.LeaveAtDoorVisible, Login: a.LoginKey,
	}
	for _, l := range cart.Lines {
		t.LineTotals = append(t.LineTotals, l.Total)
	}
	slices.SortFunc(t.LineTotals, func(x, y yandex.Money) int { return int(x.Amount - y.Amount) })
	for _, g := range o.Agreements {
		if g.Required {
			// The whole text, as Text is cut and may not show a change.
			whole := sha256.Sum256([]byte(g.Whole))
			t.Agreements = append(t.Agreements, g.ID+"\x00"+g.Text+"\x00"+string(whole[:]))
		}
	}
	slices.Sort(t.Agreements)
	return t
}

// changes names what differs between what was shown and what is there now.
func (t terms) changes(now terms) []string {
	var out []string
	for _, c := range []struct {
		differs bool
		what    string
	}{
		{t.Login != now.Login, "the Yandex login"},
		{t.Cart != now.Cart, "the basket"},
		{t.Lines != now.Lines, "the basket's lines or choices"},
		{!slices.Equal(t.LineTotals, now.LineTotals), "a line's price"},
		{t.Total != now.Total, "the total"},
		{t.Hold != now.Hold, "the amount the bank is to hold"},
		{t.Card != now.Card, "the card"},
		{t.Speed != now.Speed, "the delivery speed"},
		{t.Address != now.Address, "the delivery address"},
		{!slices.Equal(t.Agreements, now.Agreements), "what has to be accepted"},
		{t.Phone != now.Phone, "the phone number"},
		{t.AtDoor != now.AtDoor, "the delivery options"},
	} {
		if c.differs {
			out = append(out, c.what)
		}
	}
	// The offer's id changes with its amounts and card, which are then what is worth naming.
	if len(out) == 0 && t.RequestID != now.RequestID {
		out = append(out, "Yandex's offer")
	}
	return out
}

type entry struct {
	q       Quote
	created time.Time
	used    bool
	outcome any
}

// Quotes holds the codes in memory. It is bounded: expired codes are dropped whenever it is used,
// and an account holds a few at a time.
type Quotes struct {
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// TTL is how long a code lasts; DefaultTTL when zero.
	TTL time.Duration

	mu      sync.Mutex
	entries map[string]*entry
}

func (s *Quotes) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Quotes) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}
	return DefaultTTL
}

var codeEnc = base32.StdEncoding.WithPadding(base32.NoPadding)

// Add gives the quote a fresh random code and an expiry, stores it and returns it.
func (s *Quotes) Add(q Quote) (Quote, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Quote{}, err
	}
	now := s.now()
	q.Code = codeEnc.EncodeToString(raw[:])
	q.Expires = now.Add(s.ttl())

	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(now)
	if s.entries == nil {
		s.entries = map[string]*entry{}
	}
	s.entries[q.Code] = &entry{q: q, created: now}
	s.limit(q.Account)
	return q, nil
}

// prune drops what can no longer be used or answered. The caller holds the lock.
func (s *Quotes) prune(now time.Time) {
	for c, e := range s.entries {
		if (e.used && now.After(e.created.Add(usedKept))) || (!e.used && !now.Before(e.q.Expires)) {
			delete(s.entries, c)
		}
	}
}

// limit keeps one account within its caps, dropping the oldest. The caller holds the lock.
func (s *Quotes) limit(account string) {
	var all, live []*entry
	for _, e := range s.entries {
		if e.q.Account != account {
			continue
		}
		all = append(all, e)
		if !e.used {
			live = append(live, e)
		}
	}
	drop := func(es []*entry, keep int) {
		if len(es) <= keep {
			return
		}
		sort.Slice(es, func(i, j int) bool { return es[i].created.Before(es[j].created) })
		for _, e := range es[:len(es)-keep] {
			delete(s.entries, e.q.Code)
		}
	}
	drop(live, MaxLive)
	all = all[:0]
	for _, e := range s.entries {
		if e.q.Account == account {
			all = append(all, e)
		}
	}
	drop(all, maxKept)
}

// Len is how many codes are held, for tests and metrics.
func (s *Quotes) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// Taken is the result of Take.
type Taken struct {
	Quote Quote
	// Used is set when the code was spent before; Prior is then what its first use recorded, nil
	// while that is not known yet. A used code never places another order.
	Used  bool
	Prior any
	s     *Quotes
}

// Record keeps what happened to the order, so a later use of the code can return it. It does
// nothing on a code that was already used before this Take.
func (t Taken) Record(outcome any) {
	if t.Used {
		return
	}
	t.s.mu.Lock()
	defer t.s.mu.Unlock()
	if e := t.s.entries[t.Quote.Code]; e != nil {
		e.outcome = outcome
	}
}

// Find gives the quote of a code without spending it. used is set when it was spent, and prior is then
// what its first use recorded. A code asked for at another store than it was made for is ErrMismatch,
// as is a total other than the one shown on an unused one.
func (s *Quotes) Find(account, code, store string, total yandex.Money) (q Quote, used bool, prior any, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(s.now())
	e, err := s.lookup(account, code, store, total)
	if err != nil {
		return Quote{}, false, nil, err
	}
	return e.q, e.used, e.outcome, nil
}

// lookup finds the entry for a code. The caller holds the lock.
func (s *Quotes) lookup(account, code, store string, total yandex.Money) (*entry, error) {
	e := s.entries[code]
	switch {
	case e == nil || e.q.Account != account:
		return nil, ErrUnknown
	case e.q.Store != store || !e.used && e.q.Total != total:
		return nil, ErrMismatch
	}
	return e, nil
}

// DropStore drops the account's unused codes for the store; used ones go on answering.
func (s *Quotes) DropStore(account, storeID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c, e := range s.entries {
		if e.q.Account == account && e.q.Store == storeID && !e.used {
			delete(s.entries, c)
		}
	}
}

// Take spends the code. It checks that the code belongs to the account, is fresh and was made for
// this store and total, and that now (read just before) is what was shown. A code that is already
// used gives its first outcome, if it is for this store. A wrong store or total leaves the code
// usable; anything changed spends it, so the order must be prepared again.
func (s *Quotes) Take(account, code, store string, total yandex.Money, now terms) (Taken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(s.now())
	e, err := s.lookup(account, code, store, total)
	if err != nil {
		return Taken{}, err
	}
	if e.used {
		return Taken{Quote: e.q, Used: true, Prior: e.outcome, s: s}, nil
	}
	e.used = true
	if what := e.q.terms.changes(now); len(what) > 0 {
		changed := &changedError{what}
		e.outcome = changed.reason()
		return Taken{}, changed
	}
	return Taken{Quote: e.q, s: s}, nil
}
