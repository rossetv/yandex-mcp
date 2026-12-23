// Package access checks the proof Cloudflare Access sends with every request.
package access

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
)

// Header is where Cloudflare Access puts its proof.
const Header = "Cf-Access-Jwt-Assertion"

// clockSkew is allowed because a proof is sent the moment it is made, when this machine's clock may still be behind.
const clockSkew = 30 * time.Second

// Part is a part of the site with an Access application of its own.
type Part string

const (
	Site Part = "site"
	MCP  Part = "mcp"
)

// Checker is safe for concurrent use.
type Checker struct {
	issuer    string
	audiences map[Part]string
	keys      *keys
	now       func() time.Time
}

// New takes the team's host, such as example.cloudflareaccess.com, and the audience tag of each part.
func New(team string, audiences map[Part]string) *Checker {
	issuer := "https://" + team
	return &Checker{
		issuer:    issuer,
		audiences: audiences,
		keys:      newKeys(issuer + "/cdn-cgi/access/certs"),
		now:       time.Now,
	}
}

type claims struct {
	jwt.RegisteredClaims
	Email string `json:"email"`
}

// Email gives the address, without surrounding spaces and in lower case, of whoever the proof in these headers was made for.
// Any error is a refusal. Its text holds no address, proof or key, so it may be logged.
func (c *Checker) Email(h http.Header, part Part) (string, error) {
	audience := c.audiences[part]
	if audience == "" {
		return "", fmt.Errorf("no audience tag for the part %q", part)
	}
	proof := h.Get(Header)
	if proof == "" {
		return "", errors.New("no proof")
	}

	var got claims
	var keyErr error
	_, err := jwt.ParseWithClaims(proof, &got, func(t *jwt.Token) (key any, _ error) {
		key, keyErr = c.key(t)
		return key, keyErr
	},
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithIssuer(c.issuer),
		jwt.WithAudience(audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(clockSkew),
		jwt.WithTimeFunc(c.now),
	)
	if err != nil {
		return "", refusal{reason(err, keyErr), err}
	}

	if strings.ContainsFunc(got.Email, unaccepted) {
		return "", errors.New("proof refused: its email address holds a character that is not accepted")
	}
	email := strings.Trim(got.Email, " ")
	if email == "" {
		return "", errors.New("proof refused: it names no email address")
	}
	return strings.ToLower(email), nil
}

// unaccepted reports a character an address may not hold: a space other than the ASCII one, text that could
// not be decoded, or a capital that upper-casing its small letter does not give back.
func unaccepted(r rune) bool {
	l := unicode.ToLower(r)
	return r == utf8.RuneError || r != ' ' && unicode.IsSpace(r) || l != r && unicode.ToUpper(l) != r
}

// refusal keeps the library's error for errors.Is, while its own text is fixed words.
type refusal struct {
	reason string
	cause  error
}

func (r refusal) Error() string { return "proof refused: " + r.reason }
func (r refusal) Unwrap() error { return r.cause }

var reasons = []struct {
	err  error
	text string
}{
	{jwt.ErrTokenMalformed, "it is malformed"},
	{jwt.ErrTokenSignatureInvalid, "bad signature or signing method"},
	{jwt.ErrTokenUnverifiable, "its signing method cannot be used"},
	{jwt.ErrTokenExpired, "it has expired"},
	{jwt.ErrTokenNotValidYet, "it is not valid yet"},
	{jwt.ErrTokenInvalidAudience, "wrong audience"},
	{jwt.ErrTokenInvalidIssuer, "wrong issuer"},
	{jwt.ErrTokenRequiredClaimMissing, "a required claim is missing"},
}

func reason(err, keyErr error) string {
	// The key errors are this package's own and quote nothing from the proof.
	if keyErr != nil {
		return keyErr.Error()
	}
	var found []string
	for _, r := range reasons {
		if errors.Is(err, r.err) {
			found = append(found, r.text)
		}
	}
	if found == nil {
		return "it is not valid"
	}
	return strings.Join(found, ", ")
}

func (c *Checker) key(t *jwt.Token) (any, error) {
	id, _ := t.Header["kid"].(string)
	if id == "" {
		return nil, errors.New("it names no key")
	}
	return c.keys.get(id, c.now())
}
