// Package accounts keeps one encrypted record per person.
package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rossetv/yandex-mcp/internal/vault"
)

// LocalID is the id used in local mode.
const LocalID = "local"

var (
	ErrNotFound        = errors.New("accounts: no such account")
	ErrTooManyAccounts = errors.New("accounts: too many accounts")
	ErrBadID           = errors.New("accounts: bad account id")

	// ErrUnreadable marks a record that exists but cannot be opened: another key, or a damaged file.
	ErrUnreadable error = unreadableError{}
)

type unreadableError struct{}

func (unreadableError) Error() string { return "accounts: record cannot be opened" }

// Cause is what a log line may say: without it the log names only the Go type.
func (e unreadableError) Cause() string { return e.Error() }

// ShortID is the part of an account id that logs and error texts may hold.
func ShortID(id string) string { return id[:min(len(id), 6)] }

// Pathless is err as it may be logged: a file error's text names the file, which can hold the data
// folder and a whole account id.
func Pathless(err error) error {
	var at *fs.PathError
	if errors.As(err, &at) {
		return fmt.Errorf("%s: %w", at.Op, at.Err)
	}
	var link *os.LinkError
	if errors.As(err, &link) {
		return fmt.Errorf("%s: %w", link.Op, link.Err)
	}
	return err
}

// State is where an account stands with Yandex Eats.
type State string

const (
	NotLinked State = "not_linked"
	Linked    State = "linked"
	Expired   State = "expired"
)

// Session holds Yandex tokens.
type Session struct {
	Access      string    `json:"access"`
	Refresh     string    `json:"refresh"`
	ExpiresAt   time.Time `json:"expires_at"`
	RefreshedAt time.Time `json:"refreshed_at"`
	// RefreshTried is when a keep-alive refresh last failed, so a failing one is not retried every sweep.
	RefreshTried time.Time `json:"refresh_tried,omitzero"`
}

// Record is everything kept for one person. The email is not in it.
type Record struct {
	ID       string    `json:"id"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used"`
	State    State     `json:"state"`
	Session  *Session  `json:"session,omitempty"`
	Settings Settings  `json:"settings"`
	Attempts []Attempt `json:"attempts,omitempty"`
	// Devices are the device ids that orders are sent with, by LoginKey of the Yandex login they pay from.
	Devices map[string]string `json:"devices,omitempty"`
	// Browser is the person's own, so it outlives the link.
	Browser *Browser `json:"browser,omitempty"`
	// ClientID is the web app's id for this browser, new at each link so that two Yandex accounts never share one.
	ClientID string `json:"client_id,omitempty"`
	// Pasted, when set, replaces the per-login device ids of orders.
	Pasted *PastedDevice `json:"pasted_device,omitempty"`
}

// Counts are numbers only, for the health check.
type Counts struct {
	Accounts int `json:"accounts"`
	Linked   int `json:"linked"`
	Expired  int `json:"expired"`
}

const touchEvery = time.Hour

// Store reads and writes sealed records under <dir>/accounts.
type Store struct {
	v   *vault.Vault
	dir string
	max int
	mu  sync.Mutex // guards mus
	mus map[string]*idMutex
	// onRemove, when set, is told of each record this Store deletes.
	onRemove func(id string)
}

// idMutex is a per-id mutex that is dropped from the map once nobody holds or waits for it.
type idMutex struct {
	sync.Mutex
	refs int
}

// New returns a Store keeping its files under dataDir and at most maxAccounts records.
func New(v *vault.Vault, dataDir string, maxAccounts int) *Store {
	dir := filepath.Join(dataDir, "accounts")
	vault.RemoveStaleTemps(dir)
	s := &Store{v: v, dir: dir, max: maxAccounts, mus: map[string]*idMutex{}}
	s.sweepSetAside(time.Now())
	return s
}

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

func (s *Store) path(id string) string { return filepath.Join(s.dir, id+".json") }

// refreshPath is the file whose lock is held across a token refresh, so two processes do not both spend one refresh token.
func (s *Store) refreshPath(id string) string { return filepath.Join(s.dir, id+".refresh") }

// LockRefresh takes the refresh lock of id, waiting until it is free, and returns the function that frees it.
func (s *Store) LockRefresh(id string) (func(), error) {
	if !validID(id) {
		return nil, ErrBadID
	}
	// Callers in this process queue here, so only one of them waits on the file.
	release := s.lockID(id + ".refresh")
	unlock, err := vault.Lock(s.refreshPath(id))
	if err != nil {
		release()
		return nil, err
	}
	return func() {
		unlock()
		release()
	}, nil
}

// lockID takes the in-process lock for id and returns the function that frees it.
func (s *Store) lockID(id string) func() {
	s.mu.Lock()
	m := s.mus[id]
	if m == nil {
		m = &idMutex{}
		s.mus[id] = m
	}
	m.refs++
	s.mu.Unlock()
	m.Lock()
	return func() {
		m.Unlock()
		s.mu.Lock()
		if m.refs--; m.refs == 0 {
			delete(s.mus, id)
		}
		s.mu.Unlock()
	}
}

func (s *Store) read(id string) (Record, error) {
	var rec Record
	b, err := os.ReadFile(s.path(id))
	if errors.Is(err, os.ErrNotExist) {
		return rec, ErrNotFound
	}
	if err != nil {
		return rec, err
	}
	plain, err := s.v.Open(b, []byte(id))
	if err != nil {
		return rec, fmt.Errorf("%w: record %s: %w", ErrUnreadable, ShortID(id), err)
	}
	if err := json.Unmarshal(plain, &rec); err != nil {
		return rec, fmt.Errorf("%w: record %s: %w", ErrUnreadable, ShortID(id), err)
	}
	return rec, nil
}

func (s *Store) write(rec Record) error {
	plain, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	sealed, err := s.v.Seal(plain, []byte(rec.ID))
	if err != nil {
		return err
	}
	return vault.WriteFileAtomic(s.path(rec.ID), sealed)
}

// Update is the only way to change a record: it locks, re-reads from disk,
// applies fn, and writes back. If fn fails nothing is written.
func (s *Store) Update(id string, fn func(*Record) error) error {
	if !validID(id) {
		return ErrBadID
	}
	// A lock file is made only for a record that exists; the re-read below settles a race.
	if _, err := os.Stat(s.path(id)); errors.Is(err, os.ErrNotExist) {
		return ErrNotFound
	}
	defer s.lockID(id)()
	unlock, err := vault.Lock(s.path(id))
	if err != nil {
		return err
	}
	defer unlock()
	rec, err := s.read(id)
	if err != nil {
		return err
	}
	wasOn := rec.Settings.Ordering
	if err := fn(&rec); err != nil {
		return err
	}
	// Here, so that it holds however ordering is turned on.
	if rec.Settings.Ordering && !wasOn {
		if err := s.OrderingHeld(id); err != nil {
			return err
		}
	}
	rec.ID = id
	return s.write(rec)
}

// Get returns a copy of a record for reading. It never creates one.
func (s *Store) Get(id string) (Record, error) {
	if !validID(id) {
		return Record{}, ErrBadID
	}
	return s.read(id)
}

// Create makes an empty, not-linked record. It does nothing if a readable one exists, sets aside one that
// cannot be opened before replacing it, and fails with ErrTooManyAccounts when the maximum number of readable records exist.
func (s *Store) Create(id string, now time.Time) error {
	if !validID(id) {
		return ErrBadID
	}
	// Records are replaced atomically, so finding a readable one needs no lock.
	if _, err := s.read(id); err == nil {
		return nil
	}
	defer s.lockID("_dir")()
	unlockDir, err := vault.Lock(filepath.Join(s.dir, "_dir"))
	if err != nil {
		return err
	}
	defer unlockDir()
	defer s.lockID(id)()
	_, found := s.read(id)
	switch {
	case found == nil:
		return nil
	case !errors.Is(found, ErrNotFound) && !errors.Is(found, ErrUnreadable):
		return found
	}
	// Records that cannot be opened do not count: nothing else can use them, and their owner may start again.
	n := 0
	if err := s.each(func(Record) { n++ }); err != nil {
		return err
	}
	if n >= s.max {
		return ErrTooManyAccounts
	}
	unlock, err := vault.Lock(s.path(id))
	if err != nil {
		return err
	}
	defer unlock()
	if errors.Is(found, ErrUnreadable) {
		if err := s.setAside(id); err != nil {
			return err
		}
	}
	return s.write(Record{ID: id, Created: now, LastUsed: now, State: NotLinked})
}

// setAside renames a record that cannot be opened, so a repair can still bring it back.
// The new name does not end in .json, so it is not listed. The caller holds the record's locks.
func (s *Store) setAside(id string) error {
	kept := s.path(id) + ".unreadable"
	for n := 2; ; n++ {
		_, err := os.Lstat(kept)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return err
		}
		kept = fmt.Sprintf("%s.unreadable.%d", s.path(id), n)
	}
	if err := os.Rename(s.path(id), kept); err != nil {
		return err
	}
	slog.Warn("an account record cannot be opened; it is kept aside and a new one is made", "account", ShortID(id))
	return nil
}

// Unreadable lists the records that exist but cannot be opened.
func (s *Store) Unreadable() ([]string, error) {
	ids, err := s.List()
	if err != nil {
		return nil, err
	}
	var bad []string
	for _, id := range ids {
		if _, err := s.read(id); errors.Is(err, ErrUnreadable) {
			bad = append(bad, id)
		}
	}
	return bad, nil
}

// TouchUsed records use, but writes only when the stored time is over an hour old.
func (s *Store) TouchUsed(id string, now time.Time) error {
	rec, err := s.Get(id)
	if err != nil {
		return err
	}
	if now.Sub(rec.LastUsed) < touchEvery {
		return nil
	}
	return s.Update(id, func(r *Record) error {
		if now.Sub(r.LastUsed) >= touchEvery {
			r.LastUsed = now
		}
		return nil
	})
}

// Unlink drops the session and any pasted device id. Attempts, settings and the recorded browser stay.
func (s *Store) Unlink(id string) error {
	return s.Update(id, func(r *Record) error {
		r.Session, r.Pasted = nil, nil
		r.State = NotLinked
		return nil
	})
}

// Delete removes a record. A missing one is not an error.
func (s *Store) Delete(id string) error {
	if !validID(id) {
		return ErrBadID
	}
	if _, err := os.Stat(s.path(id)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	defer s.lockID(id)()
	unlock, err := vault.Lock(s.path(id))
	if err != nil {
		return err
	}
	defer unlock()
	return s.remove(id)
}

// remove deletes a record and its lock files; the caller holds the record's locks.
func (s *Store) remove(id string) error {
	if err := os.Remove(s.path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, f := range []string{s.path(id) + ".lock", s.refreshPath(id) + ".lock"} {
		_ = os.Remove(f)
	}
	if s.onRemove != nil {
		s.onRemove(id)
	}
	return nil
}

// DeleteIfUnused removes a record only if, under its lock, it still has not been used for purgeAfter
// and holds no order attempt that is still open. It reports whether it deleted the record.
func (s *Store) DeleteIfUnused(id string, now time.Time, purgeAfter time.Duration) (bool, error) {
	if !validID(id) {
		return false, ErrBadID
	}
	if _, err := os.Stat(s.path(id)); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	defer s.lockID(id)()
	unlock, err := vault.Lock(s.path(id))
	if err != nil {
		return false, err
	}
	defer unlock()
	rec, err := s.read(id)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !purgeable(rec, now, purgeAfter) {
		return false, nil
	}
	if err := s.remove(id); err != nil {
		return false, err
	}
	return true, nil
}

// List returns the ids of all records.
func (s *Store) List() ([]string, error) {
	ents, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range ents {
		if id, ok := recordID(e); ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// recordID is the account id of a record's file; ok is false for any other file.
func recordID(e os.DirEntry) (id string, ok bool) {
	id, ok = strings.CutSuffix(e.Name(), ".json")
	return id, ok && !e.IsDir() && validID(id)
}

// each calls fn on every readable record; unreadable files are skipped.
func (s *Store) each(fn func(Record)) error {
	ids, err := s.List()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if rec, err := s.read(id); err == nil {
			fn(rec)
		}
	}
	return nil
}

// Counts returns how many accounts exist and how many are linked or expired.
func (s *Store) Counts() (Counts, error) {
	var c Counts
	err := s.each(func(r Record) {
		c.Accounts++
		switch r.State {
		case Linked:
			c.Linked++
		case Expired:
			c.Expired++
		}
	})
	return c, err
}

// Idle lists linked accounts not used for idleAfter; they get no keep-alive.
func (s *Store) Idle(now time.Time, idleAfter time.Duration) ([]string, error) {
	var out []string
	err := s.each(func(r Record) {
		if r.State == Linked && now.Sub(r.LastUsed) > idleAfter {
			out = append(out, r.ID)
		}
	})
	return out, err
}

// purgeable is true for a record unused for purgeAfter that has no order that may have gone through:
// that record (or a placed one whose basket may still be there) is what stops a second order, so it
// stays however long it is idle.
func purgeable(r Record, now time.Time, purgeAfter time.Duration) bool {
	if now.Sub(r.LastUsed) <= purgeAfter {
		return false
	}
	for _, a := range r.Attempts {
		if a.State == AttemptSending || a.State == AttemptUnknown || (a.State == AttemptPlaced && a.BasketPending) {
			return false
		}
	}
	return true
}

// PurgeDue lists accounts not used for purgeAfter, whatever their state, except those holding an open order attempt.
func (s *Store) PurgeDue(now time.Time, purgeAfter time.Duration) ([]string, error) {
	var out []string
	err := s.each(func(r Record) {
		if purgeable(r, now, purgeAfter) {
			out = append(out, r.ID)
		}
	})
	return out, err
}

// MarkStaleSending runs at startup: any Sending attempt on disk is from a
// process that is gone, so it becomes Unknown. Records that will not open are
// skipped (Unreadable names them), and only records that change are written.
// A failure to lock or write a record is returned.
func (s *Store) MarkStaleSending(now time.Time) error {
	ids, err := s.List()
	if err != nil {
		return err
	}
	errNoChange := errors.New("no change")
	for _, id := range ids {
		if _, err := s.read(id); err != nil {
			continue
		}
		err := s.Update(id, func(r *Record) error {
			if !MarkStaleSending(r, now) {
				return errNoChange
			}
			return nil
		})
		if err != nil && !errors.Is(err, errNoChange) && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}
