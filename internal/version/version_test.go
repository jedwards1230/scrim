package version

import (
	"os"
	"runtime/debug"
	"testing"
)

// TestMain primes ensureBuildInfo with a non-empty Commit before any test runs.
// ensureBuildInfo reads debug.ReadBuildInfo once (sync.Once), and only fills in
// what is still empty at that point — priming it here keeps
// the table-driven cases below deterministic regardless of this module's
// actual VCS state.
func TestMain(m *testing.M) {
	Commit = "seed0000"
	Short()
	os.Exit(m.Run())
}

func TestShortAndInfo(t *testing.T) {
	tests := []struct {
		name        string
		version     string
		commit      string
		wantShort   string
		wantInfo    string
		description string
	}{
		{
			name:      "version and commit set",
			version:   "1.2.3",
			commit:    "abcdef1",
			wantShort: "1.2.3",
			wantInfo:  "1.2.3 (abcdef1)",
		},
		{
			name:      "only commit set",
			version:   "",
			commit:    "abcdef1",
			wantShort: "abcdef1",
			wantInfo:  "dev (abcdef1)",
		},
		{
			name:      "neither set",
			version:   "",
			commit:    "",
			wantShort: "dev",
			wantInfo:  "dev",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origVersion, origCommit := Version, Commit
			defer func() { Version, Commit = origVersion, origCommit }()

			Version, Commit = tt.version, tt.commit

			if got := Short(); got != tt.wantShort {
				t.Errorf("Short() = %q, want %q", got, tt.wantShort)
			}
			if got := Info(); got != tt.wantInfo {
				t.Errorf("Info() = %q, want %q", got, tt.wantInfo)
			}
		})
	}
}

// TestApplyBuildInfo covers what a build without release ldflags reports. Only
// a downloaded module at a release tag gets a version: any other build must keep
// the identity it had, or it would start restarting daemons (see
// internal/daemon's versionSkewed).
func TestApplyBuildInfo(t *testing.T) {
	checkout := func(modified string) []debug.BuildSetting {
		return []debug.BuildSetting{
			{Key: "vcs", Value: "git"},
			{Key: "vcs.revision", Value: "abcdef1234567890"},
			{Key: "vcs.modified", Value: modified},
		}
	}
	tests := []struct {
		name            string
		version, commit string // stamped by -ldflags
		mainVersion     string
		settings        []debug.BuildSetting
		wantShort       string
		wantInfo        string
	}{
		{name: "go install at a release", mainVersion: "v0.45.1", wantShort: "v0.45.1", wantInfo: "v0.45.1"},
		{name: "ldflags win", version: "v9.9.9", commit: "fedcba9", mainVersion: "v0.45.1", settings: checkout("false"), wantShort: "v9.9.9", wantInfo: "v9.9.9 (fedcba9)"},
		{name: "go run, go test or -buildvcs=false", mainVersion: "(devel)", wantShort: "dev", wantInfo: "dev"},
		{name: "no module version", wantShort: "dev", wantInfo: "dev"},
		{name: "checkout on a release tag", mainVersion: "v0.45.1", settings: checkout("false"), wantShort: "abcdef1", wantInfo: "dev (abcdef1)"},
		{name: "checkout past a tag", mainVersion: "v0.45.2-0.20261224000000-abcdef123456", settings: checkout("false"), wantShort: "abcdef1", wantInfo: "dev (abcdef1)"},
		{name: "dirty checkout", mainVersion: "v0.45.1+dirty", settings: checkout("true"), wantShort: "abcdef1-dirty", wantInfo: "dev (abcdef1-dirty)"},
		{name: "go install at a branch", mainVersion: "v0.45.2-0.20261224000000-abcdef123456", wantShort: "dev", wantInfo: "dev"},
		{name: "dirty without vcs settings", mainVersion: "v0.45.1+dirty", wantShort: "dev", wantInfo: "dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origVersion, origCommit := Version, Commit
			defer func() { Version, Commit = origVersion, origCommit }()
			Version, Commit = tt.version, tt.commit

			applyBuildInfo(&debug.BuildInfo{Main: debug.Module{Version: tt.mainVersion}, Settings: tt.settings})

			if got := Short(); got != tt.wantShort {
				t.Errorf("Short() = %q, want %q", got, tt.wantShort)
			}
			if got := Info(); got != tt.wantInfo {
				t.Errorf("Info() = %q, want %q", got, tt.wantInfo)
			}
		})
	}
}
