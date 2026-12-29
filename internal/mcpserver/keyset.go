package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	coreoidc "github.com/coreos/go-oidc/v3/oidc"
)

const (
	// keyFetchTimeout bounds one request to the authorization server. The
	// default client has no limit, and every token would wait on a hung one.
	keyFetchTimeout = 10 * time.Second

	// keyMaxAge is how long fetched signing keys are trusted before they are
	// fetched again, so a key the authorization server withdrew stops working
	// here too.
	keyMaxAge = time.Hour

	// keyRefreshWait is how long a request waits for that. After it, or if the
	// authorization server gives no answer, the keys already here still count.
	keyRefreshWait = 3 * time.Second

	// keyFetchEvery and keyFetchBurst limit how often keys are fetched. A token
	// naming a key id nobody knows asks for a fetch, and anyone can send one.
	keyFetchEvery = 10 * time.Second
	keyFetchBurst = 3
)

var errKeyFetchLimited = errors.New("signing keys were fetched too recently")

// keySet is a coreoidc.KeySet over the authorization server's published keys
// that adds the limits above to coreoidc's own, which caches keys for good and
// fetches them for every unknown key id.
type keySet struct {
	url    string
	client *http.Client
	now    func() time.Time

	mu      sync.Mutex
	current *fetchedKeys
	next    *fetchedKeys // being fetched to replace current
	tokens  float64      // fetches allowed right now
	refill  time.Time    // when tokens was last brought up to date
}

// fetchedKeys is one generation of keys.
type fetchedKeys struct {
	set *coreoidc.RemoteKeySet
	// at is when they first arrived, zero before that. Guarded by keySet.mu.
	at time.Time
}

func newKeySet(url string, client *http.Client) *keySet {
	k := &keySet{url: url, client: client, now: time.Now, tokens: keyFetchBurst}
	k.current = k.generation()
	return k
}

// generation returns an empty key set that fetches through k's limit.
func (k *keySet) generation() *fetchedKeys {
	g := &fetchedKeys{}
	base := k.client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	client := &http.Client{Timeout: k.client.Timeout, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !k.mayFetch() {
			return nil, errKeyFetchLimited
		}
		resp, err := base.RoundTrip(r)
		if err == nil && resp.StatusCode == http.StatusOK {
			k.mu.Lock()
			if g.at.IsZero() {
				g.at = k.now()
			}
			k.mu.Unlock()
		}
		return resp, err
	})}
	g.set = coreoidc.NewRemoteKeySet(coreoidc.ClientContext(context.Background(), client), k.url)
	return g
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// mayFetch takes one fetch from the allowance, if there is one.
func (k *keySet) mayFetch() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	if !k.refill.IsZero() {
		k.tokens = min(keyFetchBurst, k.tokens+now.Sub(k.refill).Seconds()/keyFetchEvery.Seconds())
	}
	k.refill = now
	if k.tokens < 1 {
		return false
	}
	k.tokens--
	return true
}

// VerifySignature implements coreoidc.KeySet.
func (k *keySet) VerifySignature(ctx context.Context, jwt string) ([]byte, error) {
	k.mu.Lock()
	current := k.current
	var next *fetchedKeys
	if !current.at.IsZero() && k.now().Sub(current.at) >= keyMaxAge {
		if k.next == nil {
			k.next = k.generation()
		}
		next = k.next
	}
	k.mu.Unlock()
	if next == nil {
		return current.set.VerifySignature(ctx, jwt)
	}

	waitCtx, cancel := context.WithTimeout(ctx, keyRefreshWait)
	payload, err := next.set.VerifySignature(waitCtx, jwt)
	cancel()
	k.mu.Lock()
	arrived := !next.at.IsZero()
	if arrived && k.next == next {
		k.current, k.next = next, nil
	}
	k.mu.Unlock()
	if arrived {
		return payload, err
	}
	return current.set.VerifySignature(ctx, jwt)
}
