package service

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const maxPlistSize = 64 << 10

type agentPlist struct {
	info os.FileInfo
	argv []string
	reg  registration
}

// Run at login, but never put an intentionally exited daemon (e.g. after
// revocation) in a restart loop. Only a crash requests a launchd restart.
func encodePlist(argv []string) (string, error) {
	var b strings.Builder
	b.WriteString(xml.Header + `<plist version="1.0">
<dict>
  <key>Label</key><string>` + agentLabel + `</string>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>Crashed</key><true/></dict>
  <key>Umask</key><integer>63</integer>
  <key>ProgramArguments</key>
  <array>
`)
	for _, arg := range argv {
		// XML replaces malformed input rather than preserving path bytes.
		if strings.ContainsAny(arg, "\ufffe\uffff") {
			return "", errAgent
		}
		b.WriteString("    <string>")
		if err := xml.EscapeText(&b, []byte(arg)); err != nil {
			return "", errAgent
		}
		b.WriteString("</string>\n")
	}
	b.WriteString("  </array>\n</dict>\n</plist>\n")
	if b.Len() > maxPlistSize {
		return "", errAgent
	}
	return b.String(), nil
}

func (a launchAgent) command(r registration) []string {
	return append([]string{a.launcher, "daemon", "run"}, r.flags()...)
}

func (a launchAgent) safePaths(r registration) bool {
	return validLauncher(a.launcher) && r.safePaths(a.launcher) && r.outside(a.plist)
}

func (a launchAgent) read() (agentPlist, error) {
	dir := filepath.Dir(a.plist)
	if !trustedDir(dir) {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) && trustedDir(filepath.Dir(dir)) {
			return agentPlist{}, nil
		}
		return agentPlist{}, errAgent
	}
	f, err := os.OpenFile(a.plist, os.O_RDONLY|unix.O_NOFOLLOW_ANY|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return agentPlist{}, nil
	}
	if err != nil {
		return agentPlist{}, errAgent
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.Mode() != 0o600 || info.Size() > maxPlistSize {
		return agentPlist{}, errAgent
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 {
		return agentPlist{}, errAgent
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPlistSize+1))
	if err != nil {
		return agentPlist{}, errAgent
	}
	return a.decode(info, data)
}

// Recover the options, then require the entire original serialization. Unknown
// keys, duplicate keys, alternative programs and extra arguments are not ours.
func (a launchAgent) decode(info os.FileInfo, data []byte) (agentPlist, error) {
	var document struct {
		Args []string `xml:"dict>array>string"`
	}
	if xml.Unmarshal(data, &document) != nil || len(document.Args) < 3 {
		return agentPlist{}, errAgent
	}
	r, ok := parseInstalledRegistration(document.Args[3:])
	if !ok {
		return agentPlist{}, errAgent
	}
	argv := a.command(r)
	want, err := encodePlist(argv)
	if err != nil || string(data) != want {
		return agentPlist{}, errAgent
	}
	return agentPlist{info: info, argv: argv, reg: r}, nil
}

func (a launchAgent) unchanged(p agentPlist) bool {
	current, err := a.read()
	return err == nil && current.info != nil && os.SameFile(p.info, current.info) && slices.Equal(p.argv, current.argv)
}

// Reading the plist can race with cancellation, even when the read fails.
func (a launchAgent) verifyUnchanged(ctx context.Context, p agentPlist) error {
	ok := a.unchanged(p)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ok {
		return errAgent
	}
	return nil
}

func (a launchAgent) remove(ctx context.Context, p agentPlist) error {
	if err := a.verifyUnchanged(ctx, p); err != nil {
		return err
	}
	if unix.Unlink(a.plist) != nil {
		return errAgent
	}
	return nil
}

func (a launchAgent) create(r registration) (agentPlist, error) {
	argv := a.command(r)
	text, err := encodePlist(argv)
	dir := filepath.Dir(a.plist)
	if err != nil || !trustedDir(filepath.Dir(dir)) {
		return agentPlist{}, errAgent
	}
	if err = os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return agentPlist{}, errAgent
	}
	if !trustedDir(dir) || !a.safePaths(r) {
		return agentPlist{}, errAgent
	}
	// A concurrent installation must never be replaced, even between print
	// and publication. Keep incomplete files out of the .plist namespace.
	f, err := os.CreateTemp(dir, ".memoh-*")
	if err != nil {
		return agentPlist{}, errAgent
	}
	defer func() { _ = os.Remove(f.Name()) }()
	info, statErr := f.Stat()
	_, err = f.WriteString(text)
	if f.Close() != nil || statErr != nil || err != nil || unix.RenameatxNp(unix.AT_FDCWD, f.Name(), unix.AT_FDCWD, a.plist, unix.RENAME_EXCL) != nil {
		return agentPlist{}, errAgent
	}
	return agentPlist{info: info, argv: argv, reg: r}, nil
}
