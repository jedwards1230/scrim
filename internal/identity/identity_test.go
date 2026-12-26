package identity

import (
	"testing"

	"github.com/jedwards1230/scrim/internal/canvas"
)

const (
	linkSecret      = "correct-horse-battery-staple"
	otherLinkSecret = "not-the-secret"
)

func linkGrant(secret string) canvas.Grant {
	return canvas.Grant{Kind: canvas.GrantLink, LinkID: "abc123", LinkSecretHash: canvas.HashLinkSecret(secret)}
}

// TestView is the Open hub's matrix: every person's claims set EmailMatch,
// so the owner and user grants match the email string exactly.
// TestAccountDecisions covers an Accounts hub.
func TestView(t *testing.T) {
	owner := "alice@example.com"
	admin := Claims{Admin: true}
	alice := Claims{Subject: "sub-alice", Email: owner, EmailMatch: true}
	bob := Claims{Subject: "sub-bob", Email: "bob@example.com", Groups: []string{"eng", "ops"}, EmailMatch: true}
	anon := Claims{}

	tests := []struct {
		name         string
		owner        string
		grants       []canvas.Grant
		claims       Claims
		presentedKey string
		want         bool
	}{
		{"admin sees any canvas", owner, nil, admin, "", true},
		{"admin sees an unowned canvas", "", nil, admin, "", true},
		{"owner sees own canvas", owner, nil, alice, "", true},
		{"non-owner without grant is denied", owner, nil, bob, "", false},
		{"anonymous without grant is denied", owner, nil, anon, "", false},

		{"empty owner never matches empty email", "", nil, anon, "", false},
		{"empty owner never matches admin-string email", "", nil, Claims{Email: "admin", EmailMatch: true}, "", false},

		{"user grant matches the target email", owner, []canvas.Grant{{Kind: canvas.GrantUser, Target: "bob@example.com"}}, bob, "", true},
		{"user grant rejects a different email", owner, []canvas.Grant{{Kind: canvas.GrantUser, Target: "carol@example.com"}}, bob, "", false},
		{"user grant never matches an anonymous empty email", owner, []canvas.Grant{{Kind: canvas.GrantUser, Target: ""}}, anon, "", false},

		{"group grant matches a member", owner, []canvas.Grant{{Kind: canvas.GrantGroup, Target: "eng"}}, bob, "", true},
		{"group grant rejects a non-member", owner, []canvas.Grant{{Kind: canvas.GrantGroup, Target: "finance"}}, bob, "", false},
		{"empty-target group grant never matches", owner, []canvas.Grant{{Kind: canvas.GrantGroup, Target: ""}}, Claims{Email: "x@y", Groups: []string{""}, EmailMatch: true}, "", false},

		{"everyone grant matches any authenticated caller", owner, []canvas.Grant{{Kind: canvas.GrantEveryone}}, bob, "", true},
		{"everyone grant matches a subject-only caller", owner, []canvas.Grant{{Kind: canvas.GrantEveryone}}, Claims{Subject: "s"}, "", true},
		{"everyone grant rejects an anonymous caller", owner, []canvas.Grant{{Kind: canvas.GrantEveryone}}, anon, "", false},
		{"everyone grant is not satisfied by a link secret alone", owner, []canvas.Grant{{Kind: canvas.GrantEveryone}}, anon, linkSecret, false},

		{"link grant matches the correct secret (anonymous)", owner, []canvas.Grant{linkGrant(linkSecret)}, anon, linkSecret, true},
		{"link grant rejects a wrong secret", owner, []canvas.Grant{linkGrant(linkSecret)}, anon, otherLinkSecret, false},
		{"link grant rejects an empty presented secret", owner, []canvas.Grant{linkGrant(linkSecret)}, anon, "", false},
		{"link grant with empty stored hash rejects any secret", owner, []canvas.Grant{{Kind: canvas.GrantLink}}, anon, linkSecret, false},
		{"link grant without an id opens nothing", owner, []canvas.Grant{{Kind: canvas.GrantLink, LinkSecretHash: canvas.HashLinkSecret(linkSecret)}}, anon, linkSecret, false},

		{"unknown grant kind is ignored", owner, []canvas.Grant{{Kind: "wat", Target: "bob@example.com"}}, bob, "", false},
		{"any matching grant allows viewing", owner, []canvas.Grant{{Kind: canvas.GrantUser, Target: "nobody@x"}, {Kind: canvas.GrantGroup, Target: "eng"}}, bob, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.claims.WithLink(tc.presentedKey).Can(View, canvas.Ref{Address: tc.owner}, tc.grants); got != tc.want {
				t.Errorf("Can(View, owner=%q, grants=%+v), claims=%+v, key=%q = %v, want %v",
					tc.owner, tc.grants, tc.claims, tc.presentedKey, got, tc.want)
			}
		})
	}
}

// TestOwnerOnly is the Open hub's matrix (EmailMatch); TestAccountDecisions
// covers an Accounts hub.
func TestOwnerOnly(t *testing.T) {
	owner := "alice@example.com"
	tests := []struct {
		name   string
		owner  string
		claims Claims
		want   bool
	}{
		{"admin can write any canvas", owner, Claims{Admin: true}, true},
		{"admin can write an unowned canvas", "", Claims{Admin: true}, true},
		{"owner can write own canvas", owner, Claims{Email: owner, EmailMatch: true}, true},
		{"non-owner cannot write", owner, Claims{Email: "bob@example.com", EmailMatch: true}, false},
		{"anonymous cannot write", owner, Claims{}, false},
		{"group membership confers no owner rights", owner, Claims{Email: "bob@example.com", Groups: []string{"eng"}, EmailMatch: true}, false},
		{"empty owner is not writable by an empty email", "", Claims{}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, a := range []Action{Share, Delete, WriteShared, Manage} {
				if got := tc.claims.Can(a, canvas.Ref{Address: tc.owner}, nil); got != tc.want {
					t.Errorf("Can(%s, owner=%q), claims=%+v = %v, want %v", actionNames[a], tc.owner, tc.claims, got, tc.want)
				}
			}
		})
	}
}

func TestRole(t *testing.T) {
	owner := canvas.Ref{Address: "alice@example.com", Subject: "alice"}
	bob := Claims{Subject: "bob", Account: "bob", Email: "bob@example.com", Addresses: []string{"bob@example.com"}, Groups: []string{"eng"}}
	user := canvas.Grant{Kind: canvas.GrantUser, Target: "Bob@Example.com"}
	group := canvas.Grant{Kind: canvas.GrantGroup, Target: "eng", Role: canvas.RoleCommenter}
	everyone := canvas.Grant{Kind: canvas.GrantEveryone, Role: canvas.RoleEditor}
	link := linkGrant(linkSecret)
	link.Role = canvas.RoleEditor // even malformed metadata cannot promote a link
	for _, tc := range []struct {
		name   string
		claims Claims
		grants []canvas.Grant
		want   Role
		label  string // on the wire, where an owner reads as an Editor
	}{
		{"owner", Claims{Account: "alice"}, nil, Owner, "editor"},
		{"admin", Claims{Admin: true}, nil, Owner, "editor"},
		{"legacy by verified address", bob, []canvas.Grant{user}, Viewer, "viewer"},
		{"highest wins", bob, []canvas.Grant{user, group, everyone}, Editor, "editor"},
		{"order independent", bob, []canvas.Grant{everyone, group, user}, Editor, "editor"},
		{"after everyone revoked", bob, []canvas.Grant{group, user}, Commenter, "commenter"},
		{"signed in with link only", bob, []canvas.Grant{link}, NoRole, ""},
		{"anonymous with link", Claims{}, []canvas.Grant{link, everyone}, NoRole, ""},
		{"unverified email", Claims{Account: "other", Email: bob.Email}, []canvas.Grant{user}, NoRole, ""},
		{"pinned to someone else", bob, []canvas.Grant{{Kind: canvas.GrantUser, Target: bob.Email, TargetSubject: "other", Role: "editor"}}, NoRole, ""},
		{"pinned before email change", bob, []canvas.Grant{{Kind: canvas.GrantUser, Target: "old@example.com", TargetSubject: "bob", Role: "editor"}}, Editor, "editor"},
		{"Open hub exact email", Claims{Email: bob.Email, EmailMatch: true}, []canvas.Grant{{Kind: canvas.GrantUser, Target: bob.Email, Role: "commenter"}}, Commenter, "commenter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.claims.Role(owner, tc.grants); got != tc.want || got.Label() != tc.label {
				t.Errorf("Role = %d %q, want %d %q", got, got.Label(), tc.want, tc.label)
			}
			if got := tc.claims.Can(View, owner, tc.grants); got != (tc.want != NoRole) {
				t.Errorf("Can(View) without a link = %v for role %q", got, tc.label)
			}
		})
	}
	presenter := bob.WithLink(linkSecret)
	if !presenter.Can(View, owner, []canvas.Grant{link}) || presenter.Role(owner, []canvas.Grant{link}) != NoRole {
		t.Error("a link must allow viewing, and give no role")
	}
}

func TestAuthenticated(t *testing.T) {
	tests := []struct {
		name   string
		claims Claims
		want   bool
	}{
		{"zero claims are anonymous", Claims{}, false},
		{"admin is authenticated", Claims{Admin: true}, true},
		{"email is authenticated", Claims{Email: "x@y"}, true},
		{"subject-only is authenticated", Claims{Subject: "s"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.claims.Authenticated(); got != tc.want {
				t.Errorf("Authenticated(%+v) = %v, want %v", tc.claims, got, tc.want)
			}
		})
	}
}

func TestIs(t *testing.T) {
	openAlice := Claims{Subject: "sub-alice", Email: "alice@example.com", EmailMatch: true}
	acctAlice := Claims{Subject: "sub-alice", Email: "alice@example.com", Account: "sub-alice", Addresses: []string{"alice@example.com", "old@example.com"}}
	tests := []struct {
		name   string
		claims Claims
		ref    canvas.Ref
		want   bool
	}{
		// Open hub: the email string, exactly.
		{"open: the label equal to the email matches", openAlice, canvas.Ref{Address: "alice@example.com"}, true},
		{"open: a different label does not match", openAlice, canvas.Ref{Address: "bob@example.com"}, false},
		{"open: the label is compared exactly", openAlice, canvas.Ref{Address: "Alice@example.com"}, false},
		{"open: an empty label never matches an empty email", Claims{EmailMatch: true}, canvas.Ref{}, false},
		{"open: the email admin is still admin", Claims{Email: "admin", EmailMatch: true}, canvas.Ref{Address: "admin"}, true},
		{"open: a recorded subject is ignored", openAlice, canvas.Ref{Subject: "sub-bob", Address: "alice@example.com"}, true},

		// The admin push token, on every hub.
		{"admin is the admin push token", Claims{Admin: true}, canvas.Ref{Address: "admin"}, true},
		{"the admin push token is no one else", Claims{Admin: true}, canvas.Ref{Address: "alice@example.com"}, false},

		// Accounts hub: the account.
		{"a recorded subject equal to the account matches", acctAlice, canvas.Ref{Subject: "sub-alice", Address: "someone@example.com"}, true},
		{"a recorded subject decides over a bound label", acctAlice, canvas.Ref{Subject: "sub-bob", Address: "alice@example.com"}, false},
		{"a subject-less label matches a bound address", acctAlice, canvas.Ref{Address: "alice@example.com"}, true},
		{"a subject-less label matches an older bound address", acctAlice, canvas.Ref{Address: "old@example.com"}, true},
		{"a subject-less label is normalized before matching", acctAlice, canvas.Ref{Address: " Alice@Example.COM "}, true},
		{"a subject-less label not bound to the account does not match", acctAlice, canvas.Ref{Address: "bob@example.com"}, false},
		{"the asserted email is never compared", Claims{Email: "alice@example.com", Account: "sub-mallory"}, canvas.Ref{Address: "alice@example.com"}, false},
		{"no account is nobody, even with the email", Claims{Subject: "sub-alice", Email: "alice@example.com"}, canvas.Ref{Address: "alice@example.com"}, false},
		{"no account is nobody, even for a recorded subject", Claims{Subject: "sub-alice", Email: "alice@example.com"}, canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"}, false},
		{"an empty label never matches", acctAlice, canvas.Ref{}, false},
		{"the email admin is not admin", Claims{Email: "admin", Account: "sub-x"}, canvas.Ref{Address: "admin"}, false},
		{"admin never matches through a bound address", Claims{Account: "sub-x", Addresses: []string{"admin"}}, canvas.Ref{Address: "admin"}, false},
		{"no spelling of admin matches through a bound address", Claims{Account: "sub-x", Addresses: []string{"admin"}}, canvas.Ref{Address: " ADMIN "}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.claims.Is(tc.ref); got != tc.want {
				t.Errorf("Is(%+v) for %+v = %v, want %v", tc.ref, tc.claims, got, tc.want)
			}
		})
	}
}

// TestAccountDecisions is who may view and who owns on an Accounts hub (#208):
// the owner and user grants match the account -- a recorded subject exactly, a
// subject-less address only through the account's bound addresses -- never
// the asserted email. Group, everyone and link grants are unchanged.
func TestAccountDecisions(t *testing.T) {
	alice := Claims{Subject: "sub-alice", Email: "alice@example.com", Account: "sub-alice", Addresses: []string{"alice@example.com"}}
	// alice after an email change at the IdP: a new asserted email, the old
	// binding kept.
	aliceMoved := Claims{Subject: "sub-alice", Email: "alice@new.example", Account: "sub-alice", Addresses: []string{"alice@example.com"}}
	// An unverified claimant of alice's address: her own account, no bindings.
	mallory := Claims{Subject: "sub-mallory", Email: "alice@example.com", Account: "sub-mallory"}
	bob := Claims{Subject: "sub-bob", Email: "bob@example.com", Account: "sub-bob", Addresses: []string{"bob@example.com"}, Groups: []string{"eng"}}

	pinned := canvas.Ref{Subject: "sub-alice", Address: "alice@example.com"}
	unpinned := canvas.Ref{Address: "alice@example.com"}
	unverifiedOwner := canvas.Ref{Subject: "sub-mallory", Address: "alice@example.com"}
	pending := []canvas.Grant{{Kind: canvas.GrantUser, Target: "Bob@Example.com"}}
	resolved := []canvas.Grant{{Kind: canvas.GrantUser, Target: "carol@example.com", TargetSubject: "sub-bob"}}
	foreign := []canvas.Grant{{Kind: canvas.GrantUser, Target: "bob@example.com", TargetSubject: "sub-other"}}

	tests := []struct {
		name      string
		owner     canvas.Ref
		grants    []canvas.Grant
		claims    Claims
		wantView  bool
		wantOwner bool
	}{
		{"the owner by subject", pinned, nil, alice, true, true},
		{"the owner by a bound address", unpinned, nil, alice, true, true},
		{"the owner after an email change, by subject", pinned, nil, aliceMoved, true, true},
		{"the owner after an email change, by the old bound address", unpinned, nil, aliceMoved, true, true},
		{"a claimant of the owner's address, pinned canvas", pinned, nil, mallory, false, false},
		{"a claimant of the owner's address, unpinned canvas", unpinned, nil, mallory, false, false},
		{"an account with no verified address owns what records it", unverifiedOwner, nil, mallory, true, true},
		{"the bound holder does not own an unverified account's canvas", unverifiedOwner, nil, alice, false, false},
		{"a pending grant matches the account the address is bound to (normalized)", pinned, pending, bob, true, false},
		{"a resolved grant matches its subject whatever its label", pinned, resolved, bob, true, false},
		{"a grant resolved to another account does not match by label", pinned, foreign, bob, false, false},
		{"a group grant still matches", pinned, []canvas.Grant{{Kind: canvas.GrantGroup, Target: "eng"}}, bob, true, false},
		{"an everyone grant still matches", pinned, []canvas.Grant{{Kind: canvas.GrantEveryone}}, mallory, true, false},
		{"no account matches no owner", unpinned, nil, Claims{Subject: "sub-alice", Email: "alice@example.com"}, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.claims.Can(View, tc.owner, tc.grants); got != tc.wantView {
				t.Errorf("Can(View) = %v, want %v", got, tc.wantView)
			}
			if got := tc.claims.Can(Manage, tc.owner, tc.grants); got != tc.wantOwner {
				t.Errorf("Can(Manage) = %v, want %v", got, tc.wantOwner)
			}
		})
	}
}
