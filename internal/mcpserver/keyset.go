package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	coreoidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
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

	// maxKeyBytes bounds the key set read into memory.
	maxKeyBytes = 1 << 20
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
	retryAt time.Time    // after next gave no answer, when to wait for it again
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
		// r.Response is set on the further hops of a redirected fetch.
		if r.Response == nil && !k.mayFetch() {
			return nil, errKeyFetchLimited
		}
		resp, err := base.RoundTrip(r)
		if err != nil || resp.StatusCode != http.StatusOK {
			return resp, err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxKeyBytes))
		_ = resp.Body.Close()
		if err == nil {
			body, err = usableKeys(body)
		}
		if err != nil {
			return nil, err
		}
		resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		k.mu.Lock()
		if g.at.IsZero() {
			g.at = k.now()
		}
		k.mu.Unlock()
		return resp, nil
	})}
	g.set = coreoidc.NewRemoteKeySet(coreoidc.ClientContext(context.Background(), client), k.url)
	return g
}

// usableKeys returns the key set in body without the keys that don't parse. A
// set with none left is an error, so an answer that is no key set (an error page
// sent with a 200, say) can't take the place of keys that work.
func usableKeys(body []byte) ([]byte, error) {
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, errors.New("the signing keys are not a JSON key set")
	}
	set.Keys = slices.DeleteFunc(set.Keys, func(raw json.RawMessage) bool {
		return json.Unmarshal(raw, new(jose.JSONWebKey)) != nil
	})
	if len(set.Keys) == 0 {
		return nil, errors.New("no usable signing keys")
	}
	return json.Marshal(set)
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
	if k.next != nil && !k.next.at.IsZero() {
		k.current, k.next = k.next, nil // arrived after everybody stopped waiting
	}
	current := k.current
	var next *fetchedKeys
	if now := k.now(); !current.at.IsZero() && now.Sub(current.at) >= keyMaxAge && !now.Before(k.retryAt) {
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
	gaveUp := waitCtx.Err() != nil
	cancel()
	k.mu.Lock()
	arrived := !next.at.IsZero()
	if arrived && k.next == next {
		k.current, k.next = next, nil
	}
	if !arrived {
		// Don't make every request wait while the server hangs.
		k.retryAt = k.now().Add(keyFetchEvery)
		if !gaveUp && k.next == next {
			// That fetch is over. The set may still hand its failure to the
			// next caller, so the retry starts with a new one.
			k.next = nil
		}
	}
	k.mu.Unlock()
	if arrived {
		return payload, err
	}
	return current.set.VerifySignature(ctx, jwt)
}
