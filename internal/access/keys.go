package access

import (
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// keysLast bounds how long a key that has left Cloudflare's list goes on working.
	keysLast = time.Hour
	// fetchEvery keeps made-up key ids from turning into requests to Cloudflare.
	fetchEvery   = 10 * time.Second
	fetchTimeout = 10 * time.Second
	maxListBytes = 1 << 20
)

// keys holds the team's public keys in memory.
type keys struct {
	url    string
	client *http.Client
	list   atomic.Pointer[keyList]

	fetching sync.Mutex // one fetch at a time; a key already in the list never waits for it
	lastTry  time.Time
}

type keyList struct {
	byID  map[string]*rsa.PublicKey
	until time.Time
}

func newKeys(url string) *keys {
	return &keys{
		url: url,
		// The default transport goes through HTTPS_PROXY.
		client: &http.Client{
			Timeout: fetchTimeout,
			// Only the team's own host may say which keys are genuine.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (k *keys) get(id string, now time.Time) (*rsa.PublicKey, error) {
	if key := k.known(id, now); key != nil {
		return key, nil
	}

	k.fetching.Lock()
	defer k.fetching.Unlock()
	// Another request may have fetched the list while this one waited.
	if key := k.known(id, now); key != nil {
		return key, nil
	}
	if !k.lastTry.IsZero() && now.Sub(k.lastTry) < fetchEvery {
		return nil, errors.New("unknown key, and the keys were asked for a moment ago")
	}
	k.lastTry = now
	byID, err := k.fetch()
	if err != nil {
		return nil, fmt.Errorf("fetching the keys: %w", err)
	}
	k.list.Store(&keyList{byID: byID, until: now.Add(keysLast)})
	if key := byID[id]; key != nil {
		return key, nil
	}
	return nil, errors.New("unknown key")
}

func (k *keys) known(id string, now time.Time) *rsa.PublicKey {
	list := k.list.Load()
	if list == nil || !now.Before(list.until) {
		return nil
	}
	return list.byID[id]
}

// fetch does not take the request's context: others wait for the same answer.
func (k *keys) fetch() (map[string]*rsa.PublicKey, error) {
	resp, err := k.client.Get(k.url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the answer was %d", resp.StatusCode)
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, resp.Body, maxListBytes))
	if err != nil {
		return nil, err
	}
	var answer struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, errors.New("the answer is not a list of keys")
	}
	byID := make(map[string]*rsa.PublicKey)
	for _, j := range answer.Keys {
		if key := j.rsa(); key != nil {
			byID[j.ID] = key
		}
	}
	if len(byID) == 0 {
		return nil, errors.New("the answer holds no usable key")
	}
	return byID, nil
}

type jwk struct {
	ID       string `json:"kid"`
	Type     string `json:"kty"`
	Modulus  string `json:"n"`
	Exponent string `json:"e"`
}

// rsa gives nil for a key that cannot have signed a proof.
func (j jwk) rsa() *rsa.PublicKey {
	if j.ID == "" || j.Type != "RSA" {
		return nil
	}
	n, errN := base64.RawURLEncoding.DecodeString(j.Modulus)
	e, errE := base64.RawURLEncoding.DecodeString(j.Exponent)
	exponent := new(big.Int).SetBytes(e)
	if errN != nil || errE != nil || len(n) == 0 || !exponent.IsInt64() {
		return nil
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exponent.Int64())}
}
