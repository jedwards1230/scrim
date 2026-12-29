package hostcheck

import (
	"os"
	"testing"
)

func TestAllows(t *testing.T) {
	h := New([]string{" Scrim.Example. ", ""})
	for host, want := range map[string]bool{
		"127.0.0.1:7777":      true,
		"192.168.1.20":        true,
		"[::1]:7777":          true,
		"[::1]":               true,
		"[fe80::1%25eth0]:80": true,
		"localhost:7777":      true,
		"LOCALHOST":           true,
		"scrim.local:7777":    false,
		"scrim.example":       true,
		"scrim.example.:443":  true,
		"evil.example:7777":   false,
		"a.scrim.example":     false,
		"127.0.0.1.evil.test": false,
		"localhost.evil.test": false,
		"":                    false,
		":7777":               false,
	} {
		if got := h.Allows(host); got != want {
			t.Errorf("Allows(%q) = %v, want %v", host, got, want)
		}
	}
	if name, err := os.Hostname(); err == nil && !h.Allows(name+":80") {
		t.Errorf("the machine's own name %q is refused", name)
	}
}
