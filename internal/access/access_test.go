package access

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const team = "example.cloudflareaccess.com"

var (
	noon      = time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	audiences = map[Part]string{Site: "tag-site", MCP: "tag-mcp"}
	firstKey  = newKey()
	secondKey = newKey()
)

func newKey() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
}

// cloudflare stands in for the team's key server.
type cloudflare struct {
	handler atomic.Pointer[http.HandlerFunc]
	asked   atomic.Int32
}

func (c *cloudflare) answer(h http.HandlerFunc) { c.handler.Store(&h) }

func (c *cloudflare) publish(list map[string]*rsa.PrivateKey) {
	body := keyListJSON(list)
	c.answer(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })
}

func keyListJSON(list map[string]*rsa.PrivateKey) []byte {
	entries := []map[string]string{}
	for id, key := range list {
		entries = append(entries, map[string]string{
			"kid": id, "kty": "RSA", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		})
	}
	body, err := json.Marshal(map[string]any{"keys": entries})
	if err != nil {
		panic(err)
	}
	return body
}

// start gives a checker at noon whose team publishes firstKey as "first", and a way to set its clock.
func start(t *testing.T) (*Checker, *cloudflare, func(time.Time)) {
	t.Helper()
	cf := &cloudflare{}
	cf.publish(map[string]*rsa.PrivateKey{"first": firstKey})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cf.asked.Add(1)
		if r.Host != team || r.URL.Path != "/cdn-cgi/access/certs" {
			http.NotFound(w, r)
			return
		}
		(*cf.handler.Load())(w, r)
	}))
	t.Cleanup(server.Close)

	c := New(team, audiences)
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = "example.com" // the name in the test server's certificate
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	c.keys.client.Transport = transport

	var clock atomic.Pointer[time.Time]
	set := func(now time.Time) { clock.Store(&now) }
	set(noon)
	c.now = func() time.Time { return *clock.Load() }
	return c, cf, set
}

// goodClaims are Alex's for the site, good from noon for a day.
func goodClaims() jwt.MapClaims {
	return jwt.MapClaims{
		"iss": "https://" + team, "aud": []string{"tag-site"}, "email": "alex@example.com", "type": "app",
		"iat": noon.Unix(), "nbf": noon.Unix(), "exp": noon.Add(24 * time.Hour).Unix(),
	}
}

func with(name string, value any) jwt.MapClaims {
	c := goodClaims()
	c[name] = value
	return c
}

func without(name string) jwt.MapClaims {
	c := goodClaims()
	delete(c, name)
	return c
}

func sign(method jwt.SigningMethod, keyID any, key any, c jwt.MapClaims) http.Header {
	token := jwt.NewWithClaims(method, c)
	if keyID != nil {
		token.Header["kid"] = keyID
	}
	proof, err := token.SignedString(key)
	if err != nil {
		panic(err)
	}
	return http.Header{Header: {proof}}
}

func proofBy(keyID string, key *rsa.PrivateKey) http.Header {
	return sign(jwt.SigningMethodRS256, keyID, key, goodClaims())
}

func mustPass(t *testing.T, c *Checker, h http.Header) {
	t.Helper()
	if email, err := c.Email(h, Site); err != nil || email != "alex@example.com" {
		t.Errorf("a good proof gave %q, %v", email, err)
	}
}

func mustRefuse(t *testing.T, c *Checker, h http.Header) {
	t.Helper()
	if email, err := c.Email(h, Site); err == nil || email != "" {
		t.Errorf("gave %q, %v, want a refusal", email, err)
	}
}

func TestAProofOpensOnlyThePartItWasMadeFor(t *testing.T) {
	t.Parallel()
	c, _, _ := start(t)
	for madeFor, tag := range audiences {
		h := sign(jwt.SigningMethodRS256, "first", firstKey, with("aud", []string{tag}))
		for _, part := range []Part{Site, MCP, "elsewhere", ""} {
			if _, err := c.Email(h, part); (err == nil) != (part == madeFor) {
				t.Errorf("a proof for %q at %q: error %v", madeFor, part, err)
			}
		}
	}
}

func TestAPartWithoutATagIsClosed(t *testing.T) {
	t.Parallel()
	c, _, _ := start(t)
	c.audiences = nil
	for _, aud := range []any{"", []string{}, []string{""}, []string{"", "tag-site"}} {
		mustRefuse(t, c, sign(jwt.SigningMethodRS256, "first", firstKey, with("aud", aud)))
	}
}

func TestAProofThatIsNotRightIsRefused(t *testing.T) {
	t.Parallel()
	rs256 := func(c jwt.MapClaims) http.Header { return sign(jwt.SigningMethodRS256, "first", firstKey, c) }
	good := rs256(goodClaims()).Get(Header)
	parts := strings.Split(good, ".")
	sams := strings.Split(rs256(with("email", "sam@example.com")).Get(Header), ".")

	for name, h := range map[string]http.Header{
		"no header":          {},
		"empty header":       {Header: {""}},
		"not a token":        {Header: {"alex@example.com"}},
		"signature cut off":  {Header: {parts[0] + "." + parts[1] + "."}},
		"another's address":  {Header: {parts[0] + "." + sams[1] + "." + parts[2]}},
		"expired":            rs256(with("exp", noon.Add(-time.Minute).Unix())),
		"no expiry":          rs256(without("exp")),
		"not yet valid":      rs256(with("nbf", noon.Add(time.Minute).Unix())),
		"another team":       rs256(with("iss", "https://other.cloudflareaccess.com")),
		"no issuer":          rs256(without("iss")),
		"unknown audience":   rs256(with("aud", []string{"tag-other"})),
		"no audience":        rs256(without("aud")),
		"no email":           rs256(without("email")),
		"blank email":        rs256(with("email", " \t")),
		"wrong key":          sign(jwt.SigningMethodRS256, "first", secondKey, goodClaims()),
		"key id not listed":  sign(jwt.SigningMethodRS256, "second", firstKey, goodClaims()),
		"no key id":          sign(jwt.SigningMethodRS256, nil, firstKey, goodClaims()),
		"key id not a text":  sign(jwt.SigningMethodRS256, 1, firstKey, goodClaims()),
		"no signature":       sign(jwt.SigningMethodNone, "first", jwt.UnsafeAllowNoneSignatureType, goodClaims()),
		"HMAC of public key": sign(jwt.SigningMethodHS256, "first", firstKey.N.Bytes(), goodClaims()),
		"RS512":              sign(jwt.SigningMethodRS512, "first", firstKey, goodClaims()),
		"PS256":              sign(jwt.SigningMethodPS256, "first", firstKey, goodClaims()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, _, _ := start(t)
			mustRefuse(t, c, h)
		})
	}
}

func TestAProofMadeThisMomentPassesWhenTheClockIsBehind(t *testing.T) {
	t.Parallel()
	c, _, setClock := start(t)
	setClock(noon.Add(-5 * time.Second))
	mustPass(t, c, proofBy("first", firstKey))
}

func TestTheAddressIsGivenTrimmedAndInLowerCase(t *testing.T) {
	t.Parallel()
	c, _, _ := start(t)
	for given, want := range map[string]string{
		" Alex@Example.COM ":       "alex@example.com",
		"Zoë.ÅNGSTRÖM@example.com": "zoë.ångström@example.com",
		"ИВАН+λ@example.com":       "иван+λ@example.com",
	} {
		got, err := c.Email(sign(jwt.SigningMethodRS256, "first", firstKey, with("email", given)), Site)
		if err != nil || got != want {
			t.Errorf("%q: %q, %v, want %q", given, got, err, want)
		}
	}
}

func TestARefusalNeverRepeatsTheProofOrTheAddress(t *testing.T) {
	t.Parallel()
	c, _, _ := start(t)
	for _, h := range []http.Header{
		sign(jwt.SigningMethodRS256, "first", firstKey, with("exp", noon.Add(-time.Hour).Unix())),
		sign(jwt.SigningMethodRS256, "made-up-key", firstKey, goodClaims()),
		{Header: {"alex@example.com"}},
	} {
		_, err := c.Email(h, Site)
		if err == nil {
			t.Fatal("not refused")
		}
		for _, secret := range append(strings.Split(h.Get(Header), "."), "alex@", "made-up-key") {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the refusal holds %q: %v", secret, err)
			}
		}
	}
}

func TestAnUnusableAnswerFromTheKeyServerIsARefusal(t *testing.T) {
	t.Parallel()
	good := keyListJSON(map[string]*rsa.PrivateKey{"first": firstKey})
	for name, answer := range map[string]http.HandlerFunc{
		"error status": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write(good)
		},
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery != "" {
				_, _ = w.Write(good)
				return
			}
			http.Redirect(w, r, r.URL.Path+"?again", http.StatusFound)
		},
		"too large": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(good)
			_, _ = w.Write([]byte(strings.Repeat(" ", maxListBytes)))
		},
		"not a list": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"broken key": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"keys":[{"kid":"first","kty":"RSA"},{"kid":"first","kty":"RSA","n":"!","e":"AQAB"}]}`))
		},
		"line cut": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, cf, _ := start(t)
			cf.answer(answer)
			mustRefuse(t, c, proofBy("first", firstKey))
		})
	}
}

func TestWithoutFreshKeysNobodyGetsInUntilTheyCanBeFetchedAgain(t *testing.T) {
	t.Parallel()
	c, cf, setClock := start(t)
	mustPass(t, c, proofBy("first", firstKey))

	cf.answer(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	setClock(noon.Add(keysLast))
	mustRefuse(t, c, proofBy("first", firstKey))

	cf.publish(map[string]*rsa.PrivateKey{"first": firstKey})
	setClock(noon.Add(keysLast + fetchEvery))
	mustPass(t, c, proofBy("first", firstKey))
}

func TestAKeyThatLeftTheListStopsWorking(t *testing.T) {
	t.Parallel()
	c, cf, setClock := start(t)
	mustPass(t, c, proofBy("first", firstKey))

	cf.publish(map[string]*rsa.PrivateKey{"second": secondKey})
	setClock(noon.Add(keysLast))
	mustRefuse(t, c, proofBy("first", firstKey))
	mustPass(t, c, proofBy("second", secondKey))
}

func TestANewKeyWorksAsSoonAsItIsUsed(t *testing.T) {
	t.Parallel()
	c, cf, setClock := start(t)
	mustPass(t, c, proofBy("first", firstKey))

	cf.publish(map[string]*rsa.PrivateKey{"first": firstKey, "second": secondKey})
	setClock(noon.Add(fetchEvery))
	mustPass(t, c, proofBy("second", secondKey))
	mustPass(t, c, proofBy("first", firstKey))
}

func TestMadeUpKeyIDsDoNotHammerCloudflare(t *testing.T) {
	t.Parallel()
	c, cf, setClock := start(t)
	for i := range 20 {
		mustRefuse(t, c, proofBy(fmt.Sprint("made-up-", i), secondKey))
	}
	if n := cf.asked.Load(); n != 1 {
		t.Errorf("20 made-up key ids at once made %d requests, want 1", n)
	}
	mustPass(t, c, proofBy("first", firstKey))

	setClock(noon.Add(fetchEvery))
	mustRefuse(t, c, proofBy("made-up", secondKey))
	if n := cf.asked.Load(); n != 2 {
		t.Errorf("%d requests after the wait, want 2", n)
	}
}

func TestRequestsAtTheSameTimeShareOneFetch(t *testing.T) {
	t.Parallel()
	c, cf, _ := start(t)
	h := proofBy("first", firstKey)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() { mustPass(t, c, h) })
	}
	wg.Wait()
	if n := cf.asked.Load(); n != 1 {
		t.Errorf("%d requests, want 1", n)
	}
}

func TestASlowKeyServerDoesNotHoldUpAKeyAlreadyKnown(t *testing.T) {
	t.Parallel()
	c, cf, setClock := start(t)
	mustPass(t, c, proofBy("first", firstKey))

	asked, release := make(chan struct{}), make(chan struct{})
	cf.answer(func(http.ResponseWriter, *http.Request) {
		close(asked)
		<-release
	})
	setClock(noon.Add(fetchEvery))
	unknown := make(chan struct{})
	go func() {
		defer close(unknown)
		mustRefuse(t, c, proofBy("made-up", secondKey))
	}()
	<-asked

	known := make(chan struct{})
	go func() {
		defer close(known)
		mustPass(t, c, proofBy("first", firstKey))
	}()
	select {
	case <-known:
	case <-unknown:
		t.Error("the known key waited for the fetch")
	}
	close(release)
	<-unknown
	<-known
}
