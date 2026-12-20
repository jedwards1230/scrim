package apiclient

import (
	"reflect"
	"strings"
	"testing"
)

func TestNewVisibility(t *testing.T) {
	tests := []struct {
		name            string
		enforced        bool
		owner           string
		grants          []CanvasGrant
		wantKinds       []string
		wantOwnerOnly   bool
		wantAdminOwned  bool
		wantUnreachable bool
		wantSummary     string
	}{
		{
			name: "not enforced", enforced: false, owner: "admin",
			wantOwnerOnly: true, wantAdminOwned: true,
			wantSummary: "anyone allowed to browse this hub (it has no sign-in, so canvases are not private)",
		},
		{
			name: "enforced admin, unshared", enforced: true, owner: "admin",
			wantOwnerOnly: true, wantAdminOwned: true, wantUnreachable: true,
			wantSummary: "no signed-in person (owned by the hub admin token and not shared)",
		},
		{
			name: "empty owner reads as admin", enforced: true, owner: "",
			wantOwnerOnly: true, wantAdminOwned: true, wantUnreachable: true,
			wantSummary: "no signed-in person (owned by the hub admin token and not shared)",
		},
		{
			name: "enforced user owner, unshared", enforced: true, owner: "alice@example.com",
			wantOwnerOnly: true, wantSummary: "only alice@example.com",
		},
		{
			name: "enforced admin shared to a user is reachable", enforced: true, owner: "admin",
			grants:         []CanvasGrant{{Kind: "user", Target: "bob@example.com"}},
			wantKinds:      []string{"user"},
			wantAdminOwned: true,
			wantSummary:    "bob@example.com",
		},
		{
			name: "every kind, deduped and sorted", enforced: true, owner: "alice@example.com",
			grants: []CanvasGrant{
				{Kind: "link", LinkID: "l1"},
				{Kind: "user", Target: "bob@example.com"},
				{Kind: "group", Target: "eng"},
				{Kind: "everyone"},
				{Kind: "link", LinkID: "l2"},
			},
			wantKinds:   []string{"everyone", "group", "link", "user"},
			wantSummary: "alice@example.com, bob@example.com, group eng, any signed-in user and anyone with a share link",
		},
		{
			name: "a user grant to the owner is not listed twice", enforced: true, owner: "alice@example.com",
			grants:      []CanvasGrant{{Kind: "user", Target: "alice@example.com"}},
			wantKinds:   []string{"user"},
			wantSummary: "alice@example.com",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := NewVisibility(tt.enforced, tt.owner, tt.grants)
			if v.Enforced != tt.enforced || v.OwnerOnly != tt.wantOwnerOnly || v.AdminOwned != tt.wantAdminOwned {
				t.Errorf("flags = %+v, want enforced=%v owner_only=%v admin_owned=%v", v, tt.enforced, tt.wantOwnerOnly, tt.wantAdminOwned)
			}
			if !reflect.DeepEqual(v.GrantKinds, tt.wantKinds) {
				t.Errorf("GrantKinds = %v, want %v", v.GrantKinds, tt.wantKinds)
			}
			if got := v.Unreachable(); got != tt.wantUnreachable {
				t.Errorf("Unreachable() = %v, want %v", got, tt.wantUnreachable)
			}
			if v.Summary != tt.wantSummary {
				t.Errorf("Summary = %q, want %q", v.Summary, tt.wantSummary)
			}
		})
	}
}

func TestAdminOwnedWarning(t *testing.T) {
	tests := []struct {
		name, base, wantTokens string
	}{
		{name: "absolute base", base: "https://scrim.example", wantTokens: "https://scrim.example/tokens"},
		{name: "trailing slash trimmed", base: "https://scrim.example/", wantTokens: "https://scrim.example/tokens"},
		{name: "empty base is relative", base: "", wantTokens: " /tokens"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := AdminOwnedWarning(tt.base)
			for _, want := range []string{"admin token", "no signed-in person can see this canvas", tt.wantTokens, "share it"} {
				if !strings.Contains(w, want) {
					t.Errorf("warning %q missing %q", w, want)
				}
			}
		})
	}
}
