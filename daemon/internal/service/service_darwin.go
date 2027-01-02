package service

import (
	"cmp"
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
	"time"
)

const agentLabel = "ai.memoh.client"

const (
	darwinPathEnv            = "PATH=/usr/bin:/bin"
	darwinLocaleEnv          = "LC_ALL=C"
	agentStateRunning        = "running"
	darwinControlTimeout     = 10 * time.Second
	darwinKickstartTimeout   = 20 * time.Second
	darwinBootoutWaitTimeout = 10 * time.Second
	darwinStartWaitTimeout   = 20 * time.Second
	darwinBootoutPollInitial = 25 * time.Millisecond
	darwinBootoutPollMax     = 200 * time.Millisecond
)

const (
	instanceStillOld instanceObservation = iota
	instanceConfirmedNew
	instanceUnidentified
)

var (
	errAgent      = errors.New("refusing to manage an unrecognized or modified LaunchAgent")
	errLaunchctl  = errors.New("launchctl operation failed; check the current GUI login and daemon status")
	errNotRunning = errors.New("daemon LaunchAgent is not running")
)

type launchAgent struct {
	launcher, plist, domain, launchctl                             string
	controlTimeout, kickstartTimeout, bootoutTimeout, startTimeout time.Duration
	bootoutPollInitial, bootoutPollMax                             time.Duration
}

type launchState struct {
	state string
	pid   string
	runs  string
}

type instanceObservation int

func (a launchAgent) cmdControlTimeout() time.Duration {
	return cmp.Or(a.controlTimeout, darwinControlTimeout)
}

func (a launchAgent) kickstartControlTimeout() time.Duration {
	return cmp.Or(a.kickstartTimeout, darwinKickstartTimeout)
}

func (a launchAgent) bootoutWaitTimeout() time.Duration {
	return cmp.Or(a.bootoutTimeout, darwinBootoutWaitTimeout)
}

func (a launchAgent) startWaitTimeout() time.Duration {
	return cmp.Or(a.startTimeout, darwinStartWaitTimeout)
}

func (a launchAgent) bootoutInitialPoll() time.Duration {
	return cmp.Or(a.bootoutPollInitial, darwinBootoutPollInitial)
}

func (a launchAgent) bootoutMaxPoll() time.Duration {
	return cmp.Or(a.bootoutPollMax, darwinBootoutPollMax)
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
	cur, err := a.printState(ctx, p)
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
	return a.start(ctx, p, cur, cmd.action, fresh)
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
	if err = a.verifyUnchanged(ctx, p); err != nil {
		return err
	}
	if state != "" {
		if err = a.bootoutAndWait(ctx, p); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return a.remove(ctx, p)
}

func (a launchAgent) start(ctx context.Context, p agentPlist, cur launchState, action string, fresh bool) error {
	var err error
	switch cur.state {
	case "":
		// RunAtLoad requests the initial start as well as subsequent logins.
		return a.bootstrap(ctx, p, fresh)
	case agentStateRunning:
		if action == restart {
			if _, err = a.controlWithTimeout(ctx, a.kickstartControlTimeout(), "kickstart", "-k", a.domain+"/"+agentLabel); err != nil {
				return err
			}
			return a.waitForRunning(ctx, p, cur)
		}
		return nil
	default:
		// Never kill a running daemon on repeated registration.
		if _, err = a.controlWithTimeout(ctx, a.kickstartControlTimeout(), "kickstart", a.domain+"/"+agentLabel); err != nil {
			return err
		}
		return a.waitForRunning(ctx, p, launchState{})
	}
}

func (a launchAgent) bootstrap(ctx context.Context, p agentPlist, fresh bool) error {
	_, startErr := a.control(ctx, "bootstrap", a.domain, a.plist)
	waitCtx, cancel := context.WithTimeout(ctx, a.startWaitTimeout())
	defer cancel()
	cur, err := a.printState(waitCtx, p)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, errAgent) || startErr != nil {
			return err
		}
		// Transient print error after a successful bootstrap shares the same
		// bounded startup wait budget.
		return a.waitForRunningWithContext(ctx, waitCtx, p, launchState{})
	}
	if cur.state == "" {
		// Do not schedule a failed first install for the next login. Never
		// roll back an existing file or an uncertain launchd operation.
		if fresh {
			if err = a.remove(ctx, p); err != nil {
				return err
			}
		}
		return errLaunchctl
	}
	if startErr != nil {
		return startErr
	}
	if cur.state == agentStateRunning {
		return a.verifyRunningWithinBudget(ctx, waitCtx, p)
	}
	// The service was loaded into launchd; do not delete the plist if it later
	// fails to reach running or is unloaded externally.
	return a.waitForRunningWithContext(ctx, waitCtx, p, launchState{})
}

func (a launchAgent) inspect(ctx context.Context, action string, prior snapshotMatch, stdout io.Writer) error {
	p, state, err := a.readVerifiedState(ctx, action, prior)
	if err != nil {
		return err
	}
	if action == status {
		if state != agentStateRunning {
			return errNotRunning
		}
		_, _ = fmt.Fprintln(stdout, agentLabel+": running")
		return nil
	}
	if p.info == nil {
		return nil
	}
	if state != "" {
		if err = a.bootoutAndWait(ctx, p); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if action == stop {
		return nil
	}
	return a.remove(ctx, p)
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
	if p.info != nil {
		if err = a.verifyUnchanged(ctx, p); err != nil {
			return agentPlist{}, "", err
		}
	}
	return p, state, nil
}

// Bootout is asynchronous. Even a failed request can race with removal.
// Only retry observations, never the request against a possibly reused label.
func (a launchAgent) bootoutAndWait(ctx context.Context, p agentPlist) error {
	waitCtx, cancel := context.WithTimeout(ctx, a.bootoutWaitTimeout())
	defer cancel()
	_, _ = a.control(waitCtx, "bootout", a.domain+"/"+agentLabel)
	poll := a.bootoutInitialPoll()
	for waitCtx.Err() == nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := a.verifyUnchanged(ctx, p); err != nil {
			return err
		}
		state, stateErr := a.state(waitCtx, p)
		if err := ctx.Err(); err != nil {
			return err
		}
		if errors.Is(stateErr, errAgent) {
			return errAgent
		}
		if stateErr == nil && state == "" {
			return a.verifyUnchanged(ctx, p)
		}
		select {
		case <-waitCtx.Done():
		case <-time.After(poll):
			poll = min(poll*2, a.bootoutMaxPoll())
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errLaunchctl
}

// Kickstart and bootstrap hand off process launch to launchd asynchronously;
// launchctl print may briefly report transient states such as "spawn scheduled"
// or "not running" before the new process enters "running". Poll observations
// only (never re-issue kickstart/bootstrap), verifying plist and label ownership
// on every step, and fail closed if the service unloads or never reaches running.
// prior is non-empty for restart ("kickstart -k") when launchctl print reported
// the pre-restart pid/runs, preventing a transient read of the still-exiting
// previous process from being mistaken for the restarted instance.
func (a launchAgent) waitForRunning(ctx context.Context, p agentPlist, prior launchState) error {
	waitCtx, cancel := context.WithTimeout(ctx, a.startWaitTimeout())
	defer cancel()
	return a.waitForRunningWithContext(ctx, waitCtx, p, prior)
}

func (a launchAgent) waitForRunningWithContext(ctx, waitCtx context.Context, p agentPlist, prior launchState) error {
	poll := a.bootoutInitialPoll()
	sawTransition := false
	unidentifiedRunning := false
	for waitCtx.Err() == nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := a.verifyRunningWithinBudget(ctx, waitCtx, p); err != nil {
			return err
		}
		done, err := a.pollRunningOnce(ctx, waitCtx, p, prior, &sawTransition, &unidentifiedRunning)
		if done || err != nil {
			return err
		}
		select {
		case <-waitCtx.Done():
		case <-time.After(poll):
			poll = min(poll*2, a.bootoutMaxPoll())
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return errNotRunning
}

func (a launchAgent) pollRunningOnce(
	ctx, waitCtx context.Context,
	p agentPlist,
	prior launchState,
	sawTransition, unidentifiedRunning *bool,
) (bool, error) {
	cur, stateErr := a.printState(waitCtx, p)
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if errors.Is(stateErr, errAgent) {
		return true, errAgent
	}
	if stateErr == nil {
		if cur.state == "" {
			return true, errNotRunning
		}
		if cur.state != agentStateRunning {
			*sawTransition = true
			*unidentifiedRunning = false
			return false, nil
		}
		switch classifyRestartedInstance(prior, cur, *sawTransition) {
		case instanceConfirmedNew:
			return true, a.verifyRunningWithinBudget(ctx, waitCtx, p)
		case instanceUnidentified:
			// Neither pid nor runs was available before restart; require one
			// subsequent running observation after a poll interval to catch an
			// immediate teardown transition.
			if *unidentifiedRunning {
				return true, a.verifyRunningWithinBudget(ctx, waitCtx, p)
			}
			*unidentifiedRunning = true
		default:
			*unidentifiedRunning = false
		}
	}
	return false, nil
}

func (a launchAgent) verifyRunningWithinBudget(ctx, waitCtx context.Context, p agentPlist) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if waitCtx.Err() != nil {
		return errNotRunning
	}
	if err := a.verifyUnchanged(waitCtx, p); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return errNotRunning
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if waitCtx.Err() != nil {
		return errNotRunning
	}
	return nil
}

func classifyRestartedInstance(prior, cur launchState, sawTransition bool) instanceObservation {
	if prior.state == "" || sawTransition {
		return instanceConfirmedNew
	}
	if prior.runs != "" && cur.runs != "" {
		if cur.runs != prior.runs {
			return instanceConfirmedNew
		}
		return instanceStillOld
	}
	if prior.pid != "" && cur.pid != "" {
		if cur.pid != prior.pid {
			return instanceConfirmedNew
		}
		return instanceStillOld
	}
	if prior.runs != "" || prior.pid != "" {
		return instanceStillOld
	}
	return instanceUnidentified
}

// Only an explicit missing service means unloaded. A missing GUI domain,
// permission failure or cancellation cannot establish that the label is free.
func (a launchAgent) control(ctx context.Context, args ...string) (string, error) {
	return a.controlWithTimeout(ctx, a.cmdControlTimeout(), args...)
}

func (a launchAgent) controlWithTimeout(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, a.launchctl, args...) //nolint:gosec // G204: fixed /bin/launchctl path, GUI target and plist name; no shell or client options.
	cmd.Env = []string{darwinPathEnv, darwinLocaleEnv}
	out, err := cmd.CombinedOutput()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	if cmdCtx.Err() != nil {
		return "", errLaunchctl
	}
	if err == nil {
		return string(out), nil
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && args[0] == "print" && exit.ExitCode() == 113 &&
		a.missingService(string(out)) {
		return "", os.ErrNotExist
	}
	return "", errLaunchctl
}

func (a launchAgent) missingService(text string) bool {
	const missing = `Could not find service "` + agentLabel + `"`
	line := strings.TrimPrefix(strings.TrimSpace(text), "Bad request.\n")
	return line == missing || line == missing+" in domain for user gui: "+strings.TrimPrefix(a.domain, "gui/")
}

// launchctl print is diagnostic text, not a stable API. Fail closed on unknown
// layouts and never echo it: the dump can contain environment variables.
func (a launchAgent) state(ctx context.Context, p agentPlist) (string, error) {
	cur, err := a.printState(ctx, p)
	if err != nil {
		return "", err
	}
	return cur.state, nil
}

func (a launchAgent) printState(ctx context.Context, p agentPlist) (launchState, error) {
	target := a.domain + "/" + agentLabel
	text, err := a.control(ctx, "print", target)
	if errors.Is(err, os.ErrNotExist) {
		return launchState{}, nil
	}
	if err != nil {
		return launchState{}, err
	}
	if p.info == nil || !strings.HasPrefix(text, target+" = {\n") ||
		launchField(text, "path") != a.plist || launchField(text, "program") != a.launcher ||
		strings.Count(text, "\n\targuments = ") != 1 ||
		!strings.Contains(text, "\n\targuments = {\n\t\t"+strings.Join(p.argv, "\n\t\t")+"\n\t}\n") {
		return launchState{}, errAgent
	}
	state := launchField(text, "state")
	if state == "" {
		return launchState{}, errAgent
	}
	return launchState{
		state: state,
		pid:   launchField(text, "pid"),
		runs:  launchField(text, "runs"),
	}, nil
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
