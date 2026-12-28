//go:build linux || darwin

package service

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

const (
	unitName  = "memoh-client.service"
	unitStart = `[Unit]
Description=Memoh Workspace client

[Service]
Type=exec
NoNewPrivileges=yes
UMask=0077
LimitCORE=0
ExecStart=`
	unitEnd = `

[Install]
WantedBy=default.target
`
	providerFlag  = "--credential-provider"
	serverFlag    = "--server"
	workspaceFlag = "--workspace"
)

// ExecStart is not a shell, but still interprets quoting, escapes, variables
// and specifiers. Emit only single words that need no systemd escaping.
var (
	pathWord   = regexp.MustCompile(`^/[a-zA-Z0-9_./+-]*$`)
	originWord = regexp.MustCompile(`^https://[a-zA-Z0-9.\[\]:-]+/?$`)
	idWord     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]*$`)
)

type registration struct {
	provider, workdir, fileRoot string
	args                        []string
}

func parse(args []string) (registration, bool) {
	values := make(map[string]string)
	for len(args) > 0 {
		key, value, inline := strings.Cut(args[0], "=")
		args = args[1:]
		if !inline {
			if len(args) == 0 {
				return registration{}, false
			}
			value, args = args[0], args[1:]
		}
		if values[key] != "" || !validOption(key, value) {
			return registration{}, false
		}
		values[key] = value
	}
	r := registration{provider: values[providerFlag], workdir: values["--workdir"], fileRoot: values["--file-root"]}
	for _, key := range []string{serverFlag, workspaceFlag, "--workdir", "--file-root", "--state-dir"} {
		if value := values[key]; value != "" {
			r.args = append(r.args, key, value)
		}
	}
	return r, r.provider != "" && values[serverFlag] != "" && values[workspaceFlag] != ""
}

func validOption(key, value string) bool {
	if strings.Contains(value, "mc_wk_") {
		return false
	}
	switch key {
	case providerFlag, "--workdir", "--file-root", "--state-dir":
		return pathWord.MatchString(value) && filepath.Clean(value) == value
	case serverFlag:
		u, err := url.Parse(value)
		return err == nil && originWord.MatchString(value) && u.Hostname() != ""
	case workspaceFlag:
		return idWord.MatchString(value)
	default:
		return false
	}
}

func (r registration) text(launcher string) string {
	return unitStart + launcher + " daemon __service-run " + providerFlag + " " + r.provider + " " + strings.Join(r.args, " ") + unitEnd
}

func (r registration) safePaths(launcher, home string) bool {
	// A user unit without an explicit project starts in the user's home.
	workdir := r.workdir
	if workdir == "" && r.fileRoot == "" {
		if !filepath.IsAbs(home) {
			return false
		}
		workdir = home
	}
	info, err := os.Lstat(r.provider)
	return err == nil && r.provider != launcher && trustedExecutable(r.provider, info) &&
		OutsideProject(r.provider, workdir, r.fileRoot) && OutsideProject(launcher, workdir, r.fileRoot)
}

func validLauncher(path string) bool {
	return validOption(providerFlag, path) && filepath.Base(path) == "memoh-client" && release.TrustedLauncher(path)
}

func trustedExecutable(path string, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && st.Nlink == 1 && info.Mode()&(os.ModeSetuid|os.ModeSetgid) == 0 &&
		info.Mode().Perm()&0o111 != 0 && trusted(info) && trustedDir(filepath.Dir(path))
}

// A sticky directory protects entries owned by this user or root.
func trustedDir(dir string) bool {
	for filepath.IsAbs(dir) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || !trusted(info) {
			return false
		}
		if dir == "/" {
			return true
		}
		dir = filepath.Dir(dir)
	}
	return false
}

func trusted(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && (st.Uid == 0 || int(st.Uid) == os.Geteuid()) &&
		(info.Mode().Perm()&0o022 == 0 || info.IsDir() && info.Mode()&os.ModeSticky != 0)
}
