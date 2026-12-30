package cliapp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

const registrationFile = "registration.json"

// The current user's default login service, not an identity of the physical
// machine. An empty workspace means the exchange could have been committed.
type registration struct {
	Server    string `json:"server"`
	Connector string `json:"connector"`
	Workspace string `json:"workspace_id"`
	Workdir   string `json:"workdir"`
	NoFiles   bool   `json:"no_files"`
}

type installation struct {
	root        *os.Root
	lock        *statelock.Lock
	launcher    string
	installMeta *selfupdate.Installation
	check       func(context.Context) error
	save        func(vault.Target, context.Context, string) error
	load        func(vault.Target, context.Context) (string, error)
	manage      func(service.Command, context.Context, string, io.Writer) error
}

func localInstallation(launcher string) (*installation, error) {
	dir, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(dir) || launcher == "" {
		return nil, clikit.Configf("cannot locate the installed client or user configuration")
	}
	return openInstallation(launcher, filepath.Join(dir, appName, "service"))
}

func openInstallation(launcher, dir string) (*installation, error) {
	if err := ensurePrivateBaseDir(dir); err != nil {
		return nil, err
	}
	if !verifyExclusivePrivateDir(dir) || !disjointFromDirs(dir, filepath.Dir(launcher)) {
		return nil, clikit.Configf("unsafe registration directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, clikit.Configf("cannot open the registration directory")
	}
	lock, err := statelock.AcquireAt(root)
	if err != nil {
		_ = root.Close()
		return nil, clikit.Configf("cannot lock registration; check for another setup or service change")
	}
	local := &installation{root: root, lock: lock, launcher: launcher, check: vault.CheckAvailable, save: vault.Target.Store, load: vault.Target.Load, manage: service.Command.Run}
	if !local.valid() {
		local.close()
		return nil, clikit.Configf("unsafe registration lock")
	}
	return local, nil
}

func (i *installation) valid() bool {
	dir, err := i.root.Stat(".")
	current, pathErr := os.Lstat(i.root.Name())
	lock, lockErr := i.root.Lstat(statelock.FileName)
	return err == nil && pathErr == nil && lockErr == nil && os.SameFile(dir, current) &&
		verifyExclusivePrivateDir(i.root.Name()) && lock.Mode().IsRegular() && i.lock.Matches(lock) &&
		statelock.PrivateToUser(filepath.Join(i.root.Name(), statelock.FileName), lock)
}

func (i *installation) close() {
	_ = i.lock.Release()
	_ = i.root.Close()
}

func (i *installation) read() (registration, bool, error) {
	var r registration
	info, err := i.root.Lstat(registrationFile)
	if errors.Is(err, os.ErrNotExist) {
		return r, false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 16384 || !statelock.PrivateToUser(filepath.Join(i.root.Name(), registrationFile), info) {
		return r, false, clikit.Configf("unsafe local registration; refusing to replace it")
	}
	raw, err := i.root.ReadFile(registrationFile)
	if err != nil || json.Unmarshal(raw, &r, json.RejectUnknownMembers(true)) != nil || !r.valid() {
		return registration{}, false, clikit.Configf("invalid local registration; refusing to replace it")
	}
	return r, true, nil
}

func (r registration) valid() bool {
	server, e := pairingOrigin(r.Server)
	connector, err := pairingOrigin(r.Connector)
	if e != nil || err != nil || r.Server != server || r.Connector != connector || strings.HasPrefix(server, "https://") && !strings.HasPrefix(connector, "https://") || !filepath.IsAbs(r.Workdir) {
		return false
	}
	if r.Workspace == "" {
		return true
	}
	_, err = vault.NewTarget(connector, r.Workspace)
	return err == nil
}

func (i *installation) write(r registration) error {
	data, err := json.Marshal(r)
	if err != nil || !i.valid() || !r.valid() || store.WriteAtomicPrivate(i.root, registrationFile, data) != nil {
		return clikit.Configf("cannot save local registration")
	}
	got, ok, err := i.read()
	if err != nil || !ok || got != r {
		return clikit.Configf("cannot verify local registration")
	}
	return nil
}

func projectDir(raw string) (string, error) {
	if raw == "" {
		raw = "."
	}
	dir, err := filesystem.WorkingDirectory(raw)
	if err != nil || dir == filepath.Dir(dir) || len(dir) > 4096 {
		return "", clikit.Configf("select an accessible project directory with --workdir")
	}
	home, err := os.UserHomeDir()
	info, statErr := os.Stat(dir)
	if err != nil || statErr != nil || !filepath.IsAbs(home) || hasAncestorSameFile(home, info) {
		return "", clikit.Configf("choose a project directory, not the home directory or its parent")
	}
	return dir, nil
}

func (i *installation) prepare(r registration) (service.Command, error) {
	dir, err := projectDir(r.Workdir)
	if err != nil || dir != r.Workdir || !disjointFromDirs(dir, i.root.Name(), filepath.Dir(i.launcher)) {
		return service.Command{}, clikit.Configf("choose a project separate from the installation and private state")
	}
	if !r.NoFiles && filesystem.CheckCredentialBoundary(dir) != nil {
		return service.Command{}, clikit.Configf("choose a project separate from the credential directory")
	}
	return service.Prepare(r.Connector, dir, i.root.Name(), !r.NoFiles)
}

func (i *installation) activate(ctx context.Context, r registration, plan service.Command, action string) error {
	target, err := vault.NewTarget(r.Connector, r.Workspace)
	if err != nil {
		return clikit.Configf("missing workspace identity")
	}
	if _, err = i.load(target, ctx); err != nil {
		return clikit.Configf("cannot load the saved credential; check the local store and server registration before pairing again")
	}
	cmd, err := plan.Bind(r.Workspace, action)
	if err != nil {
		return err
	}
	if !i.valid() {
		return clikit.Configf("registration changed during setup")
	}
	if err = i.manage(cmd, ctx, i.launcher, io.Discard); err != nil {
		return clikit.ConfigWithHint(err.Error(), "your registration and credentials are saved. Fix the service, then run:\n  "+i.launcherCommand()+" daemon register")
	}
	status, err := service.Parse("status", nil)
	if err != nil {
		return err
	}
	if err = i.manage(status, ctx, i.launcher, io.Discard); err != nil {
		return clikit.ConfigWithHint(err.Error(), "your registration and credentials are saved. Check the service, then retry without a new code:\n  "+
			i.launcherCommand()+" daemon status\n  "+i.launcherCommand()+" daemon register")
	}
	return nil
}
