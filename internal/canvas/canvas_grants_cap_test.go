package canvas

import (
	"errors"
	"testing"
)

func TestAddGrantCapsLinks(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	for i := range MaxLinkGrants {
		linkID, secret, err := NewLink()
		if err != nil {
			t.Fatal(err)
		}
		if err := AddGrant(metaDir, "c", Grant{Kind: GrantLink, LinkID: linkID, LinkSecretHash: HashLinkSecret(secret)}); err != nil {
			t.Fatalf("link %d: %v", i, err)
		}
	}
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantLink, LinkID: "one-more"}); !errors.Is(err, ErrTooManyLinks) {
		t.Errorf("link %d = %v, want ErrTooManyLinks", MaxLinkGrants+1, err)
	}
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantUser, Target: "bob@example.com"}); err != nil {
		t.Errorf("a user grant on a canvas at the link cap = %v, want it added", err)
	}
}

// TestAddGrantCapIgnoresIDlessLinks pins that link grants without an id --
// which open nothing and cannot be deleted by id -- do not use up the cap.
func TestAddGrantCapIgnoresIDlessLinks(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := AddGrant(metaDir, "c", Grant{Kind: GrantLink}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range MaxLinkGrants {
		if err := AddGrant(metaDir, "c", Grant{Kind: GrantLink, LinkID: "l" + string(rune('a'+i))}); err != nil {
			t.Fatalf("link %d beside id-less ones: %v", i, err)
		}
	}
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantLink, LinkID: "one-more"}); !errors.Is(err, ErrTooManyLinks) {
		t.Errorf("link past the cap = %v, want ErrTooManyLinks", err)
	}
}

// TestAddGrantLegacyLinksOverCap pins metadata written before the cap, with
// more links than it allows: every link is kept, and no link can be added.
func TestAddGrantLegacyLinksOverCap(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "", "", "", Ref{Address: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	m, err := readMetaStrict(metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	for i := range MaxLinkGrants + 8 {
		m.Grants = append(m.Grants, Grant{Kind: GrantLink, LinkID: "legacy-" + string(rune('A'+i))})
	}
	if err := writeMeta(metaDir, "c", m); err != nil {
		t.Fatal(err)
	}
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantLink, LinkID: "new"}); !errors.Is(err, ErrTooManyLinks) {
		t.Errorf("link on a canvas over the cap = %v, want ErrTooManyLinks", err)
	}
	if err := AddGrant(metaDir, "c", Grant{Kind: GrantUser, Target: "bob@example.com"}); err != nil {
		t.Fatalf("user grant on a canvas over the link cap = %v", err)
	}
	_, grants, err := LoadOwnerGrants(metaDir, "c")
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != MaxLinkGrants+8+1 {
		t.Errorf("canvas holds %d grants, want its %d legacy links kept plus the user grant", len(grants), MaxLinkGrants+8)
	}
}
