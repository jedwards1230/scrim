// Package version provides build-time version stamping for scrim.
package version

import (
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
)

// Build-time variables set via -ldflags -X. What a build leaves unset,
// ensureBuildInfo fills in where the Go toolchain recorded it, so read them
// through Short and Info.
var (
	Version string // Release version, e.g. "0.1.0"
	Commit  string // Git short SHA, e.g. "a1b2c3d"
	Date    string // ISO 8601 build timestamp
)

var once sync.Once

// releasePattern matches a release tag and nothing else: no "(devel)", no
// pseudo-version, no "+dirty".
var releasePattern = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// installedRelease returns the release that `go install <module>@vX.Y.Z` built,
// or "" for any other build. It is written the way release.yml stamps it, without
// the tag's "v": the daemon version check compares the strings, so any difference
// would have a release binary and an installed one restart each other's daemon.
//
// A binary built from a checkout never counts, even on a clean release tag,
// where Go stamps that tag as the module version too. Such a build is told apart
// by its vcs.* settings, which a module download has none of, and it keeps
// identifying itself by commit.
func installedRelease(info *debug.BuildInfo) string {
	for _, s := range info.Settings {
		if s.Key == "vcs" || strings.HasPrefix(s.Key, "vcs.") {
			return ""
		}
	}
	if !releasePattern.MatchString(info.Main.Version) {
		return ""
	}
	return strings.TrimPrefix(info.Main.Version, "v")
}

// ensureBuildInfo populates whichever of Version and Commit was not injected via
// ldflags from debug.ReadBuildInfo.
func ensureBuildInfo() {
	once.Do(func() {
		if info, ok := debug.ReadBuildInfo(); ok {
			applyBuildInfo(info)
		}
	})
}

// applyBuildInfo is ensureBuildInfo's body. Commit gets a "-dirty" suffix when
// the working tree was modified.
func applyBuildInfo(info *debug.BuildInfo) {
	if Version == "" {
		Version = installedRelease(info)
	}
	if Commit != "" {
		return
	}
	var dirty bool
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			if len(s.Value) >= 7 {
				Commit = s.Value[:7]
			} else {
				Commit = s.Value
			}
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if dirty && Commit != "" {
		Commit += "-dirty"
	}
}

// Short returns the version string, commit hash, or "dev".
func Short() string {
	ensureBuildInfo()
	if Version != "" {
		return Version
	}
	if Commit != "" {
		return Commit
	}
	return "dev"
}

// Info returns a human-readable "VERSION (COMMIT)" string.
func Info() string {
	ensureBuildInfo()
	ver := Version
	if ver == "" {
		ver = "dev"
	}
	if Commit != "" {
		return ver + " (" + Commit + ")"
	}
	return ver
}
