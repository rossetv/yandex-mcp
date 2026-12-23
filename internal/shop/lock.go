package shop

import "sync"

type key struct{ account, store string }

type entry struct {
	mu   sync.Mutex
	refs int
}

var (
	locksMu sync.Mutex
	locks   = map[key]*entry{}
)

// Lock takes the lock of one account's basket at one store and returns the function that frees it.
// Reading, changing and writing a basket, and an order from its re-quote to its recorded outcome,
// all happen under it. A lock nobody holds or waits for is forgotten, so the table stays small.
func Lock(account, store string) (unlock func()) {
	k := key{account, store}
	locksMu.Lock()
	e := locks[k]
	if e == nil {
		e = &entry{}
		locks[k] = e
	}
	e.refs++
	locksMu.Unlock()

	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		locksMu.Lock()
		if e.refs--; e.refs == 0 {
			delete(locks, k)
		}
		locksMu.Unlock()
	}
}
