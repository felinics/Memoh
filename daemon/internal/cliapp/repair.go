package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

func (i *installation) resumeInstallation(ctx context.Context, args []string, out, stderr io.Writer) int {
	workdir := ""
	if len(args) > 1 {
		if args[0] != registerCommand || len(args) != 3 || args[1] != "--workdir" || strings.TrimSpace(args[2]) == "" {
			return daemonFailure(stderr, clikit.Usagef("use daemon register [--workdir <project>], start or restart"))
		}
		workdir = args[2]
	}
	if args[0] == registerCommand && i.installMeta == nil {
		autoUpdate := os.Getenv(selfupdate.NoAutoUpdateEnv) != "1"
		discovered, err := discoverInstallationFunc("", i.launcher, autoUpdate)
		if err != nil {
			return daemonFailure(stderr, err)
		}
		if err = i.writeInstallation(discovered); err != nil {
			return daemonFailure(stderr, clikit.Configf("cannot save installation metadata"))
		}
		i.installMeta = &discovered
	}
	if err := i.resume(ctx, args[0], workdir, out); err != nil {
		return daemonFailure(stderr, err)
	}
	return clikit.ExitOK
}

func (i *installation) resume(ctx context.Context, action, workdir string, out io.Writer) error {
	r, ok, err := i.read()
	if err != nil {
		return err
	}
	if !ok || r.Workspace == "" {
		return clikit.Configf("no confirmed local registration; check Workspaces before setup")
	}
	previous := r.Workdir
	if workdir != "" {
		r.Workdir, err = projectDir(workdir)
		if err != nil {
			return err
		}
	}
	plan, err := i.prepare(r)
	if err != nil {
		return err
	}
	if r.Workdir != previous {
		// Never take a running service down implicitly to change its project.
		if err = i.manage(plan, ctx, i.launcher, out); err != nil {
			return clikit.ConfigWithHint(err.Error(), "run memoh daemon unregister before changing the project")
		}
		if err = i.write(r); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(out, "Workspace: %s\nDirectory: %s\n", r.Workspace, r.Workdir)
	return i.activate(ctx, r, plan, action, out)
}

func (i *installation) unpair(ctx context.Context, p pairing) error {
	r, ok, err := i.read()
	if err != nil {
		return err
	}
	if !ok {
		return clikit.Configf("no local registration to remove")
	}
	if r.Connector != p.connector || r.Workspace != p.workspace {
		return clikit.Configf("target does not match the local registration")
	}
	if err = i.manage(service.CheckAbsent(), ctx, i.launcher, io.Discard); err != nil {
		return clikit.ConfigWithHint(err.Error(), "run memoh daemon unregister before unpairing")
	}
	if r.Workspace != "" {
		target, e := vault.NewTarget(r.Connector, r.Workspace)
		if e != nil {
			return vault.ErrInvalid
		}
		if e = target.Remove(ctx); e != nil && !errors.Is(e, vault.ErrNotFound) {
			return clikit.Configf("cannot remove the local credential")
		}
	}
	if !i.valid() || i.root.Remove(registrationFile) != nil {
		return clikit.Configf("cannot remove the local registration")
	}
	return nil
}

func (i *installation) describe(out io.Writer) {
	r, ok, err := i.read()
	if err != nil {
		_, _ = fmt.Fprintln(out, "Cannot verify the saved registration.")
		return
	}
	if !ok {
		return
	}
	if r.Workspace == "" {
		_, _ = fmt.Fprintln(out, "Registration not confirmed; check Workspaces before retrying.")
		return
	}
	_, _ = fmt.Fprintf(out, "Workspace: %s\nConnector: %s\nDirectory: %s\nFile access: %t\n", r.Workspace, r.Connector, r.Workdir, !r.NoFiles)
}
