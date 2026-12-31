package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

func (i *installation) resumeInstallation(ctx context.Context, args []string, out, stderr io.Writer) int {
	workdir := ""
	if len(args) > 1 {
		if args[0] != registerCommand || len(args) != 3 || args[1] != "--workdir" || strings.TrimSpace(args[2]) == "" {
			return daemonFailure(stderr, clikit.Usagef("use daemon register [--workdir <project>], start or restart"))
		}
		workdir = args[2]
	}
	r, previous, plan, err := i.preflightResume(ctx, workdir, out)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	if args[0] == registerCommand && i.installMeta == nil {
		if err = i.ensureRegisterMetadata(ctx, r.Workdir == previous); err != nil {
			return daemonFailure(stderr, err)
		}
	}
	if err = i.commitResume(ctx, args[0], r, previous, plan, out); err != nil {
		return daemonFailure(stderr, err)
	}
	return clikit.ExitOK
}

func (i *installation) ensureRegisterMetadata(ctx context.Context, sameWorkdir bool) error {
	if sameWorkdir {
		if err := i.checkServiceOwnership(ctx); err != nil {
			return err
		}
	}
	autoUpdate := os.Getenv(selfupdate.NoAutoUpdateEnv) != "1"
	discovered, err := discoverInstallationFunc("", i.launcher, autoUpdate)
	if err != nil {
		return err
	}
	if err = i.writeInstallation(discovered); err != nil {
		return clikit.Configf("cannot save installation metadata")
	}
	i.installMeta = &discovered
	return nil
}

func (i *installation) checkServiceOwnership(ctx context.Context) error {
	absentErr := i.manage(service.CheckAbsent(), ctx, i.launcher, io.Discard)
	if absentErr == nil {
		return nil
	}
	if !isServiceExistsError(absentErr) {
		return i.foreignServiceError(absentErr)
	}
	statusCmd, err := service.Parse("status", nil)
	if err != nil {
		return err
	}
	statusErr := i.manage(statusCmd, ctx, i.launcher, io.Discard)
	if statusErr == nil || isOwnedStoppedStatusError(statusErr) {
		return nil
	}
	return i.foreignServiceError(statusErr)
}

func (i *installation) foreignServiceError(err error) error {
	const (
		untouched = "The existing installation metadata and registration were not changed. "
		msg       = "the existing background service belongs to another installation or could not be verified"
	)
	if isServiceManagerError(err) {
		return clikit.ConfigWithHint(
			err.Error(),
			untouched+"Check the background service manager and try again:\n  "+i.launcherCommand()+" daemon register",
		)
	}
	oldInst, ok, loadErr := selfupdate.Load(i.root)
	if loadErr == nil && ok && oldInst.Native != "" && oldInst.Native != i.launcher &&
		filepath.IsAbs(oldInst.Native) && displayValue(oldInst.Native) == oldInst.Native {
		return clikit.ConfigWithHint(
			msg,
			fmt.Sprintf(
				untouched+"Unregister the service from the original installation, then run this installation again:\n  %s daemon unregister\n  %s daemon register",
				(&installation{launcher: oldInst.Native}).launcherCommand(),
				i.launcherCommand(),
			),
		)
	}
	return clikit.ConfigWithHint(
		msg,
		untouched+"Unregister the service from the original installation, then run:\n  "+i.launcherCommand()+" daemon register",
	)
}

func isServiceExistsError(err error) bool {
	return err != nil && err.Error() == "another daemon service is registered; inspect it with memoh daemon status"
}

func isOwnedStoppedStatusError(err error) bool {
	if err == nil {
		return false
	}
	switch err.Error() {
	case "daemon service is not active",
		"daemon LaunchAgent is not running",
		"the Memoh task is not running":
		return true
	default:
		return false
	}
}

func isServiceManagerError(err error) bool {
	if err == nil {
		return false
	}
	switch err.Error() {
	case "systemd user manager operation failed",
		"launchctl operation failed; check the current GUI login and daemon status",
		"cannot manage the current user's Memoh logon task; check Task Scheduler":
		return true
	default:
		return false
	}
}

func (i *installation) resume(ctx context.Context, action, workdir string, out io.Writer) error {
	r, previous, plan, err := i.preflightResume(ctx, workdir, out)
	if err != nil {
		return err
	}
	return i.commitResume(ctx, action, r, previous, plan, out)
}

func (i *installation) preflightResume(ctx context.Context, workdir string, out io.Writer) (registration, string, service.Command, error) {
	r, ok, err := i.read()
	if err != nil {
		return registration{}, "", service.Command{}, err
	}
	if ok && r.legacyNoFilesDisabled {
		return registration{}, "", service.Command{}, i.legacyNoFilesError(r)
	}
	if !ok || r.Workspace == "" {
		return registration{}, "", service.Command{}, clikit.Configf("no confirmed local registration; check Workspaces before setup")
	}
	previous := r.Workdir
	if workdir != "" {
		r.Workdir, err = projectDir(workdir)
		if err != nil {
			return registration{}, "", service.Command{}, err
		}
	}
	plan, err := i.prepare(r)
	if err != nil {
		return registration{}, "", service.Command{}, err
	}
	if r.Workdir != previous {
		// Never take a running service down implicitly to change its project.
		if err = i.manage(plan, ctx, i.launcher, out); err != nil {
			return registration{}, "", service.Command{}, clikit.ConfigWithHint(err.Error(), "run memoh daemon unregister before changing the project")
		}
	}
	return r, previous, plan, nil
}

func (i *installation) commitResume(ctx context.Context, action string, r registration, previous string, plan service.Command, out io.Writer) error {
	if r.Workdir != previous {
		if err := i.write(r); err != nil {
			return err
		}
	}
	r.printDetails(out)
	if err := i.activate(ctx, r, plan, action); err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "✓ Memoh is running in the background")
	return nil
}

func (i *installation) unpair(ctx context.Context, p pairing) error {
	if p.pending {
		if pending, hasPending, pErr := i.readPendingEnrollment(); pErr == nil && hasPending {
			if pending.ConnectorOrigin != p.connector {
				return clikit.Configf("target does not match the pending enrollment")
			}
			return i.removePendingEnrollment()
		}
	}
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
	releaseW, err := i.prepareUnpair(ctx, r)
	if err != nil {
		return err
	}
	defer func() { _ = releaseW() }()
	if r.Workspace != "" {
		if e := i.purgeLegacyCredential(ctx, r.Connector, r.Workspace); e != nil {
			return clikit.Configf("cannot remove legacy local credential")
		}
		// Clear only the matching local link binding reference; preserve the
		// user's root session and never delete project files or directories.
		if clearErr := clearOwnerLinkBindingForWorkspace(i.root.Name(), r.Workspace); clearErr != nil {
			return clikit.Configf("cannot clear local workspace link binding")
		}
	}
	if !i.valid() || i.root.Remove(registrationFile) != nil {
		return clikit.Configf("cannot remove the local registration")
	}
	removePendingBindingMigrationInRoot(i.root)
	return nil
}

func clearOwnerLinkBindingForWorkspace(serviceDir, workspaceID string) error {
	if strings.TrimSpace(serviceDir) == "" || strings.TrimSpace(workspaceID) == "" {
		return nil
	}
	if _, err := os.Lstat(ownerauth.StateFilePath(serviceDir)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	lock, err := ownerauth.AcquireOwnerInstanceLock(serviceDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	svc, err := ownerauth.NewService(ownerauth.Config{
		ServiceDir: serviceDir,
		Remote:     newNativeSessionRemoteClient(),
	})
	if err != nil {
		return err
	}
	defer func() { _ = svc.Close() }()
	_, clearErr := svc.ClearLinkBindingIfMatch(workspaceID, "")
	if clearErr != nil &&
		!errors.Is(clearErr, owneripc.ErrSignedOut) &&
		!errors.Is(clearErr, owneripc.ErrExpired) &&
		!errors.Is(clearErr, owneripc.ErrRevoked) {
		return clearErr
	}
	return nil
}

func (i *installation) prepareUnpair(ctx context.Context, r registration) (func() error, error) {
	if i.hosting.nonSystemd {
		return i.verifyLinuxUnpairReady(ctx, r)
	}
	if err := checkNoActiveUpdate(i.root); err != nil {
		return nil, err
	}
	if err := i.manage(service.CheckAbsent(), ctx, i.launcher, io.Discard); err != nil {
		return nil, clikit.ConfigWithHint(err.Error(), "run memoh daemon unregister before unpairing")
	}
	return i.acquireWorkspaceLockForUnpair(r)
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
		if r.legacyNoFilesDisabled {
			_, _ = fmt.Fprintln(out, i.legacyNoFilesSummary())
			return
		}
		_, _ = fmt.Fprintln(out, "Registration not confirmed; check Workspaces before retrying.")
		return
	}
	r.printDetails(out)
	if r.legacyNoFilesDisabled {
		_, _ = fmt.Fprintln(out, i.legacyNoFilesSummary())
	}
}
