package wolt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var errBadToken error = &shapeError{"wolt: the token answer has an unexpected shape"}

const (
	pathToken = "/v1/wauth2/access_token"
	// A bounded read: a token answer is small.
	tokenAnswerLimit = 1 << 20
)

// Tokens is a Wolt session: the short-lived access token and the long-lived refresh token.
type Tokens struct {
	Access    string
	Refresh   string
	ExpiresAt time.Time
}

// Refresh trades a refresh token for new tokens. Wolt may or may not rotate the refresh token;
// when the answer has none, the old one is kept. A definite refusal gives ErrSignedOut; anything
// else that goes wrong is a *TransientError (or the context's error).
func (c *Client) Refresh(ctx context.Context, refreshToken string) (Tokens, error) {
	t, err := c.tokenCall(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	})
	if err == nil && t.Refresh == "" {
		t.Refresh = refreshToken
	}
	return t, err
}

// ExchangeSignInToken trades the token of an emailed sign-in link for new tokens.
func (c *Client) ExchangeSignInToken(ctx context.Context, token string) (Tokens, error) {
	t, err := c.tokenCall(ctx, url.Values{
		"grant_type": {"email_login"},
		"token":      {token},
		"audience":   {"wolt-com"},
	})
	// A session that cannot be refreshed is no link, and the emailed token is spent: trying again cannot work.
	if err == nil && t.Refresh == "" {
		return Tokens{}, fmt.Errorf("%w: %w", ErrSignedOut, errBadToken)
	}
	return t, err
}

// refusals are the error codes that mean the token itself is no good.
var refusals = map[string]bool{
	"invalid_grant": true, "invalid_token": true, "expired_token": true, "token_expired": true,
}

// invalidCredentials is the error_code of the 401 Wolt gives a token it no longer accepts.
const invalidCredentials = 126

func (c *Client) tokenCall(ctx context.Context, form url.Values) (Tokens, error) {
	if c.err != nil {
		return Tokens{}, c.err
	}
	u, err := url.Parse(c.bases[HostAuth])
	if err != nil {
		return Tokens{}, errBadBase
	}
	u.Path = pathToken
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, &TransientError{Reason: "the request could not be made", cause: "the request to wolt could not be made"}
	}
	c.setBrowser(req.Header, c.identity(ctx), "empty", "cors")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if err := c.limiter.Wait(ctx); err != nil {
		return Tokens{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Tokens{}, ctx.Err()
		}
		return Tokens{}, cleanTransport(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, tokenAnswerLimit))
	if err != nil {
		return Tokens{}, &TransientError{Reason: "the answer could not be read", cause: "wolt's answer could not be read"}
	}
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
		var e struct {
			Error string `json:"error"`
			Code  int    `json:"error_code"`
		}
		if json.Unmarshal(raw, &e) == nil &&
			(refusals[e.Error] || resp.StatusCode == http.StatusUnauthorized && e.Code == invalidCredentials) {
			return Tokens{}, ErrSignedOut
		}
	}
	if resp.StatusCode/100 != 2 {
		return Tokens{}, &TransientError{Reason: "token endpoint status " + http.StatusText(resp.StatusCode), cause: answered(resp.StatusCode)}
	}
	var a struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		// Garbled or truncated text may pass on a retry; a well-formed answer of the wrong shape will not.
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			return Tokens{}, &TransientError{Reason: "the answer is not JSON", cause: "wolt's answer was not JSON"}
		}
		return Tokens{}, errBadToken
	}
	if a.Access == "" {
		return Tokens{}, errBadToken
	}
	return Tokens{Access: a.Access, Refresh: a.Refresh, ExpiresAt: c.now().Add(lifetime(a.ExpiresIn))}, nil
}

// lifetime is a token's life from expires_in seconds, kept between five minutes and a day so that a
// missing or absurd value neither forces a refresh on every call (a token with under two minutes
// left already counts as spent) nor overflows.
func lifetime(seconds int64) time.Duration {
	const lo, hi = 300, 24 * 3600
	return time.Duration(min(max(seconds, lo), hi)) * time.Second
}
