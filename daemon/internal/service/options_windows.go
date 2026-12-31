package service

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

var (
	pathPart = regexp.MustCompile(`^[\pL\pN_.+() -]+$`)
	device   = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9¹²³]|lpt[0-9¹²³])$`)
)

// Restrict persisted paths to fully qualified DOS names. Short names, ADS,
// device aliases, trailing dots/spaces and percent expansion are ambiguous.
func validPath(path string) bool {
	if len(path) < 4 || len(path) >= 260 || path[1:3] != `:\` || !isDriveLetter(path[0]) || credentialWord.MatchString(path) {
		return false
	}
	for part := range strings.SplitSeq(path[3:], `\`) {
		name, _, _ := strings.Cut(part, ".")
		if !pathPart.MatchString(part) || strings.TrimSpace(part) != part || strings.HasSuffix(part, ".") || device.MatchString(strings.TrimSpace(name)) {
			return false
		}
	}
	return true
}

func isDriveLetter(b byte) bool {
	return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

func inside(dir, path string) bool {
	return strings.HasPrefix(strings.ToLower(path)+`\`, strings.ToLower(dir)+`\`)
}

func separate(a, b string) bool { return !inside(a, b) && !inside(b, a) }

func validLauncher(path string) bool {
	return validPath(path) && filepath.Base(path) == "memoh.exe" && trustedpath.TrustedFile(path, true)
}

// Persist the resolved user state directory so changes to the logon
// environment cannot silently switch the installed task to a different one.
func taskRegistration(args []string, defaultState string) (registration, bool) {
	r, ok := parseActiveRegistration(args)
	if !ok {
		return registration{}, false
	}
	return r.forTask(defaultState)
}

func installedTaskRegistration(args []string, defaultState string) (registration, bool) {
	r, ok := parseInstalledRegistration(args)
	if !ok {
		return registration{}, false
	}
	return r.forInstalledTask(defaultState)
}

func (r registration) forTask(defaultState string) (registration, bool) {
	if !r.activeFileRoot() {
		return registration{}, false
	}
	return r.forInstalledTask(defaultState)
}

func (r registration) forInstalledTask(defaultState string) (registration, bool) {
	if r.stateDir == "" {
		if !validPath(defaultState) {
			return registration{}, false
		}
		r.stateDir = defaultState
	}
	project := r.workdir
	if r.fileRoot != "" {
		if !inside(r.fileRoot, r.workdir) {
			return registration{}, false
		}
		project = r.fileRoot
	}
	return r, separate(project, r.stateDir) || stateInsideHome(project, r.stateDir)
}

func stateInsideHome(project, stateDir string) bool {
	info, err := os.Stat(project)
	if err != nil || !trustedpath.IsUserHome(info) {
		return false
	}
	if strings.EqualFold(project, stateDir) || !inside(project, stateDir) {
		return false
	}
	if stateInfo, stateErr := os.Stat(stateDir); stateErr == nil && os.SameFile(info, stateInfo) {
		return false
	}
	return true
}
