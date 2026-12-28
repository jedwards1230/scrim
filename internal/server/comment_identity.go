package server

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"

	"github.com/jedwards1230/scrim/internal/agentconn"
	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/device"
	"github.com/jedwards1230/scrim/internal/identity"
)

type reviewer struct {
	claims                   identity.Claims
	principal, author, agent string
	browser                  bool
	// What they may do on one canvas. Unset until commentsLocked decides it.
	participant, moderator bool
}

func (a reviewer) canManage(author string) bool {
	return a.moderator || (a.participant && a.principal == author)
}

// Even two agents of one account have different inboxes. Include the
// account binding so a legacy device rebound after recovery inherits neither
// authorship nor assignments. The opaque key is not a credential.
func reviewKey(kind, person, id string) string {
	sum := sha256.Sum256([]byte(kind + ":" + id + ":" + person))
	return hex.EncodeToString(sum[:])
}

func reviewLabel(c identity.Claims) string {
	if c.Account == "" {
		return c.Email
	}
	if len(c.Addresses) > 0 {
		return c.Addresses[0]
	}
	// An unverified display email might be somebody else's bound address.
	return "Account " + reviewKey("account", c.Account, "")[:10]
}

// The gate checks the credential on entry. Recheck after waiting for the
// canvas lock; never derive an agent from an untrusted header or request body.
func (s *Server) reviewer(r *http.Request) (reviewer, bool) {
	c := claimsFrom(r.Context())
	if c.Admin {
		return reviewer{claims: c, principal: "admin", author: "Hub administrator"}, true
	}
	if !c.Authenticated() {
		return reviewer{}, false
	}
	tok := deviceFrom(r.Context())
	actor := s.agentActorOf(r, c, tok)
	session := sessionIDFrom(r.Context())
	if disabled, err := s.accountDisabled(c, tok, session != "", actor != nil); err != nil || disabled {
		return reviewer{}, false
	}
	if s.HubMode() == HubModeAccounts {
		if c.Account == "" {
			return reviewer{}, false
		}
		rec, ok, err := s.accounts.Lookup(c.Account)
		if err != nil || !ok || rec.Disabled {
			return reviewer{}, false
		}
		c.Addresses = rec.BoundEmails
		if tok != nil {
			c.Groups = rec.Groups
		}
	}
	person := "email:" + c.Email
	if c.Account != "" {
		person = "sub:" + c.Account
	}
	a := reviewer{claims: c, author: reviewLabel(c)}
	switch {
	case tok != nil:
		live, ok, err := s.devices.Active(tok.ID)
		if err != nil || !ok || !s.ownsDevice(c, live) {
			return reviewer{}, false
		}
		a.principal = reviewKey("device", person, live.ID)
		a.agent = "Device: " + live.Name
	case actor != nil:
		if ok, err := s.admitAgent(*actor); err != nil || !ok {
			return reviewer{}, false
		}
		a.principal = reviewKey("oauth", person, agentconn.RecordID(actor.subject, actor.clientID))
		a.agent = "OAuth: " + actor.clientID
		if actor.clientID == "" {
			a.agent = "Forwarded agent"
		}
	case session != "" && s.sessionLive(session):
		a.principal = reviewKey("session", person, "")
		a.browser = true
	default:
		return reviewer{}, false
	}
	return a, true
}

type commentAgent struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Label string `json:"label"`
}

// Never expose another person's device directory. A connection can opt in
// by posting as an Editor with offer_assignment. Its post identifies that
// one endpoint, not every client the person owns. Nothing is guessed from
// an address, and a revoked registration is not a candidate.
func (s *Server) commentAgents(a reviewer, owner canvas.Ref, grants []canvas.Grant, d discussion) ([]commentAgent, error) {
	out := []commentAgent{}
	if !a.browser || !a.moderator {
		return out, nil
	}
	offers := map[string]map[string]bool{a.claims.Account: nil}
	for _, t := range d.Threads {
		for _, m := range t.Messages {
			if m.Offer == "" || m.Offer == a.claims.Account {
				continue
			}
			if offers[m.Offer] == nil {
				offers[m.Offer] = make(map[string]bool)
			}
			offers[m.Offer][m.Principal] = true
		}
	}
	for sub, allowed := range offers {
		rec, ok, err := s.accounts.Lookup(sub)
		if err != nil {
			return nil, err
		}
		if !ok || rec.Disabled {
			continue
		}
		// Discovery uses the account's last signed-in groups. Inbox access is
		// independently evaluated from the presenting credential on every call.
		c := identity.Claims{Account: sub, Subject: sub, Addresses: rec.BoundEmails, Groups: rec.Groups}
		if !c.Can(identity.ManageComments, owner, grants) {
			continue
		}
		ownerLabel := reviewLabel(c)
		add := func(kind, id, name, label string) {
			key := reviewKey(kind, "sub:"+sub, id)
			if allowed != nil && !allowed[key] {
				return
			}
			if sub != a.claims.Account {
				label += " · " + ownerLabel
			}
			// The saved assignment keeps its full identity for every reader.
			out = append(out, commentAgent{
				ID: key, Name: ownerLabel + " · " + name + " · " + key[:8], Label: label,
			})
		}
		devices, err := s.devices.ListFunc(func(dev device.Device) bool { return s.ownsDevice(c, dev) })
		if err != nil {
			return nil, err
		}
		for _, dev := range devices {
			if !dev.Revoked && !s.devices.Expired(dev) && !isAdminOwner(dev.OwnerEmail) {
				add("device", dev.ID, "Device: "+dev.Name, dev.Name)
			}
		}
		agents, err := s.agents.List(sub)
		if err != nil {
			return nil, err
		}
		for _, agent := range agents {
			if !agent.Revoked() && agent.ClientID != "" {
				label := "OAuth: " + agent.ClientID
				add("oauth", agent.ID, label, label)
			}
		}
	}
	counts := make(map[string]int, len(out))
	for _, agent := range out {
		counts[agent.Label]++
	}
	for i, agent := range out {
		if counts[agent.Label] > 1 {
			out[i].Label += " · " + agent.ID[:8]
		}
	}
	slices.SortFunc(out, func(x, y commentAgent) int { return strings.Compare(x.Label, y.Label) })
	return out, nil
}
