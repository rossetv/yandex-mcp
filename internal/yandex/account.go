package yandex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
)

var passportUID = regexp.MustCompile(`^[1-9][0-9]{0,30}$`)

// Launch asks Yandex who the token is signed in as, and gives that person's login key. An answer that
// names nobody is ErrSignedOut.
func (c *Client) Launch(ctx context.Context, token string) (string, error) {
	var out struct {
		Profile struct {
			UID json.RawMessage `json:"passport_uid"`
		} `json:"profile"`
	}
	if err := c.do(ctx, request{Method: http.MethodPost, Path: pathLaunch, Token: token, Body: struct{}{}}, &out); err != nil {
		return "", err
	}
	// A number or a text.
	uid := string(out.Profile.UID)
	if len(uid) > 0 && uid[0] == '"' {
		if json.Unmarshal(out.Profile.UID, &uid) != nil {
			return "", &shapeError{}
		}
	}
	switch {
	case uid == "" || uid == "0" || uid == "null":
		return "", ErrSignedOut
	case !passportUID.MatchString(uid):
		return "", &shapeError{}
	}
	sum := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(sum[:]), nil
}

// CheckLogin asks Yandex whether the token is still signed in as loginKey. A cookie that aged out can
// be answered as an anonymous visitor with a success, so a successful call alone says nothing. Another
// login or none is ErrSignedOut, and what was kept for loginKey is dropped.
func (c *Client) CheckLogin(ctx context.Context, token, loginKey string) error {
	got, err := c.Launch(ctx, token)
	if err == nil && got != loginKey {
		err = ErrSignedOut
	}
	switch {
	case errors.Is(err, ErrSignedOut):
		c.Forget(loginKey)
	case err == nil:
		c.mu.Lock()
		defer c.mu.Unlock()
		if l := c.logins[loginKey]; l != nil {
			l.stillChecked = true
		}
	}
	return err
}

// CheckDue reports whether CheckLogin has not succeeded since the login's client session began, or the
// session is over and the next call begins another.
func (c *Client) CheckDue(loginKey string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.logins[loginKey]
	return l == nil || !l.stillChecked || l.stale(c.now())
}

// Addresses lists the delivery addresses saved in the account, marked with the login key of the
// context's identity.
func (c *Client) Addresses(ctx context.Context, token string) ([]Address, error) {
	var list []json.RawMessage
	if err := c.do(ctx, request{Method: http.MethodGet, Path: "/api/v3/user/addresses", Token: token}, &list); err != nil {
		return nil, err
	}
	key := c.identity(ctx).LoginKey
	out := make([]Address, 0, len(list))
	for _, raw := range list {
		var a struct {
			ID        string `json:"id"`
			Title     string `json:"title"`
			ShortText string `json:"short_text"`
			Location  struct {
				Lat float64 `json:"latitude"`
				Lon float64 `json:"longitude"`
			} `json:"location"`
		}
		var whole map[string]any
		// Numbers are kept as written, so that the object goes back as it came.
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if json.Unmarshal(raw, &a) != nil || dec.Decode(&whole) != nil || a.ID == "" {
			return nil, &shapeError{}
		}
		full, err := json.Marshal(whole)
		if err != nil {
			return nil, &shapeError{}
		}
		if a.Title == "" {
			a.Title = a.ShortText
		}
		out = append(out, Address{ID: a.ID, Title: a.Title, Lat: a.Location.Lat, Lon: a.Location.Lon, Full: full, LoginKey: key})
	}
	return out, nil
}
