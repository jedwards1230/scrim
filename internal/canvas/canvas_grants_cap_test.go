package canvas

import (
	"errors"
	"testing"
)

func TestAddGrantCapsLinks(t *testing.T) {
	canvasesDir, metaDir := t.TempDir(), t.TempDir()
	if _, err := Create(canvasesDir, metaDir, "c", "", "", "", "alice@example.com"); err != nil {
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
