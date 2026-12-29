//go:build linux || darwin

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	register    = "register"
	unregister  = "unregister"
	status      = "status"
	serviceRun  = "__service-run"
	reload      = "daemon-reload"
	activeState = "ActiveState"
	maxUnitSize = 64 << 10
)

var (
	errInvalid  = errors.New("expected register --credential-provider /path --server https://host --workspace ID [--workdir /path] [--file-root /path] [--state-dir /path], unregister or status")
	errUnit     = errors.New("refusing to manage an unrecognized or modified user unit")
	errManager  = errors.New("systemd user manager operation failed")
	errProvider = errors.New("a trusted credential provider executable is required")
)

type manager struct {
	launcher, unit, systemctl, home string
	env                             []string
	replace                         func(string, *os.File, []string, []string) error
}

func (m manager) run(ctx context.Context, action string, args []string, stdout io.Writer) error {
	_, tool := os.LookupEnv("MEMOHD_TOOL_SOCKET")
	_, token := os.LookupEnv("MEMOHD_TOKEN")
	if tool || token || !validLauncher(m.launcher) {
		return errors.New("service management requires the installed launcher outside a tool session and no credential environment variable")
	}
	switch action {
	case register, serviceRun:
		r, ok := parse(args)
		if !ok {
			return errInvalid
		}
		if !r.safePaths(m.launcher, m.home) {
			return errProvider
		}
		provider := pinExecutable(r.provider, false)
		if provider == nil {
			return errProvider
		}
		defer provider.Close()
		if action == register {
			return m.install(ctx, r)
		}
		return m.start(ctx, r, provider)
	case unregister, status:
		if len(args) == 0 {
			return m.inspect(ctx, action, stdout)
		}
	}
	return errInvalid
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

func (m manager) install(ctx context.Context, r registration) error {
	want := r.text(m.launcher)
	current, err := m.read()
	if err != nil {
		return err
	}
	if current == "" {
		if err = m.create(ctx, want); err != nil {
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
	if state[activeState] == "active" && state["UnitFileState"] == "enabled" {
		return nil
	}
	_, err = m.control(ctx, "enable", "--now", unitName)
	return err
}

func (m manager) inspect(ctx context.Context, action string, stdout io.Writer) error {
	current, err := m.read()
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
		if state[activeState] != "active" {
			return errors.New("daemon service is not active")
		}
		return nil
	}
	if _, err = m.control(ctx, "disable", "--now", unitName); err != nil {
		return err
	}
	if check, readErr := m.read(); readErr != nil || check != current || os.Remove(m.unit) != nil {
		return errUnit
	}
	_, err = m.control(ctx, reload)
	return err
}

func (m manager) read() (string, error) {
	info, err := os.Lstat(m.unit)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || !trustedDir(filepath.Dir(m.unit)) {
		return "", errUnit
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() || st.Nlink != 1 || info.Size() > maxUnitSize {
		return "", errUnit
	}
	data, err := os.ReadFile(m.unit)
	text := string(data)
	args := strings.TrimSuffix(strings.TrimPrefix(text, unitStart+m.launcher+" daemon __service-run "), unitEnd)
	r, valid := parse(strings.Fields(args))
	if err != nil || !valid || text != r.text(m.launcher) {
		return "", errUnit
	}
	return text, nil
}

func (m manager) create(ctx context.Context, text string) error {
	if err := m.absent(ctx); err != nil {
		return err
	}
	dir := filepath.Dir(m.unit)
	if len(text) > maxUnitSize || !makeUnitDir(dir) {
		return errUnit
	}
	// Publish only a complete unit and never replace an existing entry.
	f, err := os.CreateTemp(dir, ".memoh-*")
	if err != nil {
		return errUnit
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.WriteString(text)
	if f.Close() != nil || err != nil || os.Link(f.Name(), m.unit) != nil {
		return errUnit
	}
	return nil
}

func (m manager) checkMain(ctx context.Context, r registration) error {
	text, err := m.read()
	if err != nil || text != r.text(m.launcher) {
		return errUnit
	}
	state, err := m.loaded(ctx)
	if err != nil || state["MainPID"] != strconv.Itoa(os.Getpid()) {
		return errUnit
	}
	if !validLauncher(m.launcher) || !r.safePaths(m.launcher, m.home) {
		return errProvider
	}
	return nil
}

func (m manager) start(ctx context.Context, r registration, provider *Executable) error {
	launcher := PinLauncher(m.launcher)
	if launcher == nil {
		return errUnit
	}
	defer launcher.Close()
	if err := m.checkMain(ctx, r); err != nil {
		return err
	}
	input, err := m.provide(ctx, provider)
	if err != nil {
		return err
	}
	defer func() { _ = input.Close() }()
	if err = m.checkMain(ctx, r); err != nil {
		return err
	}
	if _, err = provider.ExecutionPath(); err != nil {
		return errProvider
	}
	path, err := launcher.ExecutionPath()
	if err != nil || ctx.Err() != nil {
		return errUnit
	}
	argv := append([]string{m.launcher, "daemon", "run"}, r.args...)
	if err := m.replace(path, input, argv, m.env); err != nil {
		return errors.New("cannot start the installed launcher")
	}
	return nil
}

func (m manager) provide(ctx context.Context, provider *Executable) (*os.File, error) {
	path, err := provider.ExecutionPath()
	if err != nil {
		return nil, errProvider
	}
	// One credential fits in an empty pipe. Wait for success before handing
	// the unread pipe to the launcher, bounding a stalled or oversized writer.
	input, output, err := os.Pipe()
	if err != nil {
		return nil, errProvider
	}
	deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(deadline, path) //nolint:gosec // G204: only the verified open provider, without a shell or arguments.
	cmd.Args[0] = provider.file.Name()
	if runtime.GOOS == "linux" {
		// The child must have the pinned file at its own fd 3, including
		// when the kernel passes the descriptor path to a script interpreter.
		cmd.ExtraFiles = []*os.File{provider.file}
		cmd.Path = "/proc/self/fd/3"
	}
	cmd.Env, cmd.Stdout = m.env, output
	err = cmd.Run()
	if output.Close() != nil || err != nil || deadline.Err() != nil {
		_ = input.Close()
		return nil, errProvider
	}
	return input, nil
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
