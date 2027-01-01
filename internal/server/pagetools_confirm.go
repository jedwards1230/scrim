package server

import (
	"crypto/rand"
	"crypto/sha256"
	"sync"
	"time"
)

const (
	pageToolConfirmationTTL  = 45 * time.Second
	maxPageToolConfirmations = 256
)

// pageToolBinding holds everything that must still be true when the shell
// answers. It keeps only a digest of the exact JSON bytes sent to the tool.
type pageToolBinding struct {
	subject, session, canvas, frame, server, tool string
	grant                                         pageToolGrant
	arguments                                     [sha256.Size]byte
}

type pageToolPending struct {
	token   string
	expires time.Time
	binding pageToolBinding
}

// pageToolConfirmations keeps at most one challenge per browser session. A
// different tab can replace it, but cannot inherit its consent. A restart
// discards all outstanding challenges.
type pageToolConfirmations struct {
	mu      sync.Mutex
	pending map[string]pageToolPending // browser session ID
}

func (p *pageToolConfirmations) issue(b pageToolBinding, now time.Time) (pageToolPending, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending == nil {
		p.pending = make(map[string]pageToolPending)
	}
	if _, replacing := p.pending[b.session]; !replacing && len(p.pending) >= maxPageToolConfirmations {
		for key, c := range p.pending {
			if !now.Before(c.expires) {
				delete(p.pending, key)
			}
		}
		if len(p.pending) >= maxPageToolConfirmations {
			return pageToolPending{}, false
		}
	}
	c := pageToolPending{token: rand.Text(), expires: now.Add(pageToolConfirmationTTL), binding: b}
	p.pending[b.session] = c
	return c, true
}

func (p *pageToolConfirmations) use(token string, b pageToolBinding, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	c, ok := p.pending[b.session]
	if !ok || c.token != token {
		return false
	}
	delete(p.pending, b.session)
	return now.Before(c.expires) && c.binding == b
}

type pageToolChallenge struct {
	Code      string `json:"code"`
	Token     string `json:"token"`
	Endpoint  string `json:"endpoint"`
	Arguments string `json:"arguments"` // An opaque JSON string in the shell, so it needn't parse its numbers.
	ExpiresMS int64  `json:"expires_ms"`
}

func (*pageToolChallenge) Error() string { return "this action needs confirmation" }
