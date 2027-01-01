package cliapp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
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
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	registrationFile          = "registration.json"
	registrationSchemaV2      = 2
	pendingEnrollmentFile     = "setup-enrollment.json"
	pendingEnrollmentSchema   = 1
	maxPendingEnrollmentBytes = 8 << 10
	windowsOS                 = "windows"
	darwinOS                  = "darwin"
)

var (
	defaultServiceManage  = service.Command.Run
	defaultServiceInspect = service.Inspect
)

// The current user's default login service, not an identity of the physical
// machine. Contains only non-secret target metadata; never stores auth secrets.
type registration struct {
	Server                string `json:"server"`
	Connector             string `json:"connector"`
	Workspace             string `json:"workspace_id"`
	Workdir               string `json:"workdir"`
	TenantID              string `json:"tenant_id,omitempty"`
	OwnerScope            string `json:"owner_scope,omitempty"`
	legacyNoFilesDisabled bool
}

type legacyRegistrationRecord struct {
	Server    string           `json:"server"`
	Connector string           `json:"connector"`
	Workspace string           `json:"workspace_id"`
	Workdir   string           `json:"workdir"`
	NoFiles   strictLegacyBool `json:"no_files"`
}

type v2RegistrationRecord struct {
	Schema     int    `json:"schema"`
	Server     string `json:"server"`
	Connector  string `json:"connector"`
	Workspace  string `json:"workspace_id"`
	Workdir    string `json:"workdir"`
	TenantID   string `json:"tenant_id,omitempty"`
	OwnerScope string `json:"owner_scope,omitempty"`
}

// pendingEnrollmentRecord persists non-secret correlation metadata before
// calling RedeemWorkspaceEnrollment so an interrupted or lost-reply exchange
// can be recovered via GetWorkspaceEnrollmentReceipt without replaying the
// one-time enrollment code.
type pendingEnrollmentRecord struct {
	portalCheckpoint
	NewWorkspaceID  string `json:"new_workspace_id,omitempty"`
	NewTenantID     string `json:"new_tenant_id,omitempty"`
	Schema          int    `json:"schema"`
	AttemptID       string `json:"attempt_id"`
	ServerOrigin    string `json:"server_origin"`
	ConnectorOrigin string `json:"connector_origin"`
	OwnerScope      string `json:"owner_scope"`
	Workdir         string `json:"workdir"`
	Hosting         string `json:"hosting"`
}

type strictLegacyBool struct {
	present bool
	value   bool
}

type installation struct {
	confirmedSession  string
	root              *os.Root
	lock              *statelock.Lock
	closeOnce         sync.Once
	launcher          string
	serviceDir        string
	installMeta       *selfupdate.Installation
	manage            func(service.Command, context.Context, string, io.Writer) error
	confirm           func(context.Context, replacementSummary) error
	inspectService    func(context.Context, string) (service.Snapshot, error)
	purgeLegacyTarget func(context.Context, string, string) (vault.PurgeResult, error)
	hosting           hostingOps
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
		root:              root,
		lock:              lock,
		launcher:          launcher,
		serviceDir:        dir,
		manage:            defaultServiceManage,
		confirm:           confirmReplacement,
		inspectService:    defaultServiceInspect,
		purgeLegacyTarget: vault.PurgeLegacyTarget,
		hosting:           defaultHostingOps(),
	}
	if !local.valid() {
		local.close()
		return nil, clikit.Configf("unsafe registration lock")
	}
	return local, nil
}

// reopenFresh releases this installation's registration lock G, runs between
// (such as interactive human confirmation), and opens a brand-new installation
// instance with a fresh lock G and fresh closeOnce without reusing the closed one.
func (i *installation) reopenFresh(between func() error) (*installation, error) {
	launcher := i.launcher
	serviceDir := i.serviceDir
	if serviceDir == "" && i.root != nil {
		serviceDir = i.root.Name()
	}
	installMeta := i.installMeta
	manage := i.manage
	confirm := i.confirm
	inspectService := i.inspectService
	purgeLegacy := i.purgeLegacyTarget
	hosting := i.hosting

	i.close()
	if between != nil {
		if err := between(); err != nil {
			return nil, err
		}
	}
	reopened, err := openInstallation(launcher, serviceDir)
	if err != nil {
		return nil, err
	}
	reopened.installMeta = installMeta
	reopened.confirmedSession = i.confirmedSession
	reopened.manage = manage
	reopened.confirm = confirm
	reopened.inspectService = inspectService
	reopened.purgeLegacyTarget = purgeLegacy
	reopened.hosting = hosting
	return reopened, nil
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
	if containsConfirmationSecret(string(raw)) {
		return registration{}, errors.New("registration must not contain secrets")
	}
	var v2 v2RegistrationRecord
	if err := json.Unmarshal(raw, &v2, json.RejectUnknownMembers(true)); err == nil && v2.Schema == registrationSchemaV2 {
		r := registration{
			Server:     v2.Server,
			Connector:  v2.Connector,
			Workspace:  v2.Workspace,
			Workdir:    v2.Workdir,
			TenantID:   strings.TrimSpace(v2.TenantID),
			OwnerScope: strings.TrimSpace(v2.OwnerScope),
		}
		if !r.valid() {
			return registration{}, errors.New("invalid registration")
		}
		return r, nil
	}
	var legacy legacyRegistrationRecord
	if err := json.Unmarshal(raw, &legacy, json.RejectUnknownMembers(true)); err != nil {
		return registration{}, err
	}
	r := registration{
		Server:                legacy.Server,
		Connector:             legacy.Connector,
		Workspace:             legacy.Workspace,
		Workdir:               legacy.Workdir,
		legacyNoFilesDisabled: legacy.NoFiles.present && legacy.NoFiles.value,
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
	if !r.validMetadata() {
		return false
	}
	if r.Workspace == "" {
		return true
	}
	wsID, parseErr := wspub.ParseWorkspaceID(r.Workspace)
	return parseErr == nil && wsID.String() == r.Workspace
}

func (r registration) validMetadata() bool {
	if r.TenantID != "" && (displayValue(r.TenantID) != r.TenantID || containsConfirmationSecret(r.TenantID)) {
		return false
	}
	return r.OwnerScope == "" || r.OwnerScope == scopeUserValue || r.OwnerScope == scopeTenantValue
}

func (i *installation) write(r registration) error {
	if r.legacyNoFilesDisabled {
		return clikit.Configf("cannot save local registration")
	}
	payload := v2RegistrationRecord{
		Schema:     registrationSchemaV2,
		Server:     r.Server,
		Connector:  r.Connector,
		Workspace:  r.Workspace,
		Workdir:    r.Workdir,
		TenantID:   strings.TrimSpace(r.TenantID),
		OwnerScope: strings.TrimSpace(r.OwnerScope),
	}
	data, err := json.Marshal(payload)
	if err != nil || !i.valid() || !r.valid() || store.WriteAtomicPrivateDurable(i.root, registrationFile, data) != nil {
		return clikit.Configf("cannot save local registration")
	}
	got, ok, err := i.read()
	if err != nil || !ok || got != r {
		return clikit.Configf("cannot verify local registration")
	}
	return nil
}

func (r pendingEnrollmentRecord) valid() bool {
	if r.Schema != pendingEnrollmentSchema || !validAttemptID(r.AttemptID) {
		return false
	}
	if !validReplacementOrigins(r.ServerOrigin, r.ConnectorOrigin) || !validRuntimePath(r.Workdir) {
		return false
	}
	if !validReplacementScope(r.OwnerScope) || !validReplacementHosting(r.Hosting) {
		return false
	}
	return true
}

func readPendingEnrollmentFromRoot(root *os.Root) (pendingEnrollmentRecord, bool, error) {
	if root == nil {
		return pendingEnrollmentRecord{}, false, nil
	}
	info, err := root.Lstat(pendingEnrollmentFile)
	if errors.Is(err, os.ErrNotExist) {
		return pendingEnrollmentRecord{}, false, nil
	}
	fullPath := filepath.Join(root.Name(), pendingEnrollmentFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxPendingEnrollmentBytes ||
		!statelock.PrivateToUser(fullPath, info) {
		return pendingEnrollmentRecord{}, false, clikit.Configf("unsafe pending enrollment record; refusing to continue")
	}
	raw, err := root.ReadFile(pendingEnrollmentFile)
	if err != nil || containsConfirmationSecret(string(raw)) {
		return pendingEnrollmentRecord{}, false, clikit.Configf("invalid pending enrollment record; refusing to continue")
	}
	var rec pendingEnrollmentRecord
	if err = json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)); err != nil || !rec.valid() {
		return pendingEnrollmentRecord{}, false, clikit.Configf("invalid pending enrollment record; refusing to continue")
	}
	return rec, true, nil
}

func (i *installation) readPendingEnrollment() (pendingEnrollmentRecord, bool, error) {
	if i == nil || i.root == nil {
		return pendingEnrollmentRecord{}, false, nil
	}
	return readPendingEnrollmentFromRoot(i.root)
}

func (i *installation) writePendingEnrollment(rec pendingEnrollmentRecord) error {
	rec.Schema = pendingEnrollmentSchema
	if !i.valid() || !rec.valid() {
		return clikit.Configf("cannot save pending enrollment record")
	}
	data, err := json.Marshal(rec)
	if err != nil || containsConfirmationSecret(string(data)) {
		return clikit.Configf("cannot save pending enrollment record")
	}
	if store.WriteAtomicPrivateDurable(i.root, pendingEnrollmentFile, data) != nil {
		return clikit.Configf("cannot save pending enrollment record")
	}
	got, ok, err := i.readPendingEnrollment()
	if err != nil || !ok || got != rec {
		return clikit.Configf("cannot verify pending enrollment record")
	}
	return nil
}

func (i *installation) removePendingEnrollment() error {
	if !i.valid() {
		return clikit.Configf("cannot remove pending enrollment record")
	}
	if err := i.root.Remove(pendingEnrollmentFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return clikit.Configf("cannot remove pending enrollment record")
	}
	if d, err := i.root.Open("."); err == nil {
		_ = d.Sync()
		_ = d.Close()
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

func (i *installation) purgeLegacyCredential(ctx context.Context, origin, workspaceID string) error {
	if origin == "" || workspaceID == "" {
		return nil
	}
	fn := i.purgeLegacyTarget
	if fn == nil {
		fn = vault.PurgeLegacyTarget
	}
	_, err := fn(ctx, origin, workspaceID)
	return err
}

func (i *installation) activate(ctx context.Context, r registration, plan service.Command, action string) error {
	if r.legacyNoFilesDisabled {
		return i.legacyNoFilesError(r)
	}
	cmd, err := plan.Bind(r.Workspace, action)
	if err != nil {
		return err
	}
	if !i.valid() {
		return clikit.Configf("registration changed during setup")
	}
	if err = i.manage(cmd, ctx, i.launcher, io.Discard); err != nil {
		return clikit.ConfigWithHint(err.Error(), "your registration is saved. Fix the service, then run:\n  "+i.launcherCommand()+" daemon register")
	}
	status, err := service.Parse("status", nil)
	if err != nil {
		return err
	}
	if err = i.manage(status, ctx, i.launcher, io.Discard); err != nil {
		return clikit.ConfigWithHint(err.Error(), "your registration is saved. Check the service, then retry without a new code:\n  "+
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
