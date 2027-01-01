package toolconn

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"
)

// The labels keep the two uses of the hub's secret apart, and name the format:
// a change to it needs new ones.
const (
	grantLabel  = "scrim tool connection grant v1"
	cookieLabel = "scrim tool connection cookie v1"
	seedBytes   = 32
)

// Key is the browser's half of the key. The zero Key opens nothing.
type Key struct {
	seed [seedBytes]byte
	ok   bool
}

// Valid reports whether the browser sent a key of its session.
func (k Key) Valid() bool { return k.ok }

// NewKey makes the browser's half for a new sign-in, as its cookie's value. The
// hub keeps no copy. The value also carries proof of which session it was made
// for, so another session's is refused rather than used.
func (m *Manager) NewKey(session string) string {
	seed := make([]byte, seedBytes)
	_, _ = rand.Read(seed) // never fails: crypto/rand ends the process instead
	return base64.RawURLEncoding.EncodeToString(append(seed, m.keyProof(session, seed)...))
}

// ReadKey reads the cookie value that session's browser sent.
func (m *Manager) ReadKey(session, value string) Key {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) != seedBytes+sha256.Size || session == "" {
		return Key{}
	}
	seed, proof := raw[:seedBytes], raw[seedBytes:]
	if !hmac.Equal(proof, m.keyProof(session, seed)) {
		return Key{}
	}
	return Key{seed: [seedBytes]byte(seed), ok: true}
}

func (m *Manager) keyProof(session string, seed []byte) []byte {
	mac := hmac.New(sha256.New, m.cookieKey)
	mac.Write(fields(session, string(seed)))
	return mac.Sum(nil)
}

// grantKey joins the two halves.
func (m *Manager) grantKey(k Key) []byte {
	return derive(k.seed[:], m.secret, grantLabel)
}

func derive(secret, salt []byte, label string) []byte {
	key, err := hkdf.Key(sha256.New, secret, salt, label, 32)
	if err != nil {
		panic("toolconn: " + err.Error()) // only for a key longer than HKDF can make
	}
	return key
}

// token is a grant's contents.
type token struct {
	Access  string `json:"access"`
	Refresh string `json:"refresh,omitempty"`
	// Expiry is when Access ends, zero if the server didn't say.
	Expiry time.Time `json:"expiry,omitzero"`
	// Resource is what the login was issued for.
	Resource string `json:"resource"`
	// ClientID is the registered public client that was issued this personal grant.
	ClientID string `json:"client_id,omitempty"`
}

var errSealed = errors.New("toolconn: this key does not open the grant")

func seal(key []byte, r record, srv *Server, t token) ([]byte, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(t)
	if err != nil {
		return nil, errors.New("toolconn: encoding a grant failed")
	}
	nonce := make([]byte, aead.NonceSize())
	_, _ = rand.Read(nonce)
	return aead.Seal(nonce, nonce, plain, boundTo(r, srv)), nil
}

func unseal(key []byte, r record, srv *Server) (token, error) {
	aead, err := newAEAD(key)
	if err != nil || len(r.Sealed) < aead.NonceSize() {
		return token{}, errSealed
	}
	n := aead.NonceSize()
	plain, err := aead.Open(nil, r.Sealed[:n], r.Sealed[n:], boundTo(r, srv))
	if err != nil {
		return token{}, errSealed
	}
	var t token
	if json.Unmarshal(plain, &t) != nil || t.Access == "" && (!srv.Personal || t.ClientID == "" || t.Refresh == "") {
		return token{}, errSealed
	}
	return t, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// boundTo is everything a grant is good for, authenticated along with it. Moved
// to another person, session, server or a later login of the same one, it no
// longer opens. Nor does it after the operator points the name at another
// address or authorization server, which must not be sent the old login.
func boundTo(r record, srv *Server) []byte {
	aad := fields(grantLabel, r.Subject, r.Session, r.ID, srv.Name, srv.URL, srv.Issuer, srv.ClientID)
	if r.Connector != "" || srv.Personal {
		aad = append(aad, fields(r.Connector, srv.epoch)...)
	}
	return aad
}

// fields joins values so that no two lists of them give the same bytes.
func fields(values ...string) []byte {
	var out []byte
	for _, v := range values {
		out = binary.BigEndian.AppendUint64(out, uint64(len(v)))
		out = append(out, v...)
	}
	return out
}
