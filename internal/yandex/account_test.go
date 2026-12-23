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

func TestALoginIsDueForACheckAfterTenMinutesOrARefusal(t *testing.T) {
	t.Parallel()
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	status := 200
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"profile":{"passport_uid":"1"}}`)
	}, WithClock(func() time.Time { return now }))
	key := keyOf("1")
	check := func() {
		t.Helper()
		if err := c.CheckLogin(as(key), layout.Token, key); err != nil || c.CheckDue(key) {
			t.Fatalf("err=%v due=%v", err, c.CheckDue(key))
		}
	}
	check()
	now = now.Add(10 * time.Minute)
	if c.CheckDue(key) {
		t.Error("due within ten minutes")
	}
	now = now.Add(time.Second)
	if !c.CheckDue(key) {
		t.Error("not due after ten minutes")
	}
	check()
	status = 401
	if err := c.do(as(key), layout, nil); !errors.Is(err, ErrUnauthorized) || !c.CheckDue(key) {
		t.Errorf("after a refused call: err=%v due=%v", err, c.CheckDue(key))
	}
}

func TestACheckOvertakenByDoubtDoesNotCount(t *testing.T) {
	t.Parallel()
	key := keyOf("1")
	for name, meanwhile := range map[string]func(c *Client, now *time.Time, status *int){
		"a refused call": func(c *Client, _ *time.Time, status *int) {
			*status = 401
			_ = c.do(as(key), layout, nil)
		},
		"a new client session": func(c *Client, now *time.Time, _ *int) {
			*now = now.Add(sessionIdle)
			_ = c.do(as(key), layout, nil)
		},
		"forgotten": func(c *Client, _ *time.Time, _ *int) {
			c.Forget(key)
			_ = c.do(as(key), layout, nil)
		},
	} {
		now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
		status := 200
		var c *Client
		c = testClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != pathLaunch {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{}`)
				return
			}
			meanwhile(c, &now, &status)
			_, _ = io.WriteString(w, `{"profile":{"passport_uid":"1"}}`)
		}, WithClock(func() time.Time { return now }))
		if err := c.CheckLogin(as(key), layout.Token, key); err != nil || !c.CheckDue(key) {
			t.Errorf("%s: err=%v due=%v", name, err, c.CheckDue(key))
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

func TestARefusedCheckClearsTheGoodOneWhoeverTheContextNames(t *testing.T) {
	t.Parallel()
	status := 200
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"profile":{"passport_uid":"1"}}`)
	})
	key := keyOf("1")
	check := func() error { return c.CheckLogin(context.Background(), layout.Token, key) }
	if err := check(); err != nil || c.CheckDue(key) {
		t.Fatalf("err=%v due=%v", err, c.CheckDue(key))
	}
	status = 401
	if err := check(); !errors.Is(err, ErrUnauthorized) || !c.CheckDue(key) {
		t.Errorf("err=%v due=%v", err, c.CheckDue(key))
	}
}
