package buildinfo

import (
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

func TestResolveDefaultsAndVCSFallback(t *testing.T) {
	t.Parallel()

	// Without debug.BuildInfo, defaults are preserved.
	gotDefault := resolve(defaultVersion, defaultCommit, defaultBuildTime, "go1.27.4", nil)
	wantStr := "version=dev commit=none build_time=unknown go=go1.27.4"
	if gotDefault.String() != wantStr {
		t.Fatalf("default Info.String() = %q, want %q", gotDefault.String(), wantStr)
	}

	// Empty inputs also fall back cleanly.
	gotEmpty := resolve("  ", "", "", "go1.27.4", nil)
	if gotEmpty != gotDefault {
		t.Fatalf("empty resolve = %+v, want %+v", gotEmpty, gotDefault)
	}

	// When Commit/BuildTime are unset ("none"/"unknown"), VCS build settings fill them in.
	bi := &debug.BuildInfo{
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "abcdef123456"},
			{Key: "vcs.time", Value: "2026-12-03T12:00:00Z"},
		},
	}
	gotVCS := resolve("dev", "none", "unknown", "go1.27.4", bi)
	if gotVCS.Commit != "abcdef123456" || gotVCS.BuildTime != "2026-12-03T12:00:00Z" {
		t.Fatalf("VCS fallback = %+v", gotVCS)
	}

	// Explicit -ldflags values win over VCS build settings.
	gotExplicit := resolve("v2.1.0", "11223344", "2026-12-04T00:00:00Z", "go1.27.4", bi)
	wantExplicit := "version=v2.1.0 commit=11223344 build_time=2026-12-04T00:00:00Z go=go1.27.4"
	if gotExplicit.String() != wantExplicit {
		t.Fatalf("explicit Info.String() = %q, want %q", gotExplicit.String(), wantExplicit)
	}
}

func TestCurrentAndServiceVersion(t *testing.T) {
	// Not parallel because this test temporarily mutates package-level ldflag variables.
	origVersion, origCommit, origBuildTime := Version, Commit, BuildTime
	t.Cleanup(func() {
		Version, Commit, BuildTime = origVersion, origCommit, origBuildTime
	})

	Version = "v2.0.0-rc1"
	Commit = "deadbeef"
	BuildTime = "2026-12-03T18:00:00Z"

	cur := Current()
	if cur.Version != "v2.0.0-rc1" || cur.Commit != "deadbeef" || cur.BuildTime != "2026-12-03T18:00:00Z" {
		t.Fatalf("Current() = %+v", cur)
	}
	if cur.GoVersion != runtime.Version() {
		t.Fatalf("GoVersion = %q, want %q", cur.GoVersion, runtime.Version())
	}
	if got := ServiceVersion(); got != "v2.0.0-rc1" {
		t.Fatalf("ServiceVersion() = %q, want v2.0.0-rc1", got)
	}
	if !strings.HasPrefix(cur.String(), "version=v2.0.0-rc1 commit=deadbeef build_time=2026-12-03T18:00:00Z go=") {
		t.Fatalf("Current().String() = %q", cur.String())
	}

	Version = "  "
	if got := ServiceVersion(); got != "dev" {
		t.Fatalf("ServiceVersion() with blank Version = %q, want dev", got)
	}
}
