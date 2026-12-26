package canvasdata

import (
	"errors"
	"testing"
)

func TestKeyspaceLegacyValues(t *testing.T) {
	meta := t.TempDir()
	// Null is an existing value, and version-like fields are ordinary data.
	writeRaw(t, meta, "demo", `{"v":1,"shared":{"k":null},"viewers":{"sub:alice":{"data":{"k":{"value":1,"version":"user"}}}}}`)
	s := New(meta)
	space := s.Bind("demo", shared)
	if _, err := space.Set("k", []byte(`1`), WriteOptions{CreateOnly: true}); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("create over unread null: %v", err)
	}
	v, ok, err := space.Get("k")
	if err != nil || !ok || string(v.RawMessage) != "null" || v.Version == "" {
		t.Fatalf("legacy Get = %v, %v, %v", v, ok, err)
	}
	v.RawMessage[0] = 'x' // the caller owns the returned bytes
	mustSet(t, s, "demo", shared, "another", `2`)
	again, ok, err := s.Bind("demo", shared).Get("k")
	if err != nil || !ok || string(again.RawMessage) != "null" || again.Version != v.Version {
		t.Fatalf("unrelated write or caller mutation changed the key: %v, %v, %v", again, ok, err)
	}
	if _, err := space.Set("k", []byte(`3`), WriteOptions{IfMatch: v.Version}); err != nil {
		t.Fatal(err)
	}
	restarted := New(meta)
	if got, ok := get(t, restarted, "demo", alice, "k"); !ok || got != `{"value":1,"version":"user"}` {
		t.Fatalf("legacy viewer value after shared write = %q, %v", got, ok)
	}
	if got, ok := get(t, restarted, "demo", shared, "k"); !ok || got != "3" {
		t.Fatalf("updated value after restart = %q, %v", got, ok)
	}
}

func TestKeyspaceConcurrentWriters(t *testing.T) {
	for _, name := range []string{"create", "replace"} {
		t.Run(name, func(t *testing.T) {
			meta := t.TempDir()
			s := New(meta)
			space := s.Bind("demo", alice)
			opts := WriteOptions{CreateOnly: true}
			if name == "replace" {
				version, err := space.Set("k", []byte(`0`), opts)
				if err != nil {
					t.Fatal(err)
				}
				opts = WriteOptions{IfMatch: version}
			}
			type result struct {
				value, version string
				err            error
			}
			start, results := make(chan struct{}), make(chan result, 2)
			for _, val := range []string{`1`, `2`} {
				go func() {
					<-start
					version, err := s.Bind("demo", alice).Set("k", []byte(val), opts)
					results <- result{val, version, err}
				}()
			}
			close(start)
			winner, loser := <-results, <-results
			if winner.err != nil {
				winner, loser = loser, winner
			}
			if winner.err != nil || !errors.Is(loser.err, ErrPrecondition) || winner.version == "" || winner.version == opts.IfMatch {
				t.Fatalf("want one committed write and one conflict, got %+v and %+v", winner, loser)
			}
			v, ok, err := space.Get("k")
			if err != nil || !ok || string(v.RawMessage) != winner.value || v.Version != winner.version {
				t.Fatalf("Get after race = %v, %v, %v; winner %+v", v, ok, err, winner)
			}
			if got, ok := get(t, New(meta), "demo", alice, "k"); !ok || got != winner.value {
				t.Fatalf("persisted value = %q, %v; winner %+v", got, ok, winner)
			}
		})
	}
}

func TestKeyspaceReauthorizesBeforeCondition(t *testing.T) {
	s := New(t.TempDir())
	mustSet(t, s, "demo", alice, "k", `1`)
	space := s.Bind("demo", alice)
	refused := errors.New("revoked")
	if _, err := space.Set("k", []byte(`2`), WriteOptions{Authorize: deny(refused), CreateOnly: true}); !errors.Is(err, refused) {
		t.Fatalf("create exposed a key after revocation: %v", err)
	}
	if _, err := space.Delete("missing", WriteOptions{Authorize: deny(refused), IfMatch: "stale"}); !errors.Is(err, refused) {
		t.Fatalf("delete exposed a miss after revocation: %v", err)
	}
}
