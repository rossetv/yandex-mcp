package accounts

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// setAsideName matches exactly the names setAside gives; the first part is the account id.
var setAsideName = regexp.MustCompile(`^([0-9a-z]{1,64})\.json\.unreadable(\.([2-9]|[1-9][0-9]+))?$`)

// holdAfterSetAside is how long ordering stays off after the last save of a record that cannot be read.
const holdAfterSetAside = 24 * time.Hour

// keepSetAside is how long after its last save a set-aside record is kept: well past the usual purge of 90 days,
// so there is time to repair it.
const keepSetAside = 120 * 24 * time.Hour

// sweepSetAside removes the set-aside records kept long enough, and names those and the ones still here.
func (s *Store) sweepSetAside(now time.Time) {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("set-aside account records could not be listed", "error", Pathless(err))
		}
		return
	}
	var kept, removed []string
	for _, e := range ents {
		m := setAsideName.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		age := now.Sub(info.ModTime())
		said := fmt.Sprintf("%s (%d days old)", ShortID(m[1]), int(age/(24*time.Hour)))
		if age > keepSetAside && !s.replacedLately(m[1], now) && os.Remove(filepath.Join(s.dir, e.Name())) == nil {
			removed = append(removed, said)
		} else {
			kept = append(kept, said)
		}
	}
	if len(removed) > 0 {
		slog.Warn("removed set-aside account records last saved over 120 days ago", "accounts", removed)
	}
	if len(kept) > 0 {
		slog.Warn("account records that could not be opened are still set aside; they are removed 120 days after their last save, later if replaced since", "accounts", kept)
	}
}

// replacedLately is true while the record that took a set-aside one's place does not open or is still new:
// a record already old can have been set aside only just now, if its owner had long been away.
func (s *Store) replacedLately(id string, now time.Time) bool {
	rec, err := s.read(id)
	if errors.Is(err, ErrNotFound) {
		return false
	}
	return err != nil || now.Sub(rec.Created) <= keepSetAside
}

// HeldError refuses to turn ordering on: a record that may remember an order of this account cannot be read.
type HeldError struct {
	// Until is when ordering can be turned on, or zero when that cannot be told.
	Until time.Time
}

func (e *HeldError) Error() string {
	when := "once its file can be checked"
	if !e.Until.IsZero() {
		when = "from " + e.UntilText()
	}
	return "ordering was not turned on: an earlier record on this server could not be read, so an order made here before may have gone through; " +
		"check the Yandex Eats order history first; ordering can be turned on " + when
}

// Cause is what a log line may say.
func (e *HeldError) Cause() string { return e.Error() }

// UntilText is Until for a person, rounded up to the minute so that it is never too early.
func (e *HeldError) UntilText() string {
	return e.Until.Add(time.Minute - time.Nanosecond).UTC().Truncate(time.Minute).Format("2 January 2006 at 15:04 UTC")
}

// lostRecords tells whether a record that may hold an order of id cannot be read, and when the newest was last saved.
// Those are the ones set aside for id, and any that does not open: another key gives the same person another id,
// so whose it is cannot be told.
func (s *Store) lostRecords(id string) (found bool, saved time.Time, err error) {
	ents, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, time.Time{}, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	for _, e := range ents {
		if m := setAsideName.FindStringSubmatch(e.Name()); m != nil {
			if m[1] != id {
				continue
			}
		} else if other, ok := recordID(e); !ok {
			continue
		} else if _, err := s.read(other); err == nil || errors.Is(err, ErrNotFound) {
			continue
		}
		// Setting a record aside renames it, so the file's time is still that of its last save.
		info, err := e.Info()
		if err != nil {
			return false, time.Time{}, err
		}
		found = true
		if info.ModTime().After(saved) {
			saved = info.ModTime()
		}
	}
	return found, saved, nil
}

// OrderingHeld fails with a *HeldError while a record that may hold an order of id cannot be read and was last saved
// less than a day ago. It reads every record, so it is not for every call.
func (s *Store) OrderingHeld(id string) error {
	found, saved, err := s.lostRecords(id)
	if err != nil {
		return &HeldError{}
	}
	if until := saved.Add(holdAfterSetAside); found && time.Now().Before(until) {
		return &HeldError{Until: until}
	}
	return nil
}

// CheckHistory is true while a record that may hold an order of id cannot be read, however old it is.
// It reads every record, as OrderingHeld does.
func (s *Store) CheckHistory(id string) bool {
	found, _, err := s.lostRecords(id)
	return found || err != nil
}
