package service

import (
	"errors"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const (
	preflight     = "preflight"
	absent        = "absent"
	start         = "start"
	stop          = "stop"
	restart       = "restart"
	register      = "register"
	unregister    = "unregister"
	status        = "status"
	serverFlag    = "--server"
	workspaceFlag = "--workspace"
	workdirFlag   = "--workdir"
	stateFlag     = "--state-dir"
	fileRootFlag  = "--file-root"

	SnapshotAbsent  SnapshotState = "absent"
	SnapshotOwned   SnapshotState = "owned"
	SnapshotForeign SnapshotState = "foreign"
	SnapshotUnknown SnapshotState = "unknown"
)

var (
	errExisting    = errors.New("another daemon service is registered; inspect it with memoh daemon status")
	errInvalid     = errors.New("invalid daemon service configuration")
	credentialWord = regexp.MustCompile(`(?i)\b(?:mc_wk|mc_enr|wt)_`)
)

// SnapshotState classifies the verified state of the user's local system service.
type SnapshotState string

// Snapshot describes the verified local system service state and exact binding
// metadata parsed from the installed service definition.
type Snapshot struct {
	State         SnapshotState
	Running       bool
	Launcher      string
	Server        string
	WorkspaceID   string
	Workdir       string
	FileRoot      string
	StateDir      string
	LegacyNoFiles bool
	Err           error

	definition string
	fileID     string
}

type snapshotMatch struct {
	active     bool
	absent     bool
	invalid    bool
	launcher   string
	definition string
	fileID     string
}

// Command is a validated user service operation. It contains no credentials.
type Command struct {
	action string
	registration
	prior snapshotMatch
}

type registration struct {
	server, workspace, workdir, stateDir, fileRoot, xdgStateHome string
}

// Parse validates the CLI request once, before looking up a saved credential.
func Parse(action string, args []string) (Command, error) {
	if !clientcmd.CleanEnvironment() {
		return Command{}, clikit.Configf("service management requires a clean user environment")
	}
	switch action {
	case register:
		if r, ok := parseActiveRegistration(args); ok {
			return Command{action: action, registration: r}, nil
		}
	case unregister, status, stop:
		if len(args) == 0 {
			return Command{action: action}, nil
		}
	}
	return Command{}, errInvalid
}

// Prepare checks settings known before redemption. No registration is created
// until the server assigns a workspace and the client saves its credential.
func Prepare(server, workdir, stateDir string) (Command, error) {
	r := registration{server: server, workdir: workdir, fileRoot: workdir, stateDir: stateDir}
	if !clientcmd.CleanEnvironment() || !normalizeActiveSettings(&r) || !validPath(stateDir) {
		return Command{}, errInvalid
	}
	return Command{action: preflight, registration: r}, nil
}

// Bind creates the exact startup action from a saved registration.
func (cmd Command) Bind(id, action string) (Command, error) {
	if cmd.action != preflight || (action != register && action != start && action != restart) {
		return Command{}, errInvalid
	}
	cmd.action, cmd.workspace = action, id
	cmd.stateDir = filepath.Join(cmd.stateDir, id)
	if action != register && !cmd.prior.invalid {
		cmd.prior = snapshotMatch{}
	}
	if _, ok := cmd.validatedActive(); !ok {
		return Command{}, errInvalid
	}
	return cmd, nil
}

// Replacing marks a preflight/register Command as replacing an exact verified
// prior owned service snapshot, while still rejecting foreign, modified, or
// mismatched services.
func (cmd Command) Replacing(prior Snapshot) Command {
	if cmd.action != preflight && cmd.action != register {
		cmd.prior = snapshotMatch{active: true, invalid: true}
		return cmd
	}
	cmd.prior = priorFromSnapshot(prior)
	return cmd
}

// CheckAbsent requires positive evidence that no installed service is present.
func CheckAbsent() Command { return Command{action: absent} }

// Pairing returns the normalized origin, workspace ID and file root, in that order.
func (cmd Command) Pairing() (string, string, string) {
	return cmd.server, cmd.workspace, cmd.fileRoot
}

// MatchesBinding reports whether an owned snapshot matches the exact expected
// connector, workspace, workdir, canonical state dir, and legacy file-root state.
func (s Snapshot) MatchesBinding(connector, workspaceID, workdir, stateDir string, legacyNoFiles bool) bool {
	if s.State != SnapshotOwned || workspaceID == "" || workdir == "" {
		return false
	}
	origin, err := clikit.ParseWorkspaceOrigin(connector)
	if err != nil {
		return false
	}
	if s.Server != origin || s.WorkspaceID != workspaceID || s.Workdir != workdir || s.StateDir != stateDir {
		return false
	}
	if legacyNoFiles {
		return s.LegacyNoFiles && s.FileRoot == ""
	}
	return !s.LegacyNoFiles && s.FileRoot == workdir
}

// Unregister returns a Command that unregisters only if the currently installed
// service still matches this verified Snapshot.
func (s Snapshot) Unregister() Command {
	if s.State != SnapshotOwned {
		return Command{action: unregister, prior: snapshotMatch{active: true, invalid: true}}
	}
	return Command{action: unregister, prior: priorFromSnapshot(s)}
}

func priorFromSnapshot(s Snapshot) snapshotMatch {
	switch s.State {
	case SnapshotAbsent:
		return snapshotMatch{active: true, absent: true}
	case SnapshotOwned:
		if s.Launcher == "" || s.definition == "" {
			return snapshotMatch{active: true, invalid: true}
		}
		return snapshotMatch{
			active:     true,
			launcher:   s.Launcher,
			definition: s.definition,
			fileID:     s.fileID,
		}
	default:
		return snapshotMatch{active: true, invalid: true}
	}
}

func (m snapshotMatch) validOwned(launcher string) bool {
	return m.active && !m.invalid && !m.absent &&
		m.launcher != "" && m.launcher == launcher && m.definition != ""
}

func (m snapshotMatch) validReplace(launcher string) bool {
	return !m.active || (m.absent && !m.invalid) || m.validOwned(launcher)
}

// CanonicalStateDir returns the canonical per-workspace daemon state directory
// under the user's configuration directory after validating workspaceID.
func CanonicalStateDir(workspaceID string) (string, error) {
	prefix, _, err := typeid.ParseAny(workspaceID)
	if err != nil || prefix != "wks" {
		return "", errInvalid
	}
	base, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(base) {
		return "", errInvalid
	}
	serviceDir := filepath.Join(base, "memohd", "service")
	stateDir := filepath.Join(serviceDir, workspaceID)
	if !validPath(serviceDir) || !validPath(stateDir) {
		return "", errInvalid
	}
	return stateDir, nil
}

// Only these settings can appear in the startup command. No profile, environment
// expansion, positional arguments or outside helpers.
func parseRegistrationFlags(args []string) (registration, bool) {
	var r registration
	fields := map[string]*string{
		serverFlag: &r.server, workspaceFlag: &r.workspace, workdirFlag: &r.workdir,
		stateFlag: &r.stateDir, fileRootFlag: &r.fileRoot,
	}
	for len(args) != 0 {
		key, value, inline := strings.Cut(args[0], "=")
		args = args[1:]
		if !inline {
			if len(args) == 0 {
				return registration{}, false
			}
			value, args = args[0], args[1:]
		}
		dst := fields[key]
		if dst == nil || *dst != "" || value == "" || credentialWord.MatchString(value) {
			return registration{}, false
		}
		*dst = value
	}
	return r, true
}

func parseActiveRegistration(args []string) (registration, bool) {
	r, ok := parseRegistrationFlags(args)
	if !ok {
		return registration{}, false
	}
	return r.validatedActive()
}

// parseInstalledRegistration recognizes historically valid persisted service
// definitions for read-only inspection, stop, and unregister without filling
// in missing file roots.
func parseInstalledRegistration(args []string) (registration, bool) {
	r, ok := parseRegistrationFlags(args)
	if !ok {
		return registration{}, false
	}
	return r.validatedInstalled()
}

func (r registration) activeFileRoot() bool {
	return r.fileRoot != "" && r.fileRoot == r.workdir
}

func (r registration) validatedInstalled() (registration, bool) {
	if !normalizeSettings(&r) {
		return registration{}, false
	}
	prefix, _, err := typeid.ParseAny(r.workspace)
	return r, err == nil && prefix == "wks"
}

func (r registration) validatedActive() (registration, bool) {
	r, ok := r.validatedInstalled()
	return r, ok && r.activeFileRoot()
}

func (r registration) validatedForAction(action string) (registration, bool) {
	switch action {
	case preflight:
		if !normalizeActiveSettings(&r) {
			return registration{}, false
		}
		return r, true
	case register, start, restart:
		return r.validatedActive()
	default:
		return registration{}, false
	}
}

// LocalOrigin only allows cleartext for development on this host. The HTTP
// transport independently verifies the address actually dialed.
func LocalOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	addr, _ := netip.ParseAddr(u.Hostname())
	return u.Hostname() == "localhost" || addr.IsLoopback()
}

func normalizeActiveSettings(r *registration) bool {
	return normalizeSettings(r) && r.activeFileRoot()
}

func normalizeSettings(r *registration) bool {
	origin, err := clikit.ParseWorkspaceOrigin(r.server)
	if err != nil || (!strings.HasPrefix(origin, "https://") && !LocalOrigin(origin)) {
		return false
	}
	r.server = origin
	return validPath(r.workdir) &&
		(r.fileRoot == "" || validPath(r.fileRoot)) && (r.stateDir == "" || validPath(r.stateDir))
}

// Use the same order for every manager, including ownership checks on readback.
func (r registration) flags() []string {
	args := []string{serverFlag, r.server, workspaceFlag, r.workspace, workdirFlag, r.workdir}
	if r.fileRoot != "" {
		args = append(args, fileRootFlag, r.fileRoot)
	}
	if r.stateDir != "" {
		args = append(args, stateFlag, r.stateDir)
	}
	return args
}
