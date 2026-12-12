// Package buildinfo exposes link-time and runtime build version metadata for binaries and telemetry.
package buildinfo

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
)

const (
	defaultVersion   = "dev"
	defaultCommit    = "none"
	defaultBuildTime = "unknown"
)

var (
	// Version is the semantic release version injected at link time via -ldflags.
	Version = defaultVersion
	// Commit is the source control commit hash injected at link time via -ldflags.
	Commit = defaultCommit
	// BuildTime is the UTC build timestamp injected at link time via -ldflags.
	BuildTime = defaultBuildTime
)

// Info describes the compiled binary's version, VCS commit, build timestamp, and Go toolchain version.
type Info struct {
	// Version is the semantic release version of the binary.
	Version string
	// Commit is the VCS commit revision used to build the binary.
	Commit string
	// BuildTime is the build timestamp string.
	BuildTime string
	// GoVersion is the Go runtime version reported by runtime.Version.
	GoVersion string
}

// Current returns the resolved build metadata, falling back to embedded Go VCS build info when Commit or BuildTime is unset.
func Current() Info {
	bi, _ := debug.ReadBuildInfo()
	return resolve(Version, Commit, BuildTime, runtime.Version(), bi)
}

// ServiceVersion returns the version string suitable for telemetry service.version attributes.
func ServiceVersion() string {
	v := strings.TrimSpace(Version)
	if v == "" {
		return defaultVersion
	}
	return v
}

// String formats build metadata as a single-line summary suitable for CLI --version output.
func (i Info) String() string {
	return fmt.Sprintf("version=%s commit=%s build_time=%s go=%s", i.Version, i.Commit, i.BuildTime, i.GoVersion)
}

func resolve(version, commit, buildTime, goVersion string, bi *debug.BuildInfo) Info {
	info := Info{
		Version:   fallbackValue(version, defaultVersion),
		Commit:    fallbackValue(commit, defaultCommit),
		BuildTime: fallbackValue(buildTime, defaultBuildTime),
		GoVersion: strings.TrimSpace(goVersion),
	}
	if bi == nil {
		return info
	}

	vcsRev, vcsTime := readVCSSettings(bi.Settings)
	if info.Commit == defaultCommit && vcsRev != "" {
		info.Commit = vcsRev
	}
	if info.BuildTime == defaultBuildTime && vcsTime != "" {
		info.BuildTime = vcsTime
	}
	return info
}

func readVCSSettings(settings []debug.BuildSetting) (string, string) {
	var rev, ts string
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			rev = strings.TrimSpace(s.Value)
		case "vcs.time":
			ts = strings.TrimSpace(s.Value)
		}
	}
	return rev, ts
}

func fallbackValue(raw, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallback
	}
	return trimmed
}
