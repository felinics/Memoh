//go:build linux || darwin

package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

const (
	reload                       = "daemon-reload"
	activeState                  = "ActiveState"
	systemdActive                = "active"
	systemdInactive              = "inactive"
	loadStateLoaded              = "loaded"
	loadStateNotFound            = "not-found"
	userFlag                     = "--user"
	stateHomeEnv                 = "XDG_STATE_HOME"
	maxUnitSize                  = 64 << 10
	maxProbeOutputSize           = 64 << 10
	showProperties               = "--property=LoadState,FragmentPath,DropInPaths,ActiveState,UnitFileState,MainPID,NeedDaemonReload"
	reasonUnitForeign            = "unit_foreign"
	reasonRuntimeSocketStatError = "runtime_socket_stat_error"
)

const (
	UserManagerAvailable   UserManagerStatus = "available"
	UserManagerUnavailable UserManagerStatus = "unavailable"
	UserManagerError       UserManagerStatus = "error"
	UserManagerUnknown     UserManagerStatus = "unknown"

	UnitAbsent  UnitOwnership = "absent"
	UnitOwned   UnitOwnership = "owned"
	UnitForeign UnitOwnership = "foreign"
	UnitUnknown UnitOwnership = "unknown"
)

const (
	pathAbsent pathPresence = iota
	pathPresent
	pathError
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

// UserManagerStatus describes the read-only health of the systemd user manager.
type UserManagerStatus string

// UnitOwnership describes whether memohd.service belongs to the verified launcher.
type UnitOwnership string

// UserManagerProbe is the read-only inspection result for the systemd user
// manager and memohd.service.
type UserManagerProbe struct {
	Status        UserManagerStatus
	Reason        string
	UnitOwnership UnitOwnership
	ActiveState   string
	MainPID       string
	Err           error
}

type pathPresence int

type manager struct {
	launcher, unit, systemctl string
	env                       []string
	xdgStateHome              string
}

type probeSpec struct {
	manager    manager
	runtimeDir string
	dbusAddr   string
}

type cappedBuffer struct {
	buf bytes.Buffer
}

type unitFileCheck struct {
	owned bool
	done  bool
	reg   registration
	text  string
	info  os.FileInfo
	snap  Snapshot
	err   error
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if remain := maxProbeOutputSize - b.buf.Len(); remain > 0 {
		_, _ = b.buf.Write(p[:min(len(p), remain)])
	}
	return len(p), nil
}

func (m manager) execute(ctx context.Context, cmd Command, stdout io.Writer) error {
	if !validLauncher(m.launcher) {
		return errInvalid
	}
	if cmd.prior.active && cmd.action != preflight && cmd.action != register && cmd.action != unregister {
		return errInvalid
	}
	if cmd.action == absent {
		return m.requireAbsent(ctx)
	}
	switch cmd.action {
	case register, preflight, start, restart:
		return m.executeConfigured(ctx, cmd)
	case stop:
		return m.change(ctx, stop, "")
	case status, unregister:
		return m.inspect(ctx, cmd.action, cmd.prior, stdout)
	default:
		return errInvalid
	}
}

func (m manager) executeConfigured(ctx context.Context, cmd Command) error {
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
		return m.preflight(ctx, cmd.prior)
	case register:
		return m.install(ctx, r, cmd.prior)
	default:
		return m.change(ctx, cmd.action, r.text(m.launcher))
	}
}

// Do not use systemctl status: it includes journal entries and process arguments.
func (m manager) control(ctx context.Context, args ...string) (string, error) {
	argv := append([]string{userFlag, "--no-pager", "--no-ask-password"}, args...)
	cmd := exec.CommandContext(ctx, m.systemctl, argv...) //nolint:gosec // G204: fixed systemctl path, actions and unit name, never user arguments.
	cmd.Env = m.env
	out, err := cmd.Output()
	if err != nil {
		return "", errManager
	}
	return string(out), nil
}

func (m manager) controlWithOutput(ctx context.Context, args ...string) (string, string, error) {
	argv := append([]string{userFlag, "--no-pager", "--no-ask-password"}, args...)
	cmd := exec.CommandContext(ctx, m.systemctl, argv...) //nolint:gosec // G204: fixed systemctl path, actions and unit name, never user arguments.
	cmd.Env = m.env
	var outBuf, errBuf cappedBuffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.buf.String(), errBuf.buf.String(), err
}

func (m manager) show(ctx context.Context) (map[string]string, error) {
	text, err := m.control(ctx, "show", showProperties, unitName)
	if err != nil {
		return nil, err
	}
	state := parseShowProperties(text)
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
	if state["LoadState"] != loadStateLoaded || state["FragmentPath"] != m.unit || state["NeedDaemonReload"] != "no" {
		return nil, errUnit
	}
	return state, nil
}

func (m manager) absent(ctx context.Context) error {
	state, err := m.show(ctx)
	if err != nil {
		return err
	}
	if state["LoadState"] != loadStateNotFound || state["FragmentPath"] != "" || state[activeState] != systemdInactive || state["MainPID"] != "0" {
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
func (m manager) preflight(ctx context.Context, prior snapshotMatch) error {
	if !prior.active || (prior.absent && !prior.invalid) {
		if err := m.requireAbsent(ctx); err != nil {
			return err
		}
	} else {
		if err := m.requireReplacing(ctx, prior); err != nil {
			return err
		}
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

func (m manager) requireReplacing(ctx context.Context, prior snapshotMatch) error {
	if !validPOSIXPrior(prior, m.launcher) {
		return errUnit
	}
	current, info, err := m.read()
	if err != nil {
		return err
	}
	if current == "" {
		return m.absent(ctx)
	}
	if !m.matchesPrior(prior, current, info) {
		return errExisting
	}
	if _, err = m.loaded(ctx); err != nil {
		return err
	}
	if !m.unchanged(current, info) {
		return errUnit
	}
	return nil
}

func (m manager) matchesPrior(prior snapshotMatch, current string, info os.FileInfo) bool {
	if !validPOSIXPrior(prior, m.launcher) || info == nil || current != prior.definition {
		return false
	}
	id, ok := fileIdentity(info)
	return ok && id == prior.fileID
}

func validPOSIXPrior(prior snapshotMatch, launcher string) bool {
	return prior.validOwned(launcher) && prior.fileID != ""
}

func validPOSIXReplace(prior snapshotMatch, launcher string) bool {
	if !prior.validReplace(launcher) {
		return false
	}
	return !prior.active || prior.absent || prior.fileID != ""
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

func (m manager) install(ctx context.Context, r registration, prior snapshotMatch) error {
	if !validPOSIXReplace(prior, m.launcher) {
		return errUnit
	}
	want := r.text(m.launcher)
	original, err := m.prepareInstallUnit(ctx, want, prior)
	if err != nil {
		return err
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

func (m manager) prepareInstallUnit(ctx context.Context, want string, prior snapshotMatch) (os.FileInfo, error) {
	current, original, err := m.read()
	if err != nil {
		return nil, err
	}
	if current != "" && current != want {
		if !m.matchesPrior(prior, current, original) {
			return nil, errors.New("unregister the existing service before changing its settings")
		}
		if _, err = m.loaded(ctx); err != nil {
			return nil, err
		}
		if err = m.remove(ctx, current, original); err != nil {
			return nil, err
		}
		current, original = "", nil
	}
	if current != "" {
		return original, nil
	}
	if err = m.absent(ctx); err != nil {
		return nil, err
	}
	if err = publishUnit(m.unit, want); err != nil {
		return nil, err
	}
	info, err := os.Lstat(m.unit)
	if err != nil {
		return nil, errUnit
	}
	return info, nil
}

func (m manager) inspect(ctx context.Context, action string, prior snapshotMatch, stdout io.Writer) error {
	if action == unregister && prior.active && !validPOSIXPrior(prior, m.launcher) {
		return errUnit
	}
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
	if action == unregister && prior.active && !m.matchesPrior(prior, current, original) {
		return errUnit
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
	} else if state[activeState] != systemdInactive {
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

func (m manager) readActive() (string, os.FileInfo, error) {
	current, info, err := m.read()
	if err != nil || info == nil {
		return "", nil, errUnit
	}
	r, valid := parseUnit(current, m.launcher)
	if !valid || !r.activeFileRoot() || !r.systemdSafe(m.launcher) || !r.safeTarget(m.launcher, m.unit) {
		return "", nil, errUnit
	}
	return current, info, nil
}

func (m manager) checkOwnedActive(ctx context.Context, expectedPID int) error {
	if !validLauncher(m.launcher) {
		return errInvalid
	}
	current, info, err := m.readActive()
	if err != nil {
		return err
	}
	state, err := m.loaded(ctx)
	if err != nil {
		return err
	}
	if !m.unchanged(current, info) {
		return errUnit
	}
	if state[activeState] != systemdActive {
		return errors.New("daemon service is not active")
	}
	pid, err := strconv.Atoi(state["MainPID"])
	if err != nil || pid <= 0 {
		return errors.New("daemon service has no active main process")
	}
	if expectedPID > 0 && pid != expectedPID {
		return fmt.Errorf("daemon service main PID %d does not match expected PID %d", pid, expectedPID)
	}
	return nil
}

func (s probeSpec) probe(ctx context.Context) UserManagerProbe {
	if !validLauncher(s.manager.launcher) {
		return UserManagerProbe{
			Status:        UserManagerError,
			Reason:        "invalid_launcher",
			UnitOwnership: UnitUnknown,
			Err:           errInvalid,
		}
	}
	ownership, unitText, unitInfo, unitProbe := s.manager.probeUnitFile()
	if unitProbe != nil {
		return *unitProbe
	}
	if statProbe := s.probeSystemctlBinary(ownership); statProbe != nil {
		return *statProbe
	}
	stdout, stderr, err := s.manager.controlWithOutput(ctx, "show", showProperties, unitName)
	if err != nil {
		return s.probeShowError(ctx, ownership, stderr, err)
	}
	return s.probeShowOutput(ownership, unitText, unitInfo, stdout)
}

func (s probeSpec) inspectSnapshot(ctx context.Context) (Snapshot, error) {
	if !validLauncher(s.manager.launcher) {
		return Snapshot{State: SnapshotUnknown, Err: errInvalid}, errInvalid
	}
	check := s.manager.inspectUnitFile()
	if check.done {
		return check.snap, check.err
	}
	ownership := UnitAbsent
	if check.owned {
		ownership = UnitOwned
	}
	if statProbe := s.probeSystemctlBinary(ownership); statProbe != nil {
		if !check.owned && statProbe.Status == UserManagerUnavailable {
			return Snapshot{State: SnapshotAbsent}, nil
		}
		return Snapshot{State: SnapshotUnknown, Err: statProbe.Err}, statProbe.Err
	}
	stdout, stderr, err := s.manager.controlWithOutput(ctx, "show", showProperties, unitName)
	if err != nil {
		res := s.probeShowError(ctx, ownership, stderr, err)
		if !check.owned && res.Status == UserManagerUnavailable {
			return Snapshot{State: SnapshotAbsent}, nil
		}
		return Snapshot{State: SnapshotUnknown, Err: res.Err}, res.Err
	}
	return s.snapshotFromShow(check, stdout)
}

func (m manager) inspectUnitFile() unitFileCheck {
	linfo, lstatErr := os.Lstat(m.unit)
	if errors.Is(lstatErr, os.ErrNotExist) {
		return unitFileCheck{}
	}
	if lstatErr != nil {
		return unitFileCheck{done: true, snap: Snapshot{State: SnapshotUnknown, Err: lstatErr}, err: lstatErr}
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return unitFileCheck{done: true, snap: Snapshot{State: SnapshotForeign, Err: errUnit}}
	}
	text, info, err := m.read()
	if err != nil || info == nil {
		return unitFileCheck{done: true, snap: Snapshot{State: SnapshotForeign, Err: errUnit}}
	}
	reg, ok := parseUnit(text, m.launcher)
	if !ok {
		return unitFileCheck{done: true, snap: Snapshot{State: SnapshotForeign, Err: errUnit}}
	}
	return unitFileCheck{owned: true, reg: reg, text: text, info: info}
}

func (s probeSpec) snapshotFromShow(check unitFileCheck, stdout string) (Snapshot, error) {
	state := parseShowProperties(stdout)
	if state["DropInPaths"] != "" {
		return Snapshot{State: SnapshotForeign, Err: errUnit}, nil
	}
	switch state["LoadState"] {
	case loadStateNotFound:
		return snapshotFromNotFound(check.owned, state)
	case loadStateLoaded:
		return s.snapshotFromLoaded(check, state)
	default:
		return Snapshot{State: SnapshotForeign, Err: errUnit}, nil
	}
}

func snapshotFromNotFound(owned bool, state map[string]string) (Snapshot, error) {
	needReload := state["NeedDaemonReload"] != "" && state["NeedDaemonReload"] != "no"
	if owned || needReload || state["FragmentPath"] != "" || state[activeState] != systemdInactive || state["MainPID"] != "0" {
		return Snapshot{State: SnapshotForeign, Err: errUnit}, nil
	}
	return Snapshot{State: SnapshotAbsent}, nil
}

func (s probeSpec) snapshotFromLoaded(check unitFileCheck, state map[string]string) (Snapshot, error) {
	if !check.owned || state["FragmentPath"] != s.manager.unit || state["NeedDaemonReload"] != "no" ||
		!s.manager.unchanged(check.text, check.info) {
		return Snapshot{State: SnapshotForeign, Err: errUnit}, nil
	}
	fileID, ok := fileIdentity(check.info)
	if !ok {
		return Snapshot{State: SnapshotUnknown, Err: errUnit}, errUnit
	}
	return Snapshot{
		State:         SnapshotOwned,
		Running:       state[activeState] == systemdActive,
		Launcher:      s.manager.launcher,
		Server:        check.reg.server,
		WorkspaceID:   check.reg.workspace,
		Workdir:       check.reg.workdir,
		FileRoot:      check.reg.fileRoot,
		StateDir:      check.reg.stateDir,
		LegacyNoFiles: check.reg.fileRoot == "",
		definition:    check.text,
		fileID:        fileID,
	}, nil
}

func fileIdentity(info os.FileInfo) (string, bool) {
	if info == nil {
		return "", false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), true
}

func (m manager) probeUnitFile() (UnitOwnership, string, os.FileInfo, *UserManagerProbe) {
	linfo, lstatErr := os.Lstat(m.unit)
	if errors.Is(lstatErr, os.ErrNotExist) {
		return UnitAbsent, "", nil, nil
	}
	if lstatErr != nil {
		return UnitUnknown, "", nil, &UserManagerProbe{
			Status:        UserManagerError,
			Reason:        "unit_stat_error",
			UnitOwnership: UnitUnknown,
			Err:           lstatErr,
		}
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return UnitForeign, "", nil, &UserManagerProbe{
			Status:        UserManagerError,
			Reason:        reasonUnitForeign,
			UnitOwnership: UnitForeign,
			Err:           errUnit,
		}
	}
	text, info, err := m.readActive()
	if err != nil {
		return UnitForeign, "", nil, &UserManagerProbe{
			Status:        UserManagerError,
			Reason:        reasonUnitForeign,
			UnitOwnership: UnitForeign,
			Err:           errUnit,
		}
	}
	return UnitOwned, text, info, nil
}

func (s probeSpec) probeSystemctlBinary(ownership UnitOwnership) *UserManagerProbe {
	info, err := os.Stat(s.manager.systemctl)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res := s.probeSystemctlMissing(ownership, err)
			return &res
		}
		return &UserManagerProbe{
			Status:        UserManagerError,
			Reason:        "systemctl_stat_error",
			UnitOwnership: ownership,
			Err:           err,
		}
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return &UserManagerProbe{
			Status:        UserManagerError,
			Reason:        "systemctl_not_executable",
			UnitOwnership: ownership,
			Err:           errManager,
		}
	}
	return nil
}

func (s probeSpec) probeSystemctlMissing(ownership UnitOwnership, statErr error) UserManagerProbe {
	if _, lerr := os.Lstat(s.manager.systemctl); lerr == nil {
		return UserManagerProbe{Status: UserManagerError, Reason: "systemctl_broken_symlink", UnitOwnership: ownership, Err: statErr}
	} else if !errors.Is(lerr, os.ErrNotExist) {
		return UserManagerProbe{Status: UserManagerError, Reason: "systemctl_stat_error", UnitOwnership: ownership, Err: lerr}
	}
	if ownership != UnitAbsent {
		return UserManagerProbe{Status: UserManagerError, Reason: "systemctl_missing_with_unit", UnitOwnership: ownership, Err: statErr}
	}
	privatePresence := inspectRuntimePath(filepath.Join(s.runtimeDir, "systemd", "private"))
	if privatePresence == pathPresent {
		return UserManagerProbe{Status: UserManagerError, Reason: "systemctl_missing_with_systemd_socket", UnitOwnership: ownership, Err: statErr}
	}
	if privatePresence == pathError {
		return UserManagerProbe{Status: UserManagerError, Reason: reasonRuntimeSocketStatError, UnitOwnership: ownership, Err: statErr}
	}
	busPresence := inspectRuntimePath(filepath.Join(s.runtimeDir, "bus"))
	if busPresence == pathPresent {
		return UserManagerProbe{Status: UserManagerError, Reason: "systemctl_missing_with_bus_socket", UnitOwnership: ownership, Err: statErr}
	}
	if busPresence == pathError {
		return UserManagerProbe{Status: UserManagerError, Reason: reasonRuntimeSocketStatError, UnitOwnership: ownership, Err: statErr}
	}
	dbusPresence := inspectDBusSessionAddress(s.dbusAddr)
	if dbusPresence == pathPresent {
		return UserManagerProbe{Status: UserManagerError, Reason: "systemctl_missing_with_dbus_socket", UnitOwnership: ownership, Err: statErr}
	}
	if dbusPresence == pathError {
		return UserManagerProbe{Status: UserManagerError, Reason: reasonRuntimeSocketStatError, UnitOwnership: ownership, Err: statErr}
	}
	return UserManagerProbe{Status: UserManagerUnavailable, Reason: "systemctl_missing", UnitOwnership: UnitAbsent, Err: statErr}
}

func (s probeSpec) probeShowOutput(ownership UnitOwnership, unitText string, unitInfo os.FileInfo, stdout string) UserManagerProbe {
	state := parseShowProperties(stdout)
	if state["DropInPaths"] != "" {
		return UserManagerProbe{Status: UserManagerError, Reason: "unit_has_dropins", UnitOwnership: UnitForeign, ActiveState: state[activeState], MainPID: state["MainPID"], Err: errUnit}
	}
	loadState := state["LoadState"]
	switch loadState {
	case loadStateNotFound:
		if state["NeedDaemonReload"] != "" && state["NeedDaemonReload"] != "no" {
			return UserManagerProbe{Status: UserManagerError, Reason: "unit_needs_daemon_reload", UnitOwnership: UnitForeign, ActiveState: state[activeState], MainPID: state["MainPID"], Err: errUnit}
		}
		if state["FragmentPath"] != "" || state[activeState] != systemdInactive || state["MainPID"] != "0" {
			return UserManagerProbe{Status: UserManagerError, Reason: "unit_state_conflict", UnitOwnership: UnitForeign, ActiveState: state[activeState], MainPID: state["MainPID"], Err: errUnit}
		}
		if ownership != UnitAbsent {
			return UserManagerProbe{Status: UserManagerError, Reason: "unit_not_loaded", UnitOwnership: ownership, ActiveState: state[activeState], MainPID: state["MainPID"], Err: errUnit}
		}
		return UserManagerProbe{Status: UserManagerAvailable, Reason: "available", UnitOwnership: UnitAbsent, ActiveState: state[activeState], MainPID: state["MainPID"]}
	case loadStateLoaded:
		if state["FragmentPath"] != s.manager.unit {
			return UserManagerProbe{Status: UserManagerError, Reason: "unit_foreign_fragment", UnitOwnership: UnitForeign, ActiveState: state[activeState], MainPID: state["MainPID"], Err: errUnit}
		}
		if state["NeedDaemonReload"] != "no" {
			return UserManagerProbe{Status: UserManagerError, Reason: "unit_needs_daemon_reload", UnitOwnership: UnitForeign, ActiveState: state[activeState], MainPID: state["MainPID"], Err: errUnit}
		}
		if ownership != UnitOwned {
			return UserManagerProbe{Status: UserManagerError, Reason: "unit_missing_on_disk", UnitOwnership: UnitForeign, ActiveState: state[activeState], MainPID: state["MainPID"], Err: errUnit}
		}
		if !s.manager.unchanged(unitText, unitInfo) {
			return UserManagerProbe{Status: UserManagerError, Reason: "unit_modified", UnitOwnership: UnitForeign, ActiveState: state[activeState], MainPID: state["MainPID"], Err: errUnit}
		}
		return UserManagerProbe{Status: UserManagerAvailable, Reason: "available", UnitOwnership: UnitOwned, ActiveState: state[activeState], MainPID: state["MainPID"]}
	default:
		return UserManagerProbe{Status: UserManagerError, Reason: "unit_unexpected_load_state", UnitOwnership: UnitForeign, ActiveState: state[activeState], MainPID: state["MainPID"], Err: errUnit}
	}
}

func (s probeSpec) probeShowError(ctx context.Context, ownership UnitOwnership, stderr string, err error) UserManagerProbe {
	if ctx.Err() != nil {
		return UserManagerProbe{Status: UserManagerUnknown, Reason: "probe_context_canceled", UnitOwnership: ownership, Err: ctx.Err()}
	}
	if _, isExit := errors.AsType[*exec.ExitError](err); !isExit {
		return UserManagerProbe{Status: UserManagerError, Reason: "systemctl_exec_error", UnitOwnership: ownership, Err: err}
	}
	if ownership != UnitAbsent {
		return UserManagerProbe{Status: UserManagerError, Reason: "systemctl_failed_with_owned_unit", UnitOwnership: ownership, Err: err}
	}
	privatePresence := inspectRuntimePath(filepath.Join(s.runtimeDir, "systemd", "private"))
	busPresence := inspectRuntimePath(filepath.Join(s.runtimeDir, "bus"))
	st, reason := classifySystemctlStderr(stderr, privatePresence, busPresence)
	return UserManagerProbe{Status: st, Reason: reason, UnitOwnership: UnitAbsent, Err: err}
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

func parseShowProperties(text string) map[string]string {
	state := make(map[string]string)
	for line := range strings.SplitSeq(text, "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			state[key] = value
		}
	}
	return state
}

func inspectRuntimePath(path string) pathPresence {
	if path == "" {
		return pathAbsent
	}
	_, err := os.Lstat(path)
	if err == nil {
		return pathPresent
	}
	if errors.Is(err, os.ErrNotExist) {
		return pathAbsent
	}
	return pathError
}

func inspectDBusSessionAddress(addr string) pathPresence {
	if strings.TrimSpace(addr) == "" {
		return pathAbsent
	}
	sawErr := false
	for entry := range strings.SplitSeq(addr, ";") {
		p := inspectDBusAddressEntry(strings.TrimSpace(entry))
		if p == pathPresent {
			return pathPresent
		}
		if p == pathError {
			sawErr = true
		}
	}
	if sawErr {
		return pathError
	}
	return pathAbsent
}

func inspectDBusAddressEntry(entry string) pathPresence {
	rest, ok := strings.CutPrefix(entry, "unix:")
	if !ok {
		return pathAbsent
	}
	for param := range strings.SplitSeq(rest, ",") {
		key, raw, hasVal := strings.Cut(param, "=")
		if !hasVal || key != "path" || raw == "" {
			continue
		}
		path, err := url.PathUnescape(raw)
		if err != nil || !filepath.IsAbs(path) {
			continue
		}
		info, statErr := os.Stat(path)
		if statErr == nil {
			if info.Mode()&os.ModeSocket != 0 {
				return pathPresent
			}
			continue
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return pathError
		}
	}
	return pathAbsent
}

func classifySystemctlStderr(stderr string, privatePresence, busPresence pathPresence) (UserManagerStatus, string) {
	lines := nonEmptyTrimmedLines(stderr)
	if len(lines) == 0 {
		return UserManagerUnknown, "systemctl_empty_error"
	}
	for _, line := range lines {
		lower := strings.ToLower(line)
		if isDenialLine(lower) {
			return UserManagerError, "systemctl_permission_denied"
		}
		if isConnectionErrorLine(lower) {
			return UserManagerError, "systemctl_connection_error"
		}
	}
	if privatePresence == pathPresent {
		return UserManagerError, "systemd_socket_present"
	}
	if privatePresence == pathError {
		return UserManagerError, reasonRuntimeSocketStatError
	}
	reason := ""
	for _, line := range lines {
		lineReason, st, ok := matchUnavailableLine(line, busPresence)
		if !ok {
			return st, lineReason
		}
		if reason == "" || lineReason == "no_systemd_pid1" {
			reason = lineReason
		}
	}
	return UserManagerUnavailable, reason
}

func nonEmptyTrimmedLines(text string) []string {
	var lines []string
	for raw := range strings.SplitSeq(text, "\n") {
		if line := strings.TrimSpace(raw); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func isDenialLine(lower string) bool {
	return strings.Contains(lower, "permission denied") ||
		strings.Contains(lower, "access denied") ||
		strings.Contains(lower, "operation not permitted") ||
		strings.Contains(lower, "authentication")
}

func isConnectionErrorLine(lower string) bool {
	return strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "connection reset")
}

func matchUnavailableLine(line string, busPresence pathPresence) (string, UserManagerStatus, bool) {
	switch {
	case line == "System has not been booted with systemd as init system (PID 1). Can't operate.":
		return "no_systemd_pid1", UserManagerUnavailable, true
	case line == "Failed to connect to bus: No medium found",
		line == "Failed to connect to bus: No such file or directory",
		line == "Failed to connect to user scope bus via local transport: No such file or directory",
		line == "Failed to connect to user scope bus via local transport: No medium found",
		line == "Failed to connect to bus: $DBUS_SESSION_BUS_ADDRESS and $XDG_RUNTIME_DIR not defined",
		strings.HasPrefix(line, "Failed to connect to bus: $DBUS_SESSION_BUS_ADDRESS and $XDG_RUNTIME_DIR not defined ("):
		return "user_bus_unavailable", UserManagerUnavailable, true
	case line == "Failed to connect to bus: Host is down":
		switch busPresence {
		case pathAbsent:
			return "user_bus_unavailable", UserManagerUnavailable, true
		case pathPresent:
			return "bus_socket_present", UserManagerError, false
		default:
			return reasonRuntimeSocketStatError, UserManagerError, false
		}
	default:
		return "systemctl_unrecognized_error", UserManagerUnknown, false
	}
}
