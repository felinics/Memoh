package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const agentLabel = "ai.memoh.client"

const (
	darwinPathEnv     = "PATH=/usr/bin:/bin"
	darwinLocaleEnv   = "LC_ALL=C"
	agentStateRunning = "running"
)

var (
	errAgent     = errors.New("refusing to manage an unrecognized or modified LaunchAgent")
	errLaunchctl = errors.New("launchctl operation failed; check the current GUI login and daemon status")
)

type launchAgent struct {
	launcher, plist, domain, launchctl string
}

// run manages only the GUI login of the unprivileged account running the client.
// The account, not a caller-supplied HOME, determines the login items directory.
func (cmd Command) run(ctx context.Context, launcher string, stdout io.Writer) error {
	a, err := currentLaunchAgent(launcher)
	if err != nil {
		return err
	}
	return a.execute(ctx, cmd, stdout)
}

func inspectService(ctx context.Context, launcher string) (Snapshot, error) {
	a, err := currentLaunchAgent(launcher)
	if err != nil {
		return Snapshot{State: SnapshotUnknown, Err: err}, err
	}
	return a.inspectSnapshot(ctx)
}

func currentLaunchAgent(launcher string) (launchAgent, error) {
	account, err := user.Current()
	uid := strconv.Itoa(os.Getuid())
	if err != nil ||
		account.Uid != uid || account.HomeDir == "/" || !filepath.IsAbs(account.HomeDir) || filepath.Clean(account.HomeDir) != account.HomeDir {
		return launchAgent{}, errors.New("cannot locate the current user's LaunchAgents directory")
	}
	return launchAgent{
		launcher:  launcher,
		plist:     filepath.Join(account.HomeDir, "Library", "LaunchAgents", agentLabel+".plist"),
		domain:    "gui/" + uid,
		launchctl: "/bin/launchctl",
	}, nil
}

func (a launchAgent) execute(ctx context.Context, cmd Command, stdout io.Writer) error {
	if !validLauncher(a.launcher) {
		return errInvalid
	}
	if cmd.prior.active && cmd.action != preflight && cmd.action != register && cmd.action != unregister {
		return errInvalid
	}
	switch cmd.action {
	case absent:
		return a.checkAbsent(ctx)
	case preflight:
		return a.executePreflight(ctx, cmd)
	case register, start, restart:
		return a.install(ctx, cmd)
	case status, unregister, stop:
		return a.inspect(ctx, cmd.action, cmd.prior, stdout)
	default:
		return errInvalid
	}
}

func (a launchAgent) checkAbsent(ctx context.Context) error {
	p, err := a.read()
	if err != nil {
		return err
	}
	if p.info != nil {
		return errExisting
	}
	_, err = a.state(ctx, p)
	return err
}

func (a launchAgent) executePreflight(ctx context.Context, cmd Command) error {
	r, ok := cmd.validatedForAction(preflight)
	if !ok {
		return errInvalid
	}
	if !a.safePaths(r) {
		return errAgent
	}
	return a.preflight(ctx, cmd.prior)
}

func (a launchAgent) preflight(ctx context.Context, prior snapshotMatch) error {
	if !validPOSIXReplace(prior, a.launcher) {
		return errAgent
	}
	p, err := a.read()
	if err != nil {
		return err
	}
	if p.info != nil {
		if !prior.active || prior.absent || !a.matchesPrior(prior, p) {
			return errExisting
		}
	}
	if _, err = a.state(ctx, p); err != nil {
		return err
	}
	if p.info != nil && !a.unchanged(p) {
		return errAgent
	}
	return nil
}

func (a launchAgent) matchesPrior(prior snapshotMatch, p agentPlist) bool {
	if !validPOSIXPrior(prior, a.launcher) || p.info == nil {
		return false
	}
	raw, err := encodePlist(p.argv)
	if err != nil || raw != prior.definition {
		return false
	}
	id, ok := fileIdentity(p.info)
	return ok && id == prior.fileID
}

func (a launchAgent) inspectSnapshot(ctx context.Context) (Snapshot, error) {
	if !validLauncher(a.launcher) {
		return Snapshot{State: SnapshotUnknown, Err: errInvalid}, errInvalid
	}
	p, err := a.read()
	if err != nil {
		if _, lerr := os.Lstat(a.plist); lerr == nil {
			return Snapshot{State: SnapshotForeign, Err: errAgent}, nil
		}
		return Snapshot{State: SnapshotUnknown, Err: err}, err
	}
	state, err := a.state(ctx, p)
	if errors.Is(err, errAgent) {
		return Snapshot{State: SnapshotForeign, Err: errAgent}, nil
	}
	if err != nil {
		return Snapshot{State: SnapshotUnknown, Err: err}, err
	}
	if p.info == nil {
		return Snapshot{State: SnapshotAbsent}, nil
	}
	if !a.unchanged(p) {
		return Snapshot{State: SnapshotForeign, Err: errAgent}, nil
	}
	raw, err := encodePlist(p.argv)
	fileID, ok := fileIdentity(p.info)
	if err != nil || !ok {
		return Snapshot{State: SnapshotUnknown, Err: errAgent}, errAgent
	}
	return Snapshot{
		State:         SnapshotOwned,
		Running:       state == agentStateRunning,
		Launcher:      a.launcher,
		Server:        p.reg.server,
		WorkspaceID:   p.reg.workspace,
		Workdir:       p.reg.workdir,
		FileRoot:      p.reg.fileRoot,
		StateDir:      p.reg.stateDir,
		LegacyNoFiles: p.reg.fileRoot == "",
		definition:    raw,
		fileID:        fileID,
	}, nil
}

func (a launchAgent) install(ctx context.Context, cmd Command) error {
	r, ok := cmd.validatedForAction(cmd.action)
	if !ok {
		return errInvalid
	}
	if !validPOSIXReplace(cmd.prior, a.launcher) {
		return errAgent
	}
	if !a.safePaths(r) {
		return errors.New("unsafe daemon registration paths")
	}
	p, err := a.prepareInstallPlist(ctx, cmd, r)
	if err != nil {
		return err
	}
	state, err := a.state(ctx, p)
	if err != nil {
		return err
	}
	fresh := p.info == nil
	if fresh {
		if cmd.action != register {
			return errors.New("service is missing; run memoh daemon register")
		}
		if p, err = a.create(r); err != nil {
			return err
		}
	}
	if !a.unchanged(p) || !a.safePaths(r) {
		return errAgent
	}
	return a.start(ctx, p, state, cmd.action, fresh)
}

func (a launchAgent) prepareInstallPlist(ctx context.Context, cmd Command, r registration) (agentPlist, error) {
	p, err := a.read()
	if err != nil {
		return agentPlist{}, err
	}
	if p.info == nil || slices.Equal(p.argv, a.command(r)) {
		return p, nil
	}
	if cmd.action != register || !a.matchesPrior(cmd.prior, p) {
		return agentPlist{}, errors.New("unregister the existing service before changing its settings")
	}
	if err = a.removePrior(ctx, p); err != nil {
		return agentPlist{}, err
	}
	return agentPlist{}, nil
}

func (a launchAgent) removePrior(ctx context.Context, p agentPlist) error {
	state, err := a.state(ctx, p)
	if err != nil {
		return err
	}
	if !a.unchanged(p) {
		return errAgent
	}
	if state != "" {
		if _, err = a.control(ctx, "bootout", a.domain+"/"+agentLabel); err != nil {
			return err
		}
		if state, err = a.state(ctx, p); err != nil || state != "" {
			return errLaunchctl
		}
	}
	return a.remove(p)
}

func (a launchAgent) start(ctx context.Context, p agentPlist, state, action string, fresh bool) error {
	var err error
	switch state {
	case "":
		// RunAtLoad requests the initial start as well as subsequent logins.
		return a.bootstrap(ctx, p, fresh)
	case agentStateRunning:
		if action == restart {
			_, err = a.control(ctx, "kickstart", "-k", a.domain+"/"+agentLabel)
			return err
		}
		return nil
	default:
		// Never kill a running daemon on repeated registration.
		_, err = a.control(ctx, "kickstart", a.domain+"/"+agentLabel)
	}
	return err
}

func (a launchAgent) bootstrap(ctx context.Context, p agentPlist, fresh bool) error {
	_, startErr := a.control(ctx, "bootstrap", a.domain, a.plist)
	state, err := a.state(ctx, p)
	if err != nil {
		return err
	}
	if state == "" {
		// Do not schedule a failed first install for the next login. Never
		// roll back an existing file or an uncertain launchd operation.
		if fresh {
			if err = a.remove(p); err != nil {
				return err
			}
		}
		return errLaunchctl
	}
	return startErr
}

func (a launchAgent) inspect(ctx context.Context, action string, prior snapshotMatch, stdout io.Writer) error {
	p, state, err := a.readVerifiedState(ctx, action, prior)
	if err != nil {
		return err
	}
	if action == status {
		if state != agentStateRunning {
			return errors.New("daemon LaunchAgent is not running")
		}
		_, _ = fmt.Fprintln(stdout, agentLabel+": running")
		return nil
	}
	if p.info == nil {
		return nil
	}
	if state != "" {
		if _, err = a.control(ctx, "bootout", a.domain+"/"+agentLabel); err != nil {
			return err
		}
		if state, err = a.state(ctx, p); err != nil || state != "" {
			return errLaunchctl
		}
	}
	if action == stop {
		return nil
	}
	return a.remove(p)
}

func (a launchAgent) readVerifiedState(ctx context.Context, action string, prior snapshotMatch) (agentPlist, string, error) {
	if action == unregister && prior.active && !validPOSIXPrior(prior, a.launcher) {
		return agentPlist{}, "", errAgent
	}
	p, err := a.read()
	if err != nil {
		return agentPlist{}, "", err
	}
	state, err := a.state(ctx, p)
	if err != nil {
		return agentPlist{}, "", err
	}
	if action == unregister && prior.active && p.info != nil && !a.matchesPrior(prior, p) {
		return agentPlist{}, "", errAgent
	}
	if p.info != nil && !a.unchanged(p) {
		return agentPlist{}, "", errAgent
	}
	return p, state, nil
}

// Only an explicit missing service means unloaded. A missing GUI domain,
// permission failure or cancellation cannot establish that the label is free.
func (a launchAgent) control(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, a.launchctl, args...) //nolint:gosec // G204: fixed /bin/launchctl path, GUI target and plist name; no shell or client options.
	cmd.Env = []string{darwinPathEnv, darwinLocaleEnv}
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && args[0] == "print" && exit.ExitCode() == 113 &&
		strings.Contains(string(out), `Could not find service "`+agentLabel+`"`) {
		return "", os.ErrNotExist
	}
	return "", errLaunchctl
}

// launchctl print is diagnostic text, not a stable API. Fail closed on unknown
// layouts and never echo it: the dump can contain environment variables.
func (a launchAgent) state(ctx context.Context, p agentPlist) (string, error) {
	target := a.domain + "/" + agentLabel
	text, err := a.control(ctx, "print", target)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if p.info == nil || !strings.HasPrefix(text, target+" = {\n") ||
		launchField(text, "path") != a.plist || launchField(text, "program") != a.launcher ||
		strings.Count(text, "\n\targuments = ") != 1 ||
		!strings.Contains(text, "\n\targuments = {\n\t\t"+strings.Join(p.argv, "\n\t\t")+"\n\t}\n") {
		return "", errAgent
	}
	state := launchField(text, "state")
	if state == "" {
		return "", errAgent
	}
	return state, nil
}

func launchField(text, name string) string {
	key := "\n\t" + name + " = "
	if strings.Count(text, key) != 1 {
		return ""
	}
	_, rest, _ := strings.Cut(text, key)
	value, _, _ := strings.Cut(rest, "\n")
	return value
}
