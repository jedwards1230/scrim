package fileedit

import (
	"context"
	"errors"
	"math"
	"runtime"
	"strings"
	"testing"
)

func TestApply(t *testing.T) {
	const maxBytes = 64 // small cap so the over-cap case stays readable

	tests := []struct {
		name       string
		content    string
		oldStr     string
		newStr     string
		replaceAll bool
		want       string
		wantCount  int
		wantErr    error // sentinel matched via errors.Is; nil = success
		wantMulti  int   // >0: expect *MultipleMatchesError with this count
		wantLarge  bool  // expect *TooLargeError
		wantSize   int   // with wantLarge: the would-be size it reports
	}{
		{
			name:    "unique hit replaced",
			content: "<h1>hello</h1>", oldStr: "hello", newStr: "goodbye",
			want: "<h1>goodbye</h1>", wantCount: 1,
		},
		{
			name:    "zero hits",
			content: "<h1>hello</h1>", oldStr: "absent", newStr: "x",
			wantErr: ErrNotFound,
		},
		{
			name:    "multiple hits without replace_all",
			content: "a b a b a", oldStr: "a", newStr: "z",
			wantMulti: 3,
		},
		{
			name:    "replace_all replaces every occurrence",
			content: "a b a b a", oldStr: "a", newStr: "z", replaceAll: true,
			want: "z b z b z", wantCount: 3,
		},
		{
			name:    "replace_all with a single occurrence",
			content: "only once", oldStr: "once", newStr: "twice", replaceAll: true,
			want: "only twice", wantCount: 1,
		},
		{
			name:    "old equals new rejected",
			content: "same", oldStr: "same", newStr: "same",
			wantErr: ErrNoChange,
		},
		{
			name:    "empty old rejected",
			content: "anything", oldStr: "", newStr: "x",
			wantErr: ErrOldStringEmpty,
		},
		{
			name:    "result over cap rejected",
			content: "pad", oldStr: "pad", newStr: strings.Repeat("x", maxBytes+1),
			wantLarge: true, wantSize: maxBytes + 1,
		},
		{
			name:    "replace_all growing past the cap rejected",
			content: strings.Repeat("a", 32), oldStr: "a", newStr: "bbb", replaceAll: true,
			wantLarge: true, wantSize: 96,
		},
		{
			name:    "result exactly at the cap accepted",
			content: strings.Repeat("a", 32), oldStr: "a", newStr: "bb", replaceAll: true,
			want: strings.Repeat("b", maxBytes), wantCount: 32,
		},
		{
			name:    "shrinking edit of an over-cap file accepted once it fits",
			content: strings.Repeat("a", maxBytes) + "<drop me>", oldStr: "<drop me>", newStr: "",
			want: strings.Repeat("a", maxBytes), wantCount: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, n, err := Apply([]byte(tc.content), tc.oldStr, tc.newStr, tc.replaceAll, maxBytes)

			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Apply error = %v, want %v", err, tc.wantErr)
				}
			case tc.wantMulti > 0:
				var multi *MultipleMatchesError
				if !errors.As(err, &multi) {
					t.Fatalf("Apply error = %v, want *MultipleMatchesError", err)
				}
				if multi.Count != tc.wantMulti {
					t.Errorf("MultipleMatchesError.Count = %d, want %d", multi.Count, tc.wantMulti)
				}
			case tc.wantLarge:
				var large *TooLargeError
				if !errors.As(err, &large) {
					t.Fatalf("Apply error = %v, want *TooLargeError", err)
				}
				if large.Max != maxBytes {
					t.Errorf("TooLargeError.Max = %d, want %d", large.Max, maxBytes)
				}
				if large.Size != tc.wantSize {
					t.Errorf("TooLargeError.Size = %d, want %d", large.Size, tc.wantSize)
				}
			default:
				if err != nil {
					t.Fatalf("Apply: %v", err)
				}
				if string(got) != tc.want {
					t.Errorf("edited = %q, want %q", got, tc.want)
				}
				if n != tc.wantCount {
					t.Errorf("replacements = %d, want %d", n, tc.wantCount)
				}
			}
		})
	}
}

// TestApplyRefusesOversizeWithoutBuildingIt pins that the size cap is checked
// BEFORE the replacement runs: an over-cap replace_all must come back as
// *TooLargeError having allocated next to nothing, not after materialising a
// result many times the cap. The unguarded result here would be 64 MiB; the
// test allows a small fraction of that, so building it -- at any scale -- fails.
func TestApplyRefusesOversizeWithoutBuildingIt(t *testing.T) {
	const (
		maxBytes   = 2 << 20 // the hub's per-file cap
		contentLen = 2 << 20
		growth     = 32
	)
	content := []byte(strings.Repeat("a", contentLen))
	newStr := strings.Repeat("b", growth)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, _, err := Apply(content, "a", newStr, true, maxBytes)
	runtime.ReadMemStats(&after)

	var large *TooLargeError
	if !errors.As(err, &large) {
		t.Fatalf("Apply error = %v, want *TooLargeError", err)
	}
	if want := contentLen * growth; large.Size != want {
		t.Errorf("TooLargeError.Size = %d, want %d", large.Size, want)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Errorf("Apply allocated %d bytes refusing an over-cap edit; the result must not be built", allocated)
	}
}

func TestEditedSize(t *testing.T) {
	tests := []struct {
		name                                     string
		contentLen, count, oldLen, newLen, limit int
		wantSize                                 int
		wantOK                                   bool
	}{
		{name: "same size", contentLen: 10, count: 2, oldLen: 3, newLen: 3, limit: 10, wantSize: 10, wantOK: true},
		{name: "shrink", contentLen: 10, count: 2, oldLen: 3, newLen: 1, limit: 10, wantSize: 6, wantOK: true},
		{name: "grow to the cap", contentLen: 10, count: 2, oldLen: 1, newLen: 3, limit: 14, wantSize: 14, wantOK: true},
		{name: "grow past the cap", contentLen: 10, count: 2, oldLen: 1, newLen: 3, limit: 13, wantSize: 14, wantOK: false},
		{name: "product overflows int", contentLen: 1 << 21, count: 1 << 21, oldLen: 1, newLen: math.MaxInt / 2, limit: 2 << 20, wantSize: math.MaxInt, wantOK: false},
		{name: "sum overflows int", contentLen: math.MaxInt - 1, count: 1, oldLen: 1, newLen: 3, limit: 2 << 20, wantSize: math.MaxInt, wantOK: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			size, ok := editedSize(tc.contentLen, tc.count, tc.oldLen, tc.newLen, tc.limit)
			if size != tc.wantSize || ok != tc.wantOK {
				t.Errorf("editedSize = (%d, %v), want (%d, %v)", size, ok, tc.wantSize, tc.wantOK)
			}
		})
	}
}

func TestApplyBatch(t *testing.T) {
	const maxBytes = 1024

	t.Run("sequential edits apply in order against the running buffer", func(t *testing.T) {
		got, n, err := ApplyBatch(context.Background(), []byte("alpha beta gamma"), []Edit{
			{OldString: "alpha", NewString: "one"},
			{OldString: "beta", NewString: "two"},
			{OldString: "gamma", NewString: "three"},
		}, maxBytes)
		if err != nil {
			t.Fatalf("ApplyBatch: %v", err)
		}
		if string(got) != "one two three" {
			t.Errorf("edited = %q, want %q", got, "one two three")
		}
		if n != 3 {
			t.Errorf("replacements = %d, want 3", n)
		}
	})

	t.Run("a later edit can target an earlier edit's output", func(t *testing.T) {
		got, _, err := ApplyBatch(context.Background(), []byte("a"), []Edit{
			{OldString: "a", NewString: "b"},
			{OldString: "b", NewString: "c"},
		}, maxBytes)
		if err != nil {
			t.Fatalf("ApplyBatch: %v", err)
		}
		if string(got) != "c" {
			t.Errorf("edited = %q, want c", got)
		}
	})

	t.Run("replace_all counts every occurrence", func(t *testing.T) {
		_, n, err := ApplyBatch(context.Background(), []byte("x x x"), []Edit{
			{OldString: "x", NewString: "y", ReplaceAll: true},
		}, maxBytes)
		if err != nil {
			t.Fatalf("ApplyBatch: %v", err)
		}
		if n != 3 {
			t.Errorf("replacements = %d, want 3", n)
		}
	})

	t.Run("empty slice is ErrNoEdits", func(t *testing.T) {
		_, _, err := ApplyBatch(context.Background(), []byte("x"), nil, maxBytes)
		if !errors.Is(err, ErrNoEdits) {
			t.Errorf("err = %v, want ErrNoEdits", err)
		}
	})

	t.Run("failing edit aborts with a BatchError naming the index and unwrapping the cause", func(t *testing.T) {
		_, _, err := ApplyBatch(context.Background(), []byte("alpha beta"), []Edit{
			{OldString: "alpha", NewString: "one"}, // ok
			{OldString: "nope", NewString: "x"},    // not found -> abort at index 1
		}, maxBytes)
		var be *BatchError
		if !errors.As(err, &be) {
			t.Fatalf("err = %v, want *BatchError", err)
		}
		if be.Index != 1 {
			t.Errorf("BatchError.Index = %d, want 1", be.Index)
		}
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("err does not unwrap to ErrNotFound: %v", err)
		}
		if !strings.Contains(err.Error(), "edit 1") {
			t.Errorf("message %q does not name the failing index", err.Error())
		}
	})

	t.Run("ambiguous edit without replace_all unwraps to MultipleMatchesError", func(t *testing.T) {
		_, _, err := ApplyBatch(context.Background(), []byte("x x"), []Edit{
			{OldString: "x", NewString: "y"}, // occurs twice, no replace_all
		}, maxBytes)
		var multi *MultipleMatchesError
		if !errors.As(err, &multi) {
			t.Fatalf("err = %v, want *MultipleMatchesError via BatchError", err)
		}
	})

	t.Run("over-cap intermediate result trips TooLargeError", func(t *testing.T) {
		_, _, err := ApplyBatch(context.Background(), []byte("aa"), []Edit{
			{OldString: "a", NewString: strings.Repeat("z", 100), ReplaceAll: true},
		}, 8)
		var large *TooLargeError
		if !errors.As(err, &large) {
			t.Fatalf("err = %v, want *TooLargeError via BatchError", err)
		}
	})
}

func TestApplyBatchCapAndCancel(t *testing.T) {
	edit := Edit{OldString: "a", NewString: "b", ReplaceAll: true}
	over := make([]Edit, MaxEdits+1)
	for i := range over {
		over[i] = edit
	}
	if _, _, err := ApplyBatch(context.Background(), []byte("a"), over, 1024); !errors.Is(err, ErrTooManyEdits) {
		t.Errorf("batch of %d = %v, want ErrTooManyEdits", len(over), err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := ApplyBatch(ctx, []byte("a"), []Edit{edit}, 1024); !errors.Is(err, context.Canceled) {
		t.Errorf("batch under a cancelled context = %v, want context.Canceled", err)
	}
}
