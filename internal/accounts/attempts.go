package accounts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/rossetv/yandex-mcp/internal/yandex"
)

// AttemptState is how far an order attempt got.
type AttemptState string

const (
	AttemptSending AttemptState = "sending"
	// AttemptWaiting is an order that exists and is not yet paid: the bank may be asking the person.
	AttemptWaiting AttemptState = "waiting"
	AttemptPlaced  AttemptState = "placed"
	AttemptFailed  AttemptState = "failed"
	AttemptUnknown AttemptState = "unknown"
)

// moves are the changes of state an attempt may make; placed and failed are final.
var moves = map[AttemptState][]AttemptState{
	AttemptSending: {AttemptWaiting, AttemptFailed, AttemptUnknown},
	AttemptWaiting: {AttemptPlaced, AttemptFailed, AttemptUnknown},
	AttemptUnknown: {AttemptWaiting, AttemptPlaced, AttemptFailed},
}

// Attempt is one try at placing an order. It lives in the account record so a
// restart cannot forget a purchase that may have gone through.
type Attempt struct {
	Key   string `json:"key"` // AttemptKey of the order code
	Store string `json:"store"`
	// StoreName is the store's name as the person saw it, for telling them which order is unsettled.
	StoreName string       `json:"store_name,omitempty"`
	Total     yandex.Money `json:"total"`
	BasketID  string       `json:"basket_id,omitempty"` // the Yandex Eats basket the order was made from
	// CardLabel names the card the order was placed with, in the words Yandex Eats shows.
	CardLabel string `json:"card_label,omitempty"`
	// Lines is the LinesFingerprint of what was ordered, so that the basket can be told apart later.
	Lines string `json:"lines,omitempty"`
	// BasketPending is set on a placed attempt while its basket is not known to be gone.
	BasketPending bool         `json:"basket_pending,omitempty"`
	State         AttemptState `json:"state"`
	StartedAt     time.Time    `json:"started_at"`
	FinishedAt    time.Time    `json:"finished_at,omitzero"`
	// OrderNr is Yandex's number of the order, once it is known.
	OrderNr string `json:"order_nr,omitempty"`
	// Deadline is when a waiting order is given up if it is still unpaid.
	Deadline time.Time `json:"deadline,omitzero"`
	Outcome  string    `json:"outcome,omitempty"`
	// Cause is why an order went unpaid, and BankWords the error Yandex Eats gave for a payment that failed.
	Cause     string `json:"cause,omitempty"`
	BankWords string `json:"bank_words,omitempty"`
	// Login is the LoginKey of the Yandex login that the order was made with: what Yandex Eats answers under another
	// one says nothing of this attempt. Empty when it was not known.
	Login string `json:"login,omitempty"`
	// Evidence is what an unclear outcome was settled on, in the caller's words.
	Evidence string `json:"evidence,omitempty"`
}

var (
	// ErrOrderInFlight means an order, at any store, is still being sent or waits for its payment.
	ErrOrderInFlight = errors.New("accounts: an earlier order is still being sent or is waiting for the bank")
	// ErrBadMove means an attempt was to change in a way that no attempt may.
	ErrBadMove = errors.New("accounts: an order attempt cannot change that way")
	// ErrStoreUnsettled means an earlier order at the store may have gone through and is not settled.
	ErrStoreUnsettled = errors.New("accounts: an earlier order at this store is not settled")
	// ErrBasketOrdered means the basket was already ordered and is not known to be gone since.
	ErrBasketOrdered = errors.New("accounts: this basket was already ordered, or the last order's basket is still to be emptied")
	// ErrCodeUsed means an attempt was already made with this code.
	ErrCodeUsed = errors.New("accounts: this order code was already used")
)

// BeginAttempt records a as a new Sending attempt, and is the only way one is added. Call it in
// the same Update that is to keep it, so the check and the write cannot be split. It refuses when
// the code was used; when any store has a Sending or Waiting attempt; when this store has an Unknown
// one, or a placed one whose basket is not known to be gone; and when a placed attempt at another
// store was made from the same basket and that is not known to be gone. A basket ordered under another
// login, where both are known, is not among those this one can order, and blocks nothing.
func BeginAttempt(rec *Record, a Attempt) error {
	if FindAttempt(rec, a.Key) != nil {
		return ErrCodeUsed
	}
	for _, b := range rec.Attempts {
		switch {
		case b.State == AttemptSending || b.State == AttemptWaiting:
			return ErrOrderInFlight
		case b.Store == a.Store && b.State == AttemptUnknown:
			return ErrStoreUnsettled
		case b.State == AttemptPlaced && b.BasketPending && (b.Store == a.Store || b.orderedFrom(a.BasketID)) &&
			(b.Login == "" || b.Login == a.Login):
			return ErrBasketOrdered
		}
	}
	a.State = AttemptSending
	rec.Attempts = append(rec.Attempts, a)
	return nil
}

// LinesFingerprint summarises what a basket holds: each line's item, choices and quantity, whatever
// order the lines and the choices come in.
func LinesFingerprint(lines []yandex.CartLine) string {
	all := make([]string, len(lines))
	for i, l := range lines {
		b, _ := json.Marshal([]any{l.ItemID, l.Picks.Canonical(), l.Quantity})
		all[i] = string(b)
	}
	slices.Sort(all)
	b, _ := json.Marshal(all)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Ordered reports whether cart is still the basket this attempt ordered, holding just what was
// ordered. An attempt that does not say what that was never matches.
func (a Attempt) Ordered(cart yandex.Cart) bool {
	return a.Lines != "" && a.BasketID == cart.ID && a.Lines == LinesFingerprint(cart.Lines)
}

// MayMove reports whether an attempt in the state from may become to.
func MayMove(from, to AttemptState) bool { return slices.Contains(moves[from], to) }

// ChangeAttempt is the compare-and-set on an attempt: change is applied only if the attempt with this
// key is still in the state from and still has this order number ("" for none), and applied says whether
// it was. A change of state outside the allowed ones is ErrBadMove and writes nothing, as is one of
// Key, Store or a known order number. An attempt becomes Waiting only when it gets its number and a
// deadline in the same change. Where the sign-in that made it is no longer the linked one, an attempt
// that would become Waiting becomes Unknown instead and keeps its number: nothing could follow its
// payment, and a waiting one blocks every store.
func (s *Store) ChangeAttempt(id, key string, from AttemptState, orderNr string, change func(*Attempt)) (applied bool, err error) {
	err = s.Update(id, func(r *Record) error {
		a := FindAttempt(r, key)
		if a == nil || a.State != from || a.OrderNr != orderNr {
			return errNoChange
		}
		next := *a
		change(&next)
		if !mayBecome(*a, next) {
			return ErrBadMove
		}
		if a.State != AttemptWaiting && next.State == AttemptWaiting && (r.State != Linked || r.LoginKey != next.Login) {
			next.State = AttemptUnknown
		}
		*a = next
		return nil
	})
	if errors.Is(err, errNoChange) {
		return false, nil
	}
	return err == nil, err
}

func mayBecome(a, next Attempt) bool {
	switch {
	case next.Key != a.Key || next.Store != a.Store || a.OrderNr != "" && next.OrderNr != a.OrderNr:
		return false
	case next.State == a.State:
		return true
	case !MayMove(a.State, next.State):
		return false
	case next.State == AttemptWaiting:
		return a.OrderNr == "" && next.OrderNr != "" && !next.Deadline.IsZero()
	}
	return true
}

// orderedFrom reports whether a is a placed attempt made from the basket with this id, which is
// not known to be gone.
func (a Attempt) orderedFrom(basketID string) bool {
	return basketID != "" && a.State == AttemptPlaced && a.BasketPending && a.BasketID == basketID
}

// AttemptKey is the hex SHA-256 of an order code; the code itself is never stored.
func AttemptKey(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// FindAttempt returns the attempt with this key, or nil. The pointer aims into rec.
func FindAttempt(rec *Record, key string) *Attempt {
	for i := range rec.Attempts {
		if rec.Attempts[i].Key == key {
			return &rec.Attempts[i]
		}
	}
	return nil
}

// MarkStaleSending turns every Sending attempt into Unknown, since whoever was
// sending it is gone. It reports whether anything changed.
func MarkStaleSending(rec *Record, now time.Time) bool {
	changed := false
	for i := range rec.Attempts {
		a := &rec.Attempts[i]
		if a.State == AttemptSending {
			a.State = AttemptUnknown
			a.FinishedAt = now
			changed = true
		}
	}
	return changed
}

// PruneAttempts drops Placed and Failed attempts finished more than keepFor ago. Sending, Waiting
// and Unknown ones stay until they are settled, as does a placed one whose basket may still be there:
// BeginAttempt allows one unsettled attempt per store, so they stay few.
func PruneAttempts(rec *Record, now time.Time, keepFor time.Duration) {
	kept := rec.Attempts[:0]
	for _, a := range rec.Attempts {
		resolved := (a.State == AttemptPlaced && !a.BasketPending) || a.State == AttemptFailed
		if resolved && now.Sub(a.FinishedAt) > keepFor {
			continue
		}
		kept = append(kept, a)
	}
	rec.Attempts = kept
}
