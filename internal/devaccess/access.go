// Package devaccess plays Cloudflare Access. It signs people in with proofs of its own, which
// internal/access checks as it checks the real ones. Only the development program and tests use it.
package devaccess

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/rossetv/yandex-mcp/internal/access"
)

const (
	keyID    = "pretend-key"
	keysPath = "/cdn-cgi/access/certs"
	lasts    = 24 * time.Hour
)

// Access is one team with a signing key of its own. It is a transport as well: put in the place of
// http.DefaultTransport, it answers for the team's host, and nothing reaches any other.
type Access struct {
	team      string
	audiences map[access.Part]string
	key       *rsa.PrivateKey
	keys      []byte // the public half, in Cloudflare's form
}

// New takes what access.New takes.
func New(team string, audiences map[access.Part]string) (*Access, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	keys, err := json.Marshal(map[string]any{"keys": []any{map[string]any{
		"kid": keyID, "kty": "RSA", "alg": "RS256", "use": "sig",
		"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}}})
	if err != nil {
		return nil, err
	}
	return &Access{team: team, audiences: audiences, key: key, keys: keys}, nil
}

// RoundTrip gives the team's public keys.
func (a *Access) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_ = r.Body.Close()
	}
	if r.URL.Scheme != "https" || r.URL.Host != a.team {
		return nil, fmt.Errorf("the development program calls nobody outside, and this was for %s", r.URL.Host)
	}
	status, body := http.StatusOK, a.keys
	if r.URL.Path != keysPath {
		status, body = http.StatusNotFound, nil
	}
	return &http.Response{
		StatusCode: status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header:        http.Header{"Content-Type": {"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)), Request: r,
	}, nil
}

// Proof signs somebody in to one part of the site.
func (a *Access) Proof(email string, part access.Part) (string, error) {
	now := time.Now()
	t := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": "https://" + a.team, "aud": []string{a.audiences[part]}, "email": email, "type": "app",
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(lasts).Unix(),
	})
	t.Header["kid"] = keyID
	return t.SignedString(a.key)
}

// Front stands before the app and puts the proof of one person on everything it passes on: email, or the
// address in the dev-as cookie, so that one running program can be tried as each person in turn.
func (a *Access) Front(app http.Handler, email string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.Clone(r.Context())
		r.Header.Del(access.Header)
		who := email
		if c, err := r.Cookie("dev-as"); err == nil && c.Value != "" {
			who = c.Value
		}
		if part := partOf(r.URL.Path); part != "" {
			proof, err := a.Proof(who, part)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			r.Header.Set(access.Header, proof)
		}
		app.ServeHTTP(w, r)
	})
}

func partOf(path string) access.Part {
	under := func(root string) bool { return path == root || strings.HasPrefix(path, root+"/") }
	switch {
	case under("/mcp"):
		return access.MCP
	}
	return access.Site
}
