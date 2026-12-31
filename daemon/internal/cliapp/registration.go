package cliapp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/internal/selfupdate"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

const (
	registrationFile = "registration.json"
	windowsOS        = "windows"
	darwinOS         = "darwin"
)

var (
	defaultServiceManage  = service.Command.Run
	defaultServiceInspect = service.Inspect
)

// The current user's default login service, not an identity of the physical
// machine. An empty workspace means the exchange could have been committed.
type registration struct {
	Server                string `json:"server"`
	Connector             string `json:"connector"`
	Workspace             string `json:"workspace_id"`
	Workdir               string `json:"workdir"`
	legacyNoFilesDisabled bool
}

type registrationRecord struct {
	Server    string           `json:"server"`
	Connector string           `json:"connector"`
	Workspace string           `json:"workspace_id"`
	Workdir   string           `json:"workdir"`
	NoFiles   strictLegacyBool `json:"no_files"`
}

type strictLegacyBool struct {
	present bool
	value   bool
}

type installation struct {
	root                        *os.Root
	lock                        *statelock.Lock
	closeOnce                   sync.Once
	launcher                    string
	installMeta                 *selfupdate.Installation
	check                       func(context.Context) error
	save                        func(vault.Target, context.Context, string) error
	load                        func(vault.Target, context.Context) (string, error)
	manage                      func(service.Command, context.Context, string, io.Writer) error
	confirm                     func(context.Context, replacementSummary) error
	inspectVault                func(context.Context) (vault.Inventory, error)
	inspectService              func(context.Context, string) (service.Snapshot, error)
	removeCredentialIfUnchanged func(context.Context, vault.Target, vault.Version) error
	foregroundOnFirstOnline     func()
	hosting                     hostingOps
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
	local := &installation{
		root:                        root,
		lock:                        lock,
		launcher:                    launcher,
		check:                       vault.CheckAvailable,
		save:                        vault.Target.Store,
		load:                        vault.Target.Load,
		manage:                      defaultServiceManage,
		confirm:                     confirmReplacement,
		inspectVault:                vault.Inspect,
		inspectService:              defaultServiceInspect,
		removeCredentialIfUnchanged: removeVaultCredentialIfUnchanged,
		hosting:                     defaultHostingOps(),
	}
	if !local.valid() {
		local.close()
		return nil, clikit.Configf("unsafe registration lock")
	}
	return local, nil
}

func removeVaultCredentialIfUnchanged(ctx context.Context, target vault.Target, expected vault.Version) error {
	return target.RemoveIfUnchanged(ctx, expected)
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
	if i == nil {
		return
	}
	i.closeOnce.Do(func() {
		if i.lock != nil {
			_ = i.lock.Release()
		}
		if i.root != nil {
			_ = i.root.Close()
		}
	})
}

func (b *strictLegacyBool) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if b.present {
		return errors.New("duplicate no_files field")
	}
	switch dec.PeekKind() {
	case 't', 'f':
		tok, err := dec.ReadToken()
		if err != nil {
			return err
		}
		b.present = true
		b.value = tok.Bool()
		return nil
	default:
		return errors.New("no_files must be a boolean")
	}
}

func decodeRegistration(raw []byte) (registration, error) {
	var rec registrationRecord
	if err := json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)); err != nil {
		return registration{}, err
	}
	r := registration{
		Server:                rec.Server,
		Connector:             rec.Connector,
		Workspace:             rec.Workspace,
		Workdir:               rec.Workdir,
		legacyNoFilesDisabled: rec.NoFiles.present && rec.NoFiles.value,
	}
	if !r.valid() {
		return registration{}, errors.New("invalid registration")
	}
	return r, nil
}

func (i *installation) read() (registration, bool, error) {
	if i == nil || i.root == nil {
		return registration{}, false, nil
	}
	return readRegistrationFromRoot(i.root)
}

func readRegistrationFromRoot(root *os.Root) (registration, bool, error) {
	info, err := root.Lstat(registrationFile)
	if errors.Is(err, os.ErrNotExist) {
		return registration{}, false, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 16384 || !statelock.PrivateToUser(filepath.Join(root.Name(), registrationFile), info) {
		return registration{}, false, clikit.Configf("unsafe local registration; refusing to replace it")
	}
	raw, err := root.ReadFile(registrationFile)
	if err != nil {
		return registration{}, false, clikit.Configf("invalid local registration; refusing to replace it")
	}
	r, err := decodeRegistration(raw)
	if err != nil {
		return registration{}, false, clikit.Configf("invalid local registration; refusing to replace it")
	}
	return r, true, nil
}

func isExclusiveRegistrationDir(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !verifyExclusivePrivateDir(dir) {
		return false, clikit.Configf("unsafe registration directory")
	}
	return true, nil
}

// readSavedRegistration reads registration.json without mutating directories
// or acquiring the exclusive setup lock held while a service starts.
func readSavedRegistration(dir string) (registration, bool, error) {
	if !filepath.IsAbs(dir) {
		return registration{}, false, clikit.Configf("cannot locate user configuration directory")
	}
	exists, err := isExclusiveRegistrationDir(dir)
	if err != nil || !exists {
		return registration{}, false, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return registration{}, false, nil
		}
		return registration{}, false, clikit.Configf("cannot open the registration directory")
	}
	defer func() { _ = root.Close() }()
	opened, err := root.Stat(".")
	current, pathErr := os.Lstat(dir)
	if err != nil || pathErr != nil || !os.SameFile(opened, current) || current.Mode()&os.ModeSymlink != 0 || !verifyExclusivePrivateDir(dir) {
		return registration{}, false, clikit.Configf("unsafe registration directory")
	}
	return readRegistrationFromRoot(root)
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
	if r.legacyNoFilesDisabled {
		return clikit.Configf("cannot save local registration")
	}
	data, err := json.Marshal(r)
	if err != nil || !i.valid() || !r.valid() || store.WriteAtomicPrivateDurable(i.root, registrationFile, data) != nil {
		return clikit.Configf("cannot save local registration")
	}
	got, ok, err := i.read()
	if err != nil || !ok || got != r {
		return clikit.Configf("cannot verify local registration")
	}
	return nil
}

func needsHomeExpansion(raw, goos string) bool {
	return raw == "~" || strings.HasPrefix(raw, "~/") || (goos == windowsOS && strings.HasPrefix(raw, `~\`))
}

func expandHomePrefix(raw, home, goos string) string {
	if raw == "~" {
		return home
	}
	isWin := goos == windowsOS
	rest, ok := strings.CutPrefix(raw, "~/")
	if !ok && isWin {
		rest, ok = strings.CutPrefix(raw, `~\`)
	}
	if !ok {
		return raw
	}
	if rest == "" {
		return home
	}
	sep := "/"
	if isWin {
		sep = `\`
		rest = strings.ReplaceAll(rest, "/", `\`)
	}
	if strings.HasSuffix(home, sep) || (isWin && strings.HasSuffix(home, "/")) {
		return home + rest
	}
	return home + sep + rest
}

func projectDir(raw string) (string, error) {
	if raw == "" {
		raw = "."
	} else if needsHomeExpansion(raw, runtime.GOOS) {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return "", clikit.Configf("select an accessible project directory with --workdir")
		}
		raw = expandHomePrefix(raw, home, runtime.GOOS)
	}
	dir, err := filesystem.WorkingDirectory(raw)
	if err != nil || dir == filepath.Dir(dir) || len(dir) > 4096 {
		return "", clikit.Configf("select an accessible project directory with --workdir")
	}
	if homeErr := checkNotHomeAncestor(dir); homeErr != nil {
		return "", homeErr
	}
	return dir, nil
}

func checkNotHomeAncestor(dir string) error {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return clikit.Configf("select an accessible project directory with --workdir")
	}
	resolvedHome, homeInfo, ok := resolveDirIdentity(home)
	if !ok {
		return clikit.Configf("select an accessible project directory with --workdir")
	}
	dirInfo, statErr := os.Stat(dir)
	if statErr != nil {
		return clikit.Configf("select an accessible project directory with --workdir")
	}
	if os.SameFile(homeInfo, dirInfo) {
		return nil
	}
	homeParent := filepath.Dir(resolvedHome)
	if homeParent != resolvedHome && hasAncestorSameFile(homeParent, dirInfo) {
		return clikit.Configf("choose a working directory that does not contain other user homes")
	}
	return nil
}

func (i *installation) prepare(r registration) (service.Command, error) {
	if r.legacyNoFilesDisabled {
		return service.Command{}, i.legacyNoFilesError(r)
	}
	dir, err := projectDir(r.Workdir)
	if err != nil || dir != r.Workdir || !projectAllowedWithPrivateDirs(dir, i.root.Name(), filepath.Dir(i.launcher)) {
		return service.Command{}, clikit.Configf("the working directory cannot be the installation or private state directory")
	}
	if filesystem.CheckCredentialBoundary(dir) != nil {
		return service.Command{}, clikit.Configf("cannot safely exclude the credential directory from file access")
	}
	if filesystem.CheckPrivateDirBoundary(dir, managedPrivateFileDirs(i.launcher, i.root.Name(), "", "", os.LookupEnv)...) != nil {
		return service.Command{}, clikit.Configf("cannot safely exclude client configuration or service directories from file access")
	}
	return service.Prepare(r.Connector, dir, i.root.Name())
}

func usesCredentialFile() bool {
	return runtime.GOOS == "linux" || runtime.GOOS == darwinOS
}

func credentialUnavailableHint() string {
	if usesCredentialFile() {
		return "Your setup code was not used. Check ownership, permissions and available space in the private credential directory, then try again."
	}
	return "Your setup code was not used. Check your system credential store and try again."
}

func credentialLoadError(err error, launcher string, r *registration, systemFallback error) error {
	if !usesCredentialFile() {
		return systemFallback
	}
	if errors.Is(err, vault.ErrNotFound) {
		hint := "The existing registration was not replaced. Restore the original private credential file and run memoh daemon register. " +
			"If it cannot be restored, revoke the old machine credential in Settings > Workspaces, then unregister the service, unpair that workspace and run setup with a new setup code."
		if launcher != "" && r != nil && r.valid() && r.Workspace != "" &&
			displayValue(r.Connector) == r.Connector && displayValue(r.Workspace) == r.Workspace {
			connector := strings.ReplaceAll(r.Connector, "'", `'\''`)
			hint += fmt.Sprintf("\n  %s daemon unregister\n  %s unpair --server '%s' --workspace %s", launcher, launcher, connector, r.Workspace)
		}
		return clikit.ConfigWithHint("the local machine credential file is missing", hint)
	}
	return clikit.ConfigWithHint(
		"cannot safely read the local machine credential file",
		"Check its ownership, permissions and integrity. The existing registration and credential were not replaced.",
	)
}

func (i *installation) requireCredential(ctx context.Context, r registration) error {
	target, err := vault.NewTarget(r.Connector, r.Workspace)
	if err != nil {
		return clikit.Configf("missing workspace identity")
	}
	if _, err = i.load(target, ctx); err != nil {
		fallback := clikit.Configf("cannot load the saved credential; check the local store and server registration before pairing again")
		return credentialLoadError(err, i.launcherCommand(), &r, fallback)
	}
	return nil
}

func (i *installation) activate(ctx context.Context, r registration, plan service.Command, action string) error {
	if r.legacyNoFilesDisabled {
		return i.legacyNoFilesError(r)
	}
	if err := i.requireCredential(ctx, r); err != nil {
		return err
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

func (i *installation) acquireWorkspaceLockForUnpair(r registration) (func() error, error) {
	if r.Workspace == "" {
		return func() error { return nil }, nil
	}
	wsDir, err := canonicalWorkspaceStateDir(i.root.Name(), r.Workspace)
	if err != nil {
		return nil, err
	}
	if mkErr := os.MkdirAll(wsDir, 0o700); mkErr != nil {
		return nil, clikit.Configf("cannot access workspace state directory")
	}
	wLock, err := statelock.Acquire(wsDir)
	if err != nil {
		return nil, clikit.ConfigWithHint("a daemon instance is currently running for this workspace", "stop the daemon before unpairing")
	}
	return wLock.Release, nil
}
