package accounts

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rossetv/yandex-mcp/internal/vault"
	"github.com/rossetv/yandex-mcp/internal/wolt"
)

var noon = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	return newStoreWithCap(t, 50)
}

func newStoreWithCap(t *testing.T, maxAccounts int) (*Store, string) {
	t.Helper()
	v, err := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	return New(v, dir, maxAccounts), dir
}

func TestUpdateKeepsBothWritersFields(t *testing.T) {
	s, _ := newStore(t)
	if err := s.Create("aa", noon); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.Update("aa", func(r *Record) error {
				r.Attempts = append(r.Attempts, Attempt{Key: fmt.Sprint(i)})
				return nil
			})
		}()
	}
	wg.Wait()
	rec, _ := s.Get("aa")
	if len(rec.Attempts) != 20 {
		t.Fatalf("lost updates: %d of 20", len(rec.Attempts))
	}
}

func TestUpdateFailureWritesNothingAndMissingIsNotCreated(t *testing.T) {
	s, _ := newStore(t)
	if err := s.Update("bb", func(*Record) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	if _, err := s.Get("bb"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get created a record: %v", err)
	}
	_ = s.Create("bb", noon)
	_ = s.Update("bb", func(r *Record) error { r.State = Linked; return errors.New("no") })
	if rec, _ := s.Get("bb"); rec.State != NotLinked {
		t.Fatal("failed update was saved")
	}
}

func TestRecordMovedToAnotherIDDoesNotOpen(t *testing.T) {
	s, dir := newStore(t)
	_ = s.Create("aa", noon)
	if err := os.Rename(filepath.Join(dir, "accounts", "aa.json"), filepath.Join(dir, "accounts", "bb.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get("bb"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("expected open failure, got %v", err)
	}
}

func TestCreateCapHoldsUnderConcurrency(t *testing.T) {
	const maxAccounts = 5
	s, _ := newStoreWithCap(t, maxAccounts)
	var wg sync.WaitGroup
	var mu sync.Mutex
	refused := 0
	for i := 0; i < maxAccounts+10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Create(fmt.Sprintf("id%d", i), noon); errors.Is(err, ErrTooManyAccounts) {
				mu.Lock()
				refused++
				mu.Unlock()
			} else if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	ids, _ := s.List()
	if len(ids) != maxAccounts || refused != 10 {
		t.Fatalf("files %d refused %d", len(ids), refused)
	}
	if err := s.Create("id0", noon); err != nil && len(ids) > 0 {
		// an existing id is not a new account
		if _, gerr := s.Get("id0"); gerr == nil {
			t.Fatalf("existing id refused: %v", err)
		}
	}
}

func TestTouchUsedWritesOnlyWhenAnHourOld(t *testing.T) {
	s, _ := newStore(t)
	_ = s.Create("aa", noon)
	_ = s.TouchUsed("aa", noon.Add(30*time.Minute))
	if r, _ := s.Get("aa"); !r.LastUsed.Equal(noon) {
		t.Fatal("written too soon")
	}
	_ = s.TouchUsed("aa", noon.Add(61*time.Minute))
	if r, _ := s.Get("aa"); !r.LastUsed.Equal(noon.Add(61 * time.Minute)) {
		t.Fatal("not written after an hour")
	}
}

func TestUnlinkKeepsAttemptsAndSettings(t *testing.T) {
	s, _ := newStore(t)
	_ = s.Create("aa", noon)
	_ = s.Update("aa", func(r *Record) error {
		r.State = Linked
		r.Session = &Session{Access: "a", Refresh: "r"}
		r.Settings.CardID = "c1"
		r.Attempts = []Attempt{{Key: "k", State: AttemptUnknown}}
		return nil
	})
	if err := s.Unlink("aa"); err != nil {
		t.Fatal(err)
	}
	r, _ := s.Get("aa")
	if r.Session != nil || r.State != NotLinked || len(r.Attempts) != 1 || r.Settings.CardID != "c1" {
		t.Fatalf("%+v", r)
	}
}

// An unlinked page offers no way to forget it.
func TestUnlinkForgetsThePastedDeviceAndKeepsTheBrowserAndClientID(t *testing.T) {
	s, _ := newStore(t)
	const id = "aa11bb22cc33dd44"
	if err := s.Create(id, noon); err != nil {
		t.Fatal(err)
	}
	b := madeUpBrowser()
	if err := s.Update(id, func(r *Record) error {
		r.Browser, r.ClientID = &b, "made-up-client"
		r.Pasted = &PastedDevice{ID: "rjs-00000000-0000-4000-8000-000000000001"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Unlink(id); err != nil {
		t.Fatal(err)
	}
	r, err := s.Get(id)
	if err != nil || r.Pasted != nil || r.Browser == nil || r.ClientID != "made-up-client" {
		t.Fatalf("err=%v pasted %v, browser %v, client id %q", err, r.Pasted, r.Browser, r.ClientID)
	}
}

func TestCountsIdlePurgeAndDelete(t *testing.T) {
	s, _ := newStore(t)
	for _, id := range []string{"a1", "b2", "c3"} {
		_ = s.Create(id, noon)
	}
	_ = s.Update("a1", func(r *Record) error { r.State = Linked; r.LastUsed = noon.Add(-48 * time.Hour); return nil })
	_ = s.Update("b2", func(r *Record) error { r.State = Expired; r.LastUsed = noon.Add(-100 * 24 * time.Hour); return nil })
	c, _ := s.Counts()
	if c != (Counts{Accounts: 3, Linked: 1, Expired: 1}) {
		t.Fatalf("%+v", c)
	}
	idle, _ := s.Idle(noon, 24*time.Hour)
	if len(idle) != 1 || idle[0] != "a1" {
		t.Fatalf("idle %v", idle)
	}
	purge, _ := s.PurgeDue(noon, 90*24*time.Hour)
	if len(purge) != 1 || purge[0] != "b2" {
		t.Fatalf("purge %v", purge)
	}
	_ = s.Delete("b2")
	if _, err := s.Get("b2"); !errors.Is(err, ErrNotFound) {
		t.Fatal("not deleted")
	}
}

func TestBadIDRefused(t *testing.T) {
	s, _ := newStore(t)
	if err := s.Create("../x", noon); !errors.Is(err, ErrBadID) {
		t.Fatal(err)
	}
}

func TestMarkStaleSendingOnDisk(t *testing.T) {
	s, _ := newStore(t)
	_ = s.Create("aa", noon)
	_ = s.Update("aa", func(r *Record) error {
		r.Attempts = []Attempt{{Key: "k", Store: "s", State: AttemptSending, StartedAt: noon}}
		return nil
	})
	_ = s.MarkStaleSending(noon.Add(time.Minute))
	r, _ := s.Get("aa")
	if r.Attempts[0].State != AttemptUnknown {
		t.Fatal(r.Attempts[0].State)
	}
}

func TestPruneKeepsWhatIsNotSettled(t *testing.T) {
	old := noon.Add(-365 * 24 * time.Hour)
	rec := &Record{Attempts: []Attempt{
		{Key: "unknown", Store: "s", State: AttemptUnknown, StartedAt: old, FinishedAt: old},
		{Key: "sending", Store: "t", State: AttemptSending, StartedAt: old},
		{Key: "pending", Store: "u", State: AttemptPlaced, BasketPending: true, StartedAt: old, FinishedAt: old},
		{Key: "placed", Store: "v", State: AttemptPlaced, StartedAt: old, FinishedAt: noon.Add(-48 * time.Hour)},
		{Key: "failed", Store: "w", State: AttemptFailed, StartedAt: old, FinishedAt: noon.Add(-48 * time.Hour)},
		{Key: "recent", Store: "x", State: AttemptFailed, StartedAt: noon, FinishedAt: noon},
	}}
	PruneAttempts(rec, noon, 24*time.Hour)
	var kept []string
	for _, a := range rec.Attempts {
		kept = append(kept, a.Key)
	}
	if got := strings.Join(kept, ","); got != "unknown,sending,pending,recent" {
		t.Fatalf("kept %s", got)
	}
}

func TestBeginAttemptKeepsOneUnsettledAttemptPerStoreAndOneOrderPerBasket(t *testing.T) {
	cases := map[string]struct {
		earlier Attempt
		want    error
	}{
		"unknown at the store":        {Attempt{Key: "1", Store: "s", State: AttemptUnknown}, ErrStoreUnsettled},
		"sending at the store":        {Attempt{Key: "1", Store: "s", State: AttemptSending}, ErrStoreUnsettled},
		"basket already ordered":      {Attempt{Key: "1", Store: "t", BasketID: "b", State: AttemptPlaced, BasketPending: true}, ErrBasketOrdered},
		"ordered basket known gone":   {Attempt{Key: "1", Store: "t", BasketID: "b", State: AttemptPlaced}, nil},
		"code already used":           {Attempt{Key: "k", Store: "t", State: AttemptFailed}, ErrCodeUsed},
		"unknown at another store":    {Attempt{Key: "1", Store: "t", State: AttemptUnknown}, nil},
		"failed from the same basket": {Attempt{Key: "1", Store: "s", BasketID: "b", State: AttemptFailed}, nil},
		"placed from another basket":  {Attempt{Key: "1", Store: "s", BasketID: "c", State: AttemptPlaced}, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := &Record{Attempts: []Attempt{tc.earlier}}
			err := BeginAttempt(rec, Attempt{Key: "k", Store: "s", BasketID: "b"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if want := 1 + map[bool]int{true: 1}[tc.want == nil]; len(rec.Attempts) != want {
				t.Fatalf("%d attempts, want %d", len(rec.Attempts), want)
			}
			if tc.want == nil && rec.Attempts[1].State != AttemptSending {
				t.Fatalf("new attempt = %+v", rec.Attempts[1])
			}
		})
	}
}

func TestValidateLimit(t *testing.T) {
	if ValidateLimit(wolt.Money{Amount: 1000}) == nil || ValidateLimit(wolt.Money{Currency: "EUR"}) == nil || ValidateLimit(wolt.Money{Amount: 1, Currency: "EUR"}) != nil {
		t.Fatal("limit validation wrong")
	}
}

func TestTwoStoresOnOneFolderKeepBothWritersFields(t *testing.T) {
	a, dir := newStore(t)
	b := New(a.v, dir, 50)
	if err := a.Create("aa", noon); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		for _, w := range []struct {
			s   *Store
			set func(*Record)
		}{
			{a, func(r *Record) { r.Attempts = append(r.Attempts, Attempt{Key: fmt.Sprint(i)}) }},
			{b, func(r *Record) { r.Settings.CardLabel += "x" }},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = w.s.Update("aa", func(r *Record) error { w.set(r); return nil })
			}()
		}
	}
	wg.Wait()
	rec, _ := a.Get("aa")
	if len(rec.Attempts) != 30 || len(rec.Settings.CardLabel) != 30 {
		t.Fatalf("lost updates: %d attempts, %d label chars", len(rec.Attempts), len(rec.Settings.CardLabel))
	}
}

func TestMarkStaleSendingSkipsUnreadableAndWritesOnlyChanges(t *testing.T) {
	s, dir := newStore(t)
	for _, id := range []string{"aa", "bb", "cc"} {
		_ = s.Create(id, noon)
	}
	_ = s.Update("cc", func(r *Record) error {
		r.Attempts = []Attempt{{Key: "k", Store: "s", State: AttemptSending, StartedAt: noon}}
		return nil
	})
	// aa will not open: its file is another record's.
	b, _ := os.ReadFile(filepath.Join(dir, "accounts", "bb.json"))
	if err := os.WriteFile(filepath.Join(dir, "accounts", "aa.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	stat := func(id string) time.Time {
		fi, err := os.Stat(filepath.Join(dir, "accounts", id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime()
	}
	before := stat("bb")
	time.Sleep(20 * time.Millisecond)
	if err := s.MarkStaleSending(noon.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.Get("cc"); r.Attempts[0].State != AttemptUnknown {
		t.Fatal("record after the unreadable one was not processed")
	}
	if !stat("bb").Equal(before) {
		t.Fatal("unchanged record was rewritten")
	}
}

func TestDeleteLeavesNoMutexBehind(t *testing.T) {
	s, _ := newStore(t)
	_ = s.Create("aa", noon)
	_ = s.Update("aa", func(*Record) error { return nil })
	if err := s.Delete("aa"); err != nil {
		t.Fatal(err)
	}
	if n := len(s.mus); n != 0 {
		t.Fatalf("%d mutexes kept", n)
	}
}

func TestMarkStaleSendingReturnsAWriteFailure(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	s, dir := newStore(t)
	_ = s.Create("cc", noon)
	_ = s.Update("cc", func(r *Record) error {
		r.Attempts = []Attempt{{Key: "k", Store: "s", State: AttemptSending, StartedAt: noon}}
		return nil
	})
	accDir := filepath.Join(dir, "accounts")
	if err := os.Chmod(accDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(accDir, 0o700) })
	if err := s.MarkStaleSending(noon.Add(time.Minute)); err == nil {
		t.Fatal("a failed write was swallowed")
	}
}

func TestUpdateAndDeleteOfAMissingRecordLeaveNoLockFile(t *testing.T) {
	s, dir := newStore(t)
	if err := s.Update("zz", func(*Record) error { return nil }); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	if err := s.Delete("zz"); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, "accounts")); len(ents) != 0 {
		t.Fatalf("left behind: %v", ents)
	}
}

// breakRecord leaves id's file in place but sealed for another record, so it cannot be opened.
func breakRecord(t *testing.T, s *Store, dir, id, other string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "accounts", other+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "accounts", id+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableRecordsAreNamedLeftOutOfTheCapAndReplacedOnTheNextVisit(t *testing.T) {
	s, dir := newStoreWithCap(t, 2)
	_ = s.Create("good1", noon)
	_ = s.Create("good2", noon)
	breakRecord(t, s, dir, "lost1", "good1")
	breakRecord(t, s, dir, "lost2", "good1")
	bad, err := s.Unreadable()
	if err != nil || len(bad) != 2 {
		t.Fatalf("unreadable = %v, %v", bad, err)
	}
	if err := s.Create("third", noon); !errors.Is(err, ErrTooManyAccounts) {
		t.Fatalf("two readable records fill a cap of two: %v", err)
	}
	// Their own record cannot be opened, yet it does not count against them: the next visit starts it again.
	if err := os.Remove(filepath.Join(dir, "accounts", "good2.json")); err != nil {
		t.Fatal(err)
	}
	if err := s.Create("lost1", noon); err != nil {
		t.Fatalf("an unreadable record was counted toward the cap or kept: %v", err)
	}
	if r, err := s.Get("lost1"); err != nil || r.State != NotLinked {
		t.Fatalf("the unreadable record was not replaced: %+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "accounts", "lost1.json.unreadable")); err != nil {
		t.Fatalf("the unreadable record was not kept: %v", err)
	}
	if bad, _ := s.Unreadable(); len(bad) != 1 {
		t.Fatalf("unreadable after replacing one = %v", bad)
	}
}

func TestCreateKeepsEveryRecordItCannotOpen(t *testing.T) {
	s, dir := newStore(t)
	path := filepath.Join(dir, "accounts", "aa.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, damaged := range []string{"first", "second"} {
		if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Get("aa"); !errors.Is(err, ErrUnreadable) {
			t.Fatalf("Get of a damaged record = %v", err)
		}
		if err := s.Create("aa", noon); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{"aa.json.unreadable": "first", "aa.json.unreadable.2": "second"} {
		if b, err := os.ReadFile(filepath.Join(dir, "accounts", name)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", name, b, err, want)
		}
	}
	if ids, err := s.List(); err != nil || len(ids) != 1 {
		t.Errorf("a kept copy is listed as an account: %v %v", ids, err)
	}
}

func TestCreateLeavesAnExistingRecordAlone(t *testing.T) {
	s, _ := newStore(t)
	_ = s.Create("aa", noon)
	if err := s.Create("aa", noon.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Get("aa"); err != nil || !r.Created.Equal(noon) || !r.LastUsed.Equal(noon) {
		t.Fatalf("the record changed: %+v %v", r, err)
	}
}

func TestAnUnreadableRecordsErrorHoldsOnlyAShortID(t *testing.T) {
	s, dir := newStore(t)
	_ = s.Create("aaaaaaaaaaaaaaaa", noon)
	breakRecord(t, s, dir, "bbbbbbbbbbbbbbbb", "aaaaaaaaaaaaaaaa")
	_, err := s.Get("bbbbbbbbbbbbbbbb")
	if err == nil || strings.Contains(err.Error(), "bbbbbbbbbbbbbbbb") {
		t.Fatalf("err = %v", err)
	}
}

func TestPurgeKeepsAnAccountWithAnOrderThatMayHaveGoneThrough(t *testing.T) {
	s, _ := newStore(t)
	old := noon.Add(-100 * 24 * time.Hour)
	for id, st := range map[string]AttemptState{"sending": AttemptSending, "unknown": AttemptUnknown, "placed": AttemptPlaced, "pending": AttemptPlaced} {
		_ = s.Create(id, old)
		_ = s.Update(id, func(r *Record) error {
			r.LastUsed = old
			r.Attempts = []Attempt{{Key: "k", Store: "s", State: st, BasketPending: id == "pending"}}
			return nil
		})
	}
	purge, _ := s.PurgeDue(noon, 90*24*time.Hour)
	if len(purge) != 1 || purge[0] != "placed" {
		t.Fatalf("purge = %v, want only the one with a settled order", purge)
	}
	for _, id := range []string{"sending", "unknown", "pending", "placed"} {
		deleted, err := s.DeleteIfUnused(id, noon, 90*24*time.Hour)
		if err != nil || deleted != (id == "placed") {
			t.Fatalf("%s: deleted=%v err=%v", id, deleted, err)
		}
	}
}

func TestDeletingARecordRemovesItsLockFiles(t *testing.T) {
	s, dir := newStore(t)
	for _, id := range []string{"aa", "bb"} {
		_ = s.Create(id, noon.Add(-100*24*time.Hour))
		_ = s.Update(id, func(r *Record) error { r.LastUsed = noon.Add(-100 * 24 * time.Hour); return nil })
		unlock, err := s.LockRefresh(id)
		if err != nil {
			t.Fatal(err)
		}
		unlock()
	}
	if err := s.Delete("aa"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.DeleteIfUnused("bb", noon, 90*24*time.Hour); !ok || err != nil {
		t.Fatalf("purge: %v %v", ok, err)
	}
	ents, _ := os.ReadDir(filepath.Join(dir, "accounts"))
	for _, e := range ents {
		if e.Name() != "_dir.lock" {
			t.Fatalf("left behind: %s", e.Name())
		}
	}
}

func TestNewRemovesOnlyOldLeftoversOfAnInterruptedWrite(t *testing.T) {
	v, err := vault.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	records := filepath.Join(dir, "accounts")
	if err := os.MkdirAll(filepath.Join(records, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	put := func(name string, old bool) string {
		t.Helper()
		p := filepath.Join(records, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if old {
			if err := os.Chtimes(p, noon, noon); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	gone := put(".tmp-123456789", true)
	kept := []string{
		put(".tmp-42", false),
		put("aa.json", true), put("aa.json.lock", true), put("aa.json.unreadable", false),
		put(".tmp-12.json", true), put(".tmp-abc", true), put(".tmp-", true),
		put(filepath.Join("sub", ".tmp-7"), true),
	}
	link := filepath.Join(records, ".tmp-99")
	if err := os.Symlink("aa.json", link); err != nil {
		t.Fatal(err)
	}

	New(v, dir, 50)

	if _, err := os.Lstat(gone); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old leftover is still there: %v", err)
	}
	for _, p := range append(kept, link) {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s was removed: %v", filepath.Base(p), err)
		}
	}
}

func TestAnUnreadableRecordsErrorGivesAFixedCause(t *testing.T) {
	s, dir := newStore(t)
	if err := os.MkdirAll(filepath.Join(dir, "accounts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "accounts", "aa.json"), []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.Get("aa")
	var c interface{ Cause() string }
	if !errors.As(err, &c) || c.Cause() != ErrUnreadable.Error() {
		t.Fatalf("no fixed cause in %v", err)
	}
}

func TestOrderingStaysOffForADayAfterARecordThatCouldNotBeReadWasLastSaved(t *testing.T) {
	s, dir := newStore(t)
	path := filepath.Join(dir, "accounts", "aa.json")
	_ = s.Create("bb", noon)
	breakRecord(t, s, dir, "aa", "bb")
	// The guard reads the real clock, as the file's own time does.
	saved := time.Now().Add(-23 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, saved, saved); err != nil {
		t.Fatal(err)
	}
	if err := s.Create("aa", noon); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path + ".unreadable"); err != nil || !fi.ModTime().Equal(saved) {
		t.Fatalf("setting aside must keep the last save's time: %v", err)
	}
	turn := func(id string, on bool) error {
		return s.Update(id, func(r *Record) error { r.Settings.Ordering = on; return nil })
	}
	var held *HeldError
	if err := turn("aa", true); !errors.As(err, &held) || !held.Until.Equal(saved.Add(24*time.Hour)) {
		t.Fatalf("turning ordering on an hour short of a day: %v", err)
	}
	if r, _ := s.Get("aa"); r.Settings.Ordering {
		t.Fatal("a refused change was saved")
	}
	if err := turn("aa", false); err != nil {
		t.Fatalf("leaving ordering off: %v", err)
	}
	if err := turn("bb", true); err != nil {
		t.Fatalf("another account was held: %v", err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(path+".unreadable", old, old); err != nil {
		t.Fatal(err)
	}
	if err := turn("aa", true); err != nil {
		t.Fatalf("still held after a day: %v", err)
	}
}

// newKeyStore opens the data folder with another key than newStore's.
func newKeyStore(t *testing.T, dir string) *Store {
	t.Helper()
	v, err := vault.New([]byte("fedcba9876543210fedcba9876543210"))
	if err != nil {
		t.Fatal(err)
	}
	return New(v, dir, 50)
}

func TestAfterAKeyChangeOrderingStaysOffForADayAfterTheOldRecordsLastSave(t *testing.T) {
	old, dir := newStore(t)
	if err := old.Create("aa", noon); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "accounts", "aa.json")
	saved := time.Now().Add(-23 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, saved, saved); err != nil {
		t.Fatal(err)
	}
	s := newKeyStore(t, dir)
	// Made before the old record's last save, as when the old key was put back for a while.
	if err := s.Create("bb", saved.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	turn := func(on bool) error {
		return s.Update("bb", func(r *Record) error { r.Settings.Ordering = on; return nil })
	}
	if err := turn(false); err != nil {
		t.Fatalf("a save that leaves ordering off: %v", err)
	}
	var held *HeldError
	if err := turn(true); !errors.As(err, &held) || !held.Until.Equal(saved.Add(24*time.Hour)) {
		t.Fatalf("turning ordering on an hour short of a day: %v", err)
	}
	over := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(path, over, over); err != nil {
		t.Fatal(err)
	}
	if err := s.Create("cc", noon); err != nil {
		t.Fatal(err)
	}
	if err := turn(true); err != nil {
		t.Fatalf("still held after a day, with only readable records saved since: %v", err)
	}
}

func TestARecordThatCannotBeReadAtAllHoldsOrdering(t *testing.T) {
	s, dir := newStore(t)
	if err := s.Create("bb", noon); err != nil {
		t.Fatal(err)
	}
	// Reading a folder fails, whoever runs the test.
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "accounts", "aa.json")); err != nil {
		t.Fatal(err)
	}
	var held *HeldError
	if err := s.OrderingHeld("bb"); !errors.As(err, &held) {
		t.Fatalf("got %v", err)
	}
}

func TestTheOrderHistoryIsToBeCheckedWhileALostRecordStandsEvenAfterTheHold(t *testing.T) {
	s, dir := newStore(t)
	for _, id := range []string{"aa", "bb"} {
		if err := s.Create(id, noon); err != nil {
			t.Fatal(err)
		}
	}
	over := time.Now().Add(-25 * time.Hour)
	leave := func(name string) {
		path := filepath.Join(dir, "accounts", name)
		if err := os.WriteFile(path, []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, over, over); err != nil {
			t.Fatal(err)
		}
	}
	leave("aa.json.unreadable")
	if err := s.OrderingHeld("aa"); err != nil {
		t.Fatalf("held after a day: %v", err)
	}
	if !s.CheckHistory("aa") {
		t.Error("the account whose record was set aside is told nothing")
	}
	if s.CheckHistory("bb") {
		t.Error("another account is told of it")
	}
	// It may be of any account: a changed key gives its owner another id.
	leave("cc.json")
	if !s.CheckHistory("bb") {
		t.Error("a record that does not open is not told of")
	}
}

func TestOpeningTheStoreRemovesOnlySetAsideRecordsOlderThanTheKeptTime(t *testing.T) {
	_, dir := newStore(t)
	accts := filepath.Join(dir, "accounts")
	if err := os.MkdirAll(accts, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, age time.Duration) {
		path := filepath.Join(accts, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		then := time.Now().Add(-age)
		if err := os.Chtimes(path, then, then); err != nil {
			t.Fatal(err)
		}
	}
	const old, fresh = 121 * 24 * time.Hour, 119 * 24 * time.Hour
	gone := []string{"abcdefgh.json.unreadable", "abcdefgh.json.unreadable.2", "bb.json.unreadable.13"}
	kept := []string{"cc.json", "cc.json.lock", "dd.json.unreadable.bak", "dd.json.unreadable.1", "dd.json.unreadable.02",
		"DD.json.unreadable", "notes.unreadable", "ee.json.unreadable.old"}
	for _, n := range append(gone, kept...) {
		write(n, old)
	}
	write("ffffffff.json.unreadable", fresh)
	var logs strings.Builder
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(was)

	New(nil, dir, 1)

	for _, n := range gone {
		if _, err := os.Stat(filepath.Join(accts, n)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was kept", n)
		}
	}
	for _, n := range append(kept, "ffffffff.json.unreadable") {
		if _, err := os.Stat(filepath.Join(accts, n)); err != nil {
			t.Errorf("%s was removed", n)
		}
	}
	if said := logs.String(); !strings.Contains(said, "ffffff (119 days old)") || strings.Contains(said, "fffffff") || !strings.Contains(said, "abcdef (121 days old)") {
		t.Errorf("the log does not name them by short id and age: %s", said)
	}
}

func TestOpeningTheStoreKeepsAnOldSetAsideRecordUntilItsReplacementIsOld(t *testing.T) {
	s, dir := newStore(t)
	const old = 121 * 24 * time.Hour
	for id, made := range map[string]time.Time{"new": time.Now(), "shut": time.Now(), "old": time.Now().Add(-old)} {
		if err := s.Create(id, made); err != nil {
			t.Fatal(err)
		}
		kept := filepath.Join(dir, "accounts", id+".json.unreadable")
		if err := os.WriteFile(kept, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(kept, time.Now().Add(-old), time.Now().Add(-old)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "accounts", "shut.json"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	New(s.v, dir, 5)

	for id, want := range map[string]bool{"new": true, "shut": true, "old": false} {
		_, err := os.Stat(filepath.Join(dir, "accounts", id+".json.unreadable"))
		if got := err == nil; got != want {
			t.Errorf("set-aside record of %q kept = %v, want %v", id, got, want)
		}
	}
}
