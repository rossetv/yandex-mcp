package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newVault(t *testing.T) *Vault {
	t.Helper()
	p := filepath.Join(t.TempDir(), "k", "key")
	if err := GenerateKeyFile(p); err != nil {
		t.Fatal(err)
	}
	v, err := OpenKeyFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSealRoundTrip(t *testing.T) {
	v := newVault(t)
	s, err := v.Seal([]byte("session"), []byte("acct"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(s, []byte("session")) {
		t.Fatal("plaintext visible in sealed data")
	}
	got, err := v.Open(s, []byte("acct"))
	if err != nil || string(got) != "session" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestOpenRefusesTamperedData(t *testing.T) {
	v := newVault(t)
	s, _ := v.Seal([]byte("session"), nil)
	for i := range s {
		c := bytes.Clone(s)
		c[i] ^= 1
		if _, err := v.Open(c, nil); err == nil {
			t.Fatalf("byte %d flipped, still opened", i)
		}
	}
	if _, err := v.Open(s[:5], nil); err == nil {
		t.Fatal("truncated data opened")
	}
}

func TestOpenRefusesOtherAccountAndOtherKey(t *testing.T) {
	v := newVault(t)
	s, _ := v.Seal([]byte("session"), []byte("alice"))
	if _, err := v.Open(s, []byte("bob")); err == nil {
		t.Fatal("opened with another account's additional data")
	}
	if _, err := newVault(t).Open(s, []byte("alice")); err == nil {
		t.Fatal("opened with another key")
	}
}

func TestSealUsesFreshNonce(t *testing.T) {
	v := newVault(t)
	a, _ := v.Seal([]byte("x"), nil)
	b, _ := v.Seal([]byte("x"), nil)
	if bytes.Equal(a, b) {
		t.Fatal("two seals identical")
	}
}

func TestAccountID(t *testing.T) {
	v := newVault(t)
	id := v.AccountID("Ann@Example.com")
	if len(id) != 16 {
		t.Fatalf("len %d", len(id))
	}
	if id != v.AccountID("  ann@example.com ") {
		t.Fatal("not case/space insensitive")
	}
	if id == v.AccountID("bob@example.com") {
		t.Fatal("different emails collide")
	}
	if id == newVault(t).AccountID("ann@example.com") {
		t.Fatal("same id under a different key")
	}
}

func TestKeyFileFormats(t *testing.T) {
	raw := bytes.Repeat([]byte{7}, 32)
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for name, content := range map[string]string{
		"hex": hex.EncodeToString(raw) + "\n",
		"b64": "  " + base64.StdEncoding.EncodeToString(raw) + "\n\n",
	} {
		got, err := LoadKeyFile(write(name, content))
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	secret := "c3VwZXJzZWNyZXRzdXBlcnNlY3JldA=="
	bad := map[string]string{
		"empty": "", "short hex": strings.Repeat("ab", 16),
		"short b64": secret, "junk": "not a key!!",
	}
	for name, content := range bad {
		_, err := LoadKeyFile(write("bad-"+name, content))
		if err == nil {
			t.Fatalf("%s accepted", name)
		}
		if content != "" && strings.Contains(err.Error(), content) {
			t.Fatalf("%s: error leaks content", name)
		}
	}
	if _, err := LoadKeyFile(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing key file accepted")
	}
}

func TestAKeyFileThatCannotBeUsedSaysWhichAndWhatToDo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "key")
	for name, content := range map[string]string{"empty": "", "short": "abab", "junk": "not a key!!"} {
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadKeyFile(p)
		if err == nil {
			t.Fatalf("%s accepted", name)
		}
		for _, want := range []string{p, "YANDEX_MCP_KEY_FILE", "put back", "cannot read saved accounts", "unfinished order"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %q does not say %q", name, err, want)
			}
		}
	}
}

func TestGenerateKeyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "key")
	if err := GenerateKeyFile(p); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(filepath.Dir(p)); st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", st.Mode().Perm())
	}
	before, _ := os.ReadFile(p)
	if err := GenerateKeyFile(p); err == nil {
		t.Fatal("overwrote existing key")
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Fatal("key changed")
	}
	if _, err := LoadKeyFile(p); err != nil {
		t.Fatal(err)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	p := filepath.Join(dir, "a.bin")
	for _, c := range []string{"one", "two"} {
		if err := WriteFileAtomic(p, []byte(c)); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := os.ReadFile(p); string(got) != "two" {
		t.Fatalf("got %q", got)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", st.Mode().Perm())
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("leftover files: %v", ents)
	}
}

func TestLockExcludesSecondLocker(t *testing.T) {
	p := filepath.Join(t.TempDir(), "acct.bin")
	unlock, err := Lock(p)
	if err != nil {
		t.Skip(err)
	}
	got := make(chan func(), 1)
	go func() {
		u, _ := Lock(p)
		got <- u
	}()
	select {
	case <-got:
		t.Fatal("second locker got the lock while held")
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	select {
	case u := <-got:
		u()
	case <-time.After(5 * time.Second):
		t.Fatal("second locker not released")
	}
}
