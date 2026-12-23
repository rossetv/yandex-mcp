package yandex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func keyOf(uid string) string {
	sum := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(sum[:])
}

func TestTheLoginKeyComesFromThePassportUID(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{"profile":{"passport_uid":"1000001"}}`, `{"profile":{"passport_uid":1000001,"name":"x"}}`} {
		var sent string
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			sent = r.Method + " " + r.URL.Path + " " + string(b)
			_, _ = io.WriteString(w, body)
		})
		key, err := c.Launch(context.Background(), layout.Token)
		if err != nil || key != keyOf("1000001") || sent != "POST /eats/v1/launch/v2/native {}" {
			t.Errorf("%s: key=%q err=%v sent=%q", body, key, err, sent)
		}
	}
}

func TestAnAnswerThatNamesNobodyIsSignedOut(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{}`, `{"profile":{}}`, `{"profile":null}`, `{"profile":{"passport_uid":null}}`,
		`{"profile":{"passport_uid":""}}`, `{"profile":{"passport_uid":0}}`, `{"profile":{"passport_uid":"0"}}`} {
		key, err := testClient(t, answer(200, body)).Launch(context.Background(), layout.Token)
		if !errors.Is(err, ErrSignedOut) || key != "" {
			t.Errorf("%s: key=%q err=%v", body, key, err)
		}
	}
	for _, body := range []string{`{"profile":{"passport_uid":{"a":1}}}`, `{"profile":{"passport_uid":"someone"}}`} {
		key, err := testClient(t, answer(200, body)).Launch(context.Background(), layout.Token)
		if err == nil || errors.Is(err, ErrSignedOut) || key != "" {
			t.Errorf("%s: key=%q err=%v", body, key, err)
		}
	}
}

func TestCheckLoginAcceptsOnlyTheLinkedLogin(t *testing.T) {
	t.Parallel()
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	uid, status := "1", 200
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "_yasc", Value: "v"})
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"profile":{"passport_uid":"`+uid+`"}}`)
	}, WithClock(func() time.Time { return now }))
	key := keyOf("1")
	check := func() error { return c.CheckLogin(as(key), layout.Token, key) }

	if !c.CheckDue(key) {
		t.Fatal("no check is due before the first one")
	}
	if err := check(); err != nil || c.CheckDue(key) {
		t.Fatalf("err=%v due=%v", err, c.CheckDue(key))
	}
	now = now.Add(time.Hour)
	if !c.CheckDue(key) {
		t.Fatal("no check is due when the session is over")
	}
	// A call that renews the session does not count as the check.
	if err := c.do(as(key), layout, nil); err != nil || !c.CheckDue(key) {
		t.Fatalf("err=%v due=%v", err, c.CheckDue(key))
	}

	status = 500
	if err := check(); !isTransient(err) || !c.CheckDue(key) || c.logins[key] == nil {
		t.Fatalf("a failed check: %v", err)
	}
	status = 200
	for _, other := range []string{"2", ""} {
		uid = "1"
		if err := check(); err != nil {
			t.Fatal(err)
		}
		uid = other
		if err := check(); !errors.Is(err, ErrSignedOut) || c.logins[key] != nil {
			t.Errorf("uid %q: err=%v kept=%v", other, err, c.logins[key] != nil)
		}
	}
}

func TestAddressesComeWhole(t *testing.T) {
	t.Parallel()
	c := testClient(t, answer(200, `[
		{"id":"a1","title":"Home","short_text":"Made Up Street, 1","location":{"latitude":51.1283,"longitude":71.4305},
		 "version":12345678901234567,"entrance":"2","type":{"id":"home"},"user_id":"9"},
		{"id":"a2","short_text":"Made Up Street, 2","location":{"latitude":51.1,"longitude":71.4}}]`))
	got, err := c.Addresses(as("the-login"), layout.Token)
	if err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	a := got[0]
	if a.ID != "a1" || a.Title != "Home" || a.Lat != 51.1283 || a.Lon != 71.4305 || a.LoginKey != "the-login" || got[1].Title != "Made Up Street, 2" {
		t.Fatalf("%+v %+v", a, got[1])
	}
	want := `{"entrance":"2","id":"a1","location":{"latitude":51.1283,"longitude":71.4305},"short_text":"Made Up Street, 1",` +
		`"title":"Home","type":{"id":"home"},"user_id":"9","version":12345678901234567}`
	if string(a.Full) != want {
		t.Fatalf("full = %s", a.Full)
	}
	shown, _ := json.Marshal(a)
	if strings.Contains(string(shown), "entrance") || strings.Contains(string(shown), "the-login") {
		t.Fatalf("shown = %s", shown)
	}
}

func TestAnAddressListOfAnotherShapeIsAnError(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{"items":[]}`, `[{"title":"no id"}]`, `["a"]`} {
		if got, err := testClient(t, answer(200, body)).Addresses(context.Background(), layout.Token); err == nil {
			t.Errorf("%s: %v", body, got)
		}
	}
}
