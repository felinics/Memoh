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
	darwinPathEnv   = "PATH=/usr/bin:/bin"
	darwinLocaleEnv = "LC_ALL=C"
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
	account, err := user.Current()
	uid := strconv.Itoa(os.Getuid())
	if err != nil ||
		account.Uid != uid || account.HomeDir == "/" || !filepath.IsAbs(account.HomeDir) || filepath.Clean(account.HomeDir) != account.HomeDir {
		return errors.New("cannot locate the current user's LaunchAgents directory")
	}
	a := launchAgent{
		launcher:  launcher,
		plist:     filepath.Join(account.HomeDir, "Library", "LaunchAgents", agentLabel+".plist"),
		domain:    "gui/" + uid,
		launchctl: "/bin/launchctl",
	}
	return a.execute(ctx, cmd, stdout)
}

func (a launchAgent) execute(ctx context.Context, cmd Command, stdout io.Writer) error {
	if !validLauncher(a.launcher) {
		return errInvalid
	}
	switch cmd.action {
	case preflight, absent:
		if cmd.action == preflight {
			r, ok := cmd.validatedForAction(preflight)
			if !ok {
				return errInvalid
			}
			if !a.safePaths(r) {
				return errAgent
			}
		}
		p, err := a.read()
		if err != nil {
			return err
		}
		if p.info != nil {
			return errExisting
		}
		_, err = a.state(ctx, p)
		return err
	case register, start, restart:
		return a.install(ctx, cmd)
	case status, unregister, stop:
		return a.inspect(ctx, cmd.action, stdout)
	default:
		return errInvalid
	}
}

func (a launchAgent) install(ctx context.Context, cmd Command) error {
	r, ok := cmd.validatedForAction(cmd.action)
	if !ok {
		return errInvalid
	}
	if !a.safePaths(r) {
		return errors.New("unsafe daemon registration paths")
	}
	p, err := a.read()
	if err != nil {
		return err
	}
	argv := a.command(r)
	if p.info != nil && !slices.Equal(p.argv, argv) {
		return errors.New("unregister the existing service before changing its settings")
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

func (a launchAgent) start(ctx context.Context, p agentPlist, state, action string, fresh bool) error {
	var err error
	switch state {
	case "":
		// RunAtLoad requests the initial start as well as subsequent logins.
		return a.bootstrap(ctx, p, fresh)
	case "running":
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

func (a launchAgent) inspect(ctx context.Context, action string, stdout io.Writer) error {
	p, err := a.read()
	if err != nil {
		return err
	}
	state, err := a.state(ctx, p)
	if err != nil {
		return err
	}
	if p.info != nil && !a.unchanged(p) {
		return errAgent
	}
	if action == status {
		if state != "running" {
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
