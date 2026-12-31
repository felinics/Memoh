//go:build linux || darwin

package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const (
	reload        = "daemon-reload"
	activeState   = "ActiveState"
	systemdActive = "active"
	stateHomeEnv  = "XDG_STATE_HOME"
	maxUnitSize   = 64 << 10
)

const (
	unitName   = "memohd.service"
	unitHeader = `[Unit]
Description=Memoh Workspace client

[Service]
Type=exec
NoNewPrivileges=yes
UMask=0077
LimitCORE=0
`
	unitEnvPrefix  = "Environment=" + stateHomeEnv + "="
	unitExecPrefix = "ExecStart="
	unitEnd        = `

[Install]
WantedBy=default.target
`
)

var (
	errUnit      = errors.New("refusing to manage an unrecognized or modified user unit")
	errUnitWrite = errors.New("cannot write to the systemd user unit directory; check its permissions and available space")
	errManager   = errors.New("systemd user manager operation failed")
	pathWord     = regexp.MustCompile(`^/[a-zA-Z0-9_./+-]*$`)
)

type manager struct {
	launcher, unit, systemctl string
	env                       []string
	xdgStateHome              string
}

func (m manager) execute(ctx context.Context, cmd Command, stdout io.Writer) error {
	if !validLauncher(m.launcher) {
		return errInvalid
	}
	if cmd.action == absent {
		return m.requireAbsent(ctx)
	}
	switch cmd.action {
	case register, preflight, start, restart:
		r, ok := cmd.validatedForAction(cmd.action)
		if !ok {
			return errInvalid
		}
		r.xdgStateHome = m.resolveStateHome()
		if !r.systemdSafe(m.launcher) || !r.safeTarget(m.launcher, m.unit) {
			return errInvalid
		}
		switch cmd.action {
		case preflight:
			return m.preflight(ctx)
		case register:
			return m.install(ctx, r)
		default:
			return m.change(ctx, cmd.action, r.text(m.launcher))
		}
	case stop:
		return m.change(ctx, stop, "")
	case status, unregister:
		return m.inspect(ctx, cmd.action, stdout)
	default:
		return errInvalid
	}
}

// Do not use systemctl status: it includes journal entries and process arguments.
func (m manager) control(ctx context.Context, args ...string) (string, error) {
	argv := append([]string{"--user", "--no-pager", "--no-ask-password"}, args...)
	cmd := exec.CommandContext(ctx, m.systemctl, argv...) //nolint:gosec // G204: fixed systemctl path, actions and unit name, never user arguments.
	cmd.Env = m.env
	out, err := cmd.Output()
	if err != nil {
		return "", errManager
	}
	return string(out), nil
}

func (m manager) show(ctx context.Context) (map[string]string, error) {
	const properties = "--property=LoadState,FragmentPath,DropInPaths,ActiveState,UnitFileState,MainPID,NeedDaemonReload"
	text, err := m.control(ctx, "show", properties, unitName)
	if err != nil {
		return nil, err
	}
	state := make(map[string]string)
	for line := range strings.SplitSeq(text, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			state[key] = value
		}
	}
	if state["DropInPaths"] != "" {
		return nil, errUnit
	}
	return state, nil
}

func (m manager) loaded(ctx context.Context) (map[string]string, error) {
	state, err := m.show(ctx)
	if err != nil {
		return nil, err
	}
	if state["LoadState"] != "loaded" || state["FragmentPath"] != m.unit || state["NeedDaemonReload"] != "no" {
		return nil, errUnit
	}
	return state, nil
}

func (m manager) absent(ctx context.Context) error {
	state, err := m.show(ctx)
	if err != nil {
		return err
	}
	if state["LoadState"] != "not-found" || state["FragmentPath"] != "" || state[activeState] != "inactive" || state["MainPID"] != "0" {
		return errUnit
	}
	return nil
}

func (m manager) requireAbsent(ctx context.Context) error {
	current, _, err := m.read()
	if err != nil {
		return err
	}
	if current != "" {
		return errExisting
	}
	return m.absent(ctx)
}

// Exercise the same exclusive publication as registration without creating a
// service. A trusted directory may still be read-only or disallow hard links.
func (m manager) preflight(ctx context.Context) error {
	if err := m.requireAbsent(ctx); err != nil {
		return err
	}
	probe := filepath.Join(filepath.Dir(m.unit), ".memoh-probe-"+rand.Text())
	if err := publishUnit(probe, "# directory check\n"); err != nil {
		return err
	}
	if os.Remove(probe) != nil {
		return errUnitWrite
	}
	return nil
}

func (m manager) change(ctx context.Context, action, want string) error {
	current, info, err := m.read()
	if err != nil || info == nil || (want != "" && current != want) {
		return errUnit
	}
	if _, err = m.loaded(ctx); err != nil {
		return err
	}
	if !m.unchanged(current, info) {
		return errUnit
	}
	_, err = m.control(ctx, action, unitName)
	return err
}

func (m manager) install(ctx context.Context, r registration) error {
	want := r.text(m.launcher)
	current, original, err := m.read()
	if err != nil {
		return err
	}
	if current == "" {
		if err = m.absent(ctx); err != nil {
			return err
		}
		if err = publishUnit(m.unit, want); err != nil {
			return err
		}
	} else if current != want {
		return errors.New("unregister the existing service before changing its settings")
	}
	if _, err = m.control(ctx, reload); err != nil {
		return err
	}
	state, err := m.loaded(ctx)
	if err != nil {
		return err
	}
	if !m.unchanged(want, original) || !r.safeTarget(m.launcher, m.unit) {
		return errUnit
	}
	if state[activeState] == systemdActive && state["UnitFileState"] == "enabled" {
		return nil
	}
	_, err = m.control(ctx, "enable", "--now", unitName)
	return err
}

func (m manager) inspect(ctx context.Context, action string, stdout io.Writer) error {
	current, original, err := m.read()
	if err != nil {
		return err
	}
	if current == "" {
		if action == unregister {
			return m.absent(ctx)
		}
		return errors.New("daemon service is not registered")
	}
	state, err := m.loaded(ctx)
	if err != nil {
		return err
	}
	if action == status {
		_, _ = fmt.Fprintf(stdout, "%s: %s (%s)\n", unitName, state[activeState], state["UnitFileState"])
		if state[activeState] != systemdActive {
			return errors.New("daemon service is not active")
		}
		return nil
	}
	return m.remove(ctx, current, original)
}

func (m manager) remove(ctx context.Context, current string, original os.FileInfo) error {
	if !m.unchanged(current, original) {
		return errUnit
	}
	if _, err := m.control(ctx, "disable", "--now", unitName); err != nil {
		return err
	}
	// systemd remembers failed services even after their files disappear.
	// Reset only our stopped unit, while its original definition is verifiable.
	state, err := m.loaded(ctx)
	if err != nil {
		return err
	}
	if state[activeState] == "failed" {
		if state["MainPID"] != "0" || !m.unchanged(current, original) {
			return errUnit
		}
		if _, err = m.control(ctx, "reset-failed", unitName); err != nil {
			return err
		}
	} else if state[activeState] != "inactive" {
		return errUnit
	}
	if !m.unchanged(current, original) || os.Remove(m.unit) != nil {
		return errUnit
	}
	if _, err = m.control(ctx, reload); err != nil {
		return err
	}
	return m.requireAbsent(ctx)
}

func (m manager) unchanged(want string, original os.FileInfo) bool {
	text, info, err := m.read()
	return err == nil && info != nil && text == want && (original == nil || os.SameFile(original, info))
}

func (m manager) read() (string, os.FileInfo, error) {
	f, err := os.OpenFile(m.unit, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, errUnit
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trustedDir(filepath.Dir(m.unit)) {
		return "", nil, errUnit
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || st.Nlink != 1 || info.Size() > maxUnitSize {
		return "", nil, errUnit
	}
	data, err := io.ReadAll(io.LimitReader(f, maxUnitSize+1))
	text := string(data)
	if _, valid := parseUnit(text, m.launcher); err != nil || !valid {
		return "", nil, errUnit
	}
	return text, info, nil
}

func (m manager) resolveStateHome() string {
	if m.xdgStateHome != "" {
		return m.xdgStateHome
	}
	return os.Getenv(stateHomeEnv)
}

// Publish only a complete file and never replace an existing entry.
func publishUnit(target, text string) error {
	dir := filepath.Dir(target)
	if len(text) > maxUnitSize || !makeUnitDir(dir) {
		return errUnitWrite
	}
	f, err := os.CreateTemp(dir, ".memoh-*")
	if err != nil {
		return errUnitWrite
	}
	_, err = f.WriteString(text)
	if f.Close() != nil || err != nil || os.Link(f.Name(), target) != nil {
		_ = os.Remove(f.Name())
		return errUnitWrite
	}
	if os.Remove(f.Name()) != nil {
		return errUnitWrite
	}
	return nil
}

// Check the existing parent before creating any missing directories.
func makeUnitDir(dir string) bool {
	parent := dir
	for {
		_, err := os.Lstat(parent)
		if !errors.Is(err, os.ErrNotExist) {
			break
		}
		parent = filepath.Dir(parent)
	}
	return trustedDir(parent) && os.MkdirAll(dir, 0o700) == nil && trustedDir(dir)
}

func parseUnit(text, launcher string) (registration, bool) {
	body, ok := strings.CutPrefix(text, unitHeader)
	if !ok {
		return registration{}, false
	}
	var stateHome string
	if rest, hasEnv := strings.CutPrefix(body, unitEnvPrefix); hasEnv {
		value, after, hasNewline := strings.Cut(rest, "\n")
		if !hasNewline || !validStateHomeSyntax(value) {
			return registration{}, false
		}
		stateHome, body = value, after
	}
	execBody, ok := strings.CutPrefix(body, unitExecPrefix+launcher+" daemon run ")
	if !ok {
		return registration{}, false
	}
	args, ok := strings.CutSuffix(execBody, unitEnd)
	if !ok {
		return registration{}, false
	}
	r, valid := parseInstalledRegistration(strings.Fields(args))
	if !valid {
		return registration{}, false
	}
	r.xdgStateHome = stateHome
	if !r.systemdSafe(launcher) || text != r.text(launcher) {
		return registration{}, false
	}
	return r, true
}

func validStateHomeSyntax(path string) bool {
	return validPath(path) && pathWord.MatchString(path)
}

func (r registration) safeStateHome() bool {
	return r.xdgStateHome == "" || r.outside(filepath.Join(r.xdgStateHome, "memoh", "credentials"))
}

func (r registration) safeTarget(launcher, unit string) bool {
	return validLauncher(launcher) && r.safePaths(launcher) && r.outside(unit) && r.safeStateHome()
}

// ExecStart interprets quoting, variables and specifiers without a shell.
func (r registration) systemdSafe(launcher string) bool {
	for _, path := range []string{launcher, r.workdir, r.fileRoot, r.stateDir} {
		if path != "" && !pathWord.MatchString(path) {
			return false
		}
	}
	return r.xdgStateHome == "" || validStateHomeSyntax(r.xdgStateHome)
}

func (r registration) text(launcher string) string {
	var b strings.Builder
	b.WriteString(unitHeader)
	if r.xdgStateHome != "" {
		b.WriteString(unitEnvPrefix)
		b.WriteString(r.xdgStateHome)
		b.WriteByte('\n')
	}
	b.WriteString(unitExecPrefix)
	b.WriteString(launcher)
	b.WriteString(" daemon run ")
	b.WriteString(strings.Join(r.flags(), " "))
	b.WriteString(unitEnd)
	return b.String()
}
