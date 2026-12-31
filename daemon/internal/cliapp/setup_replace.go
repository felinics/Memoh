package cliapp

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/internal/vault"
)

const (
	setupReplacementFile      = "setup-replacement.json"
	setupReplacementSchema    = 1
	maxReplacementRecordBytes = 16 << 10

	hostingNoneLabel     = "none"
	scopeUserValue       = "user"
	scopeTenantValue     = "tenant"
	vaultStoreFileLabel  = "local private file store"
	vaultStoreWinLabel   = "Windows Credential Manager"
	vaultStoreSysLabel   = "system credential store"
	codeUnusedUpdateHint = "your setup code was not used. Resolve the pending update before running setup."
	codeUnusedSvcHint    = "your setup code was not used. Check the login service and try again."
)

type replacementPreviousRecord struct {
	Server        string `json:"server"`
	Connector     string `json:"connector"`
	Workspace     string `json:"workspace_id"`
	Workdir       string `json:"workdir"`
	NoFiles       bool   `json:"no_files,omitzero"`
	HasCredential bool   `json:"has_credential"`
}

type setupReplacementRecord struct {
	Schema             int                        `json:"schema"`
	Previous           *replacementPreviousRecord `json:"previous,omitzero"`
	RequestedServer    string                     `json:"requested_server"`
	RequestedConnector string                     `json:"requested_connector"`
	RequestedWorkdir   string                     `json:"requested_workdir"`
	RequestedScope     string                     `json:"requested_scope"`
	RequestedHosting   string                     `json:"requested_hosting"`
	NewWorkspaceID     string                     `json:"new_workspace_id"`
	CredentialSaved    bool                       `json:"credential_saved"`
	OldCleanupPending  bool                       `json:"old_cleanup_pending"`
}

type setupInspection struct {
	prevReg             registration
	hasReg              bool
	priorRec            setupReplacementRecord
	hasPrior            bool
	inv                 vault.Inventory
	oldTarget           vault.Target
	oldVersion          vault.Version
	hasOldVersion       bool
	priorSnap           service.Snapshot
	priorHosting        resolvedHosting
	priorState          instanceCheckState
	currentHostingLabel string
	requestedMode       hostingMode
	requestedHosting    string
	needsReplace        bool
}

type replacementContext struct {
	staged           setupReplacementRecord
	newReg           registration
	newTarget        vault.Target
	plan             service.Command
	requestedMode    hostingMode
	priorSnap        service.Snapshot
	priorHosting     resolvedHosting
	priorRunning     bool
	oldReg           registration
	hasOldReg        bool
	oldTarget        vault.Target
	oldVersion       vault.Version
	hasOldVersion    bool
	alreadyPublished bool
	isResume         bool
	tenantID         string
	ownerScope       workspacev1.WorkspaceOwnerScope
	card             setupCard
}

func (p replacementPreviousRecord) toRegistration() registration {
	return registration{
		Server:                p.Server,
		Connector:             p.Connector,
		Workspace:             p.Workspace,
		Workdir:               p.Workdir,
		legacyNoFilesDisabled: p.NoFiles,
	}
}

func buildPreviousRecord(r registration, hasReg, hasCred bool) *replacementPreviousRecord {
	if !hasReg {
		return nil
	}
	return &replacementPreviousRecord{
		Server:        r.Server,
		Connector:     r.Connector,
		Workspace:     r.Workspace,
		Workdir:       r.Workdir,
		NoFiles:       r.legacyNoFilesDisabled,
		HasCredential: r.Workspace != "" && hasCred,
	}
}

func (r setupReplacementRecord) valid() bool {
	if r.Schema != setupReplacementSchema {
		return false
	}
	if !validReplacementOrigins(r.RequestedServer, r.RequestedConnector) || !validRuntimePath(r.RequestedWorkdir) {
		return false
	}
	if !validReplacementScope(r.RequestedScope) || !validReplacementHosting(r.RequestedHosting) {
		return false
	}
	if r.CredentialSaved && r.NewWorkspaceID == "" {
		return false
	}
	if r.NewWorkspaceID != "" {
		if _, err := vault.NewTarget(r.RequestedConnector, r.NewWorkspaceID); err != nil {
			return false
		}
	}
	if r.OldCleanupPending && (r.Previous == nil || r.Previous.Workspace == "") {
		return false
	}
	return validReplacementPrevious(r.Previous)
}

func validReplacementOrigins(server, connector string) bool {
	s, sErr := pairingOrigin(server)
	c, cErr := pairingOrigin(connector)
	if sErr != nil || cErr != nil || s != server || c != connector {
		return false
	}
	if strings.HasPrefix(s, "https://") && !strings.HasPrefix(c, "https://") {
		return false
	}
	return !containsConfirmationSecret(server) && !containsConfirmationSecret(connector)
}

func validReplacementScope(scope string) bool {
	return scope == scopeUserValue || scope == scopeTenantValue
}

func validReplacementHosting(hosting string) bool {
	switch hosting {
	case string(hostingModeSystemd), string(hostingModeDetached), string(hostingModeForeground),
		"launchd", "task_scheduler", "service":
		return true
	default:
		return false
	}
}

func validReplacementPrevious(prev *replacementPreviousRecord) bool {
	if prev == nil {
		return true
	}
	if prev.Workspace == "" && prev.HasCredential {
		return false
	}
	if containsConfirmationSecret(prev.Server) || containsConfirmationSecret(prev.Connector) ||
		containsConfirmationSecret(prev.Workspace) || containsConfirmationSecret(prev.Workdir) {
		return false
	}
	return prev.toRegistration().valid()
}

func (r setupReplacementRecord) equal(other setupReplacementRecord) bool {
	if (r.Previous == nil) != (other.Previous == nil) {
		return false
	}
	if r.Previous != nil && *r.Previous != *other.Previous {
		return false
	}
	r.Previous, other.Previous = nil, nil
	return r == other
}

func readReplacementFromRoot(root *os.Root) (setupReplacementRecord, bool, error) {
	info, err := root.Lstat(setupReplacementFile)
	if errors.Is(err, os.ErrNotExist) {
		return setupReplacementRecord{}, false, nil
	}
	fullPath := filepath.Join(root.Name(), setupReplacementFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxReplacementRecordBytes ||
		!statelock.PrivateToUser(fullPath, info) {
		return setupReplacementRecord{}, false, clikit.Configf("unsafe staged replacement record; refusing to continue")
	}
	raw, err := root.ReadFile(setupReplacementFile)
	if err != nil || containsConfirmationSecret(string(raw)) {
		return setupReplacementRecord{}, false, clikit.Configf("invalid staged replacement record; refusing to continue")
	}
	var rec setupReplacementRecord
	if err = json.Unmarshal(raw, &rec, json.RejectUnknownMembers(true)); err != nil || !rec.valid() {
		return setupReplacementRecord{}, false, clikit.Configf("invalid staged replacement record; refusing to continue")
	}
	return rec, true, nil
}

func hasActiveReplacementInDir(root *os.Root) bool {
	if root == nil {
		return false
	}
	rec, exists, err := readReplacementFromRoot(root)
	if err != nil {
		return true
	}
	return exists && !rec.OldCleanupPending
}

func (i *installation) readReplacement() (setupReplacementRecord, bool, error) {
	return readReplacementFromRoot(i.root)
}

// stagedCleanupComplete reports true only when no staged replacement record
// (including OldCleanupPending) exists in the service directory.
func (i *installation) stagedCleanupComplete() bool {
	if i == nil || i.root == nil {
		return false
	}
	_, exists, err := i.readReplacement()
	return err == nil && !exists
}

func (i *installation) writeReplacement(rec setupReplacementRecord) error {
	rec.Schema = setupReplacementSchema
	if !i.valid() || !rec.valid() {
		return clikit.Configf("cannot save staged replacement record")
	}
	data, err := json.Marshal(rec)
	if err != nil || containsConfirmationSecret(string(data)) {
		return clikit.Configf("cannot save staged replacement record")
	}
	if store.WriteAtomicPrivateDurable(i.root, setupReplacementFile, data) != nil {
		return clikit.Configf("cannot save staged replacement record")
	}
	got, ok, err := i.readReplacement()
	if err != nil || !ok || !got.equal(rec) {
		return clikit.Configf("cannot verify staged replacement record")
	}
	return nil
}

func (i *installation) removeReplacement() error {
	if !i.valid() {
		return clikit.Configf("cannot remove staged replacement record")
	}
	if err := i.root.Remove(setupReplacementFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return clikit.Configf("cannot remove staged replacement record")
	}
	if d, err := i.root.Open("."); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (i *installation) confirmState(ctx context.Context, s replacementSummary) error {
	if i.confirm != nil {
		return i.confirm(ctx, s)
	}
	return confirmReplacement(ctx, s)
}

func (i *installation) inspectVaultState(ctx context.Context) (vault.Inventory, error) {
	if i.inspectVault != nil {
		return i.inspectVault(ctx)
	}
	return vault.Inspect(ctx)
}

func (i *installation) inspectServiceState(ctx context.Context) (service.Snapshot, error) {
	if i.inspectService != nil {
		return i.inspectService(ctx, i.launcher)
	}
	return service.Inspect(ctx, i.launcher)
}

func (i *installation) removeOldCredential(ctx context.Context, target vault.Target, expected vault.Version) error {
	if i.removeCredentialIfUnchanged != nil {
		return i.removeCredentialIfUnchanged(ctx, target, expected)
	}
	return target.RemoveIfUnchanged(ctx, expected)
}

func (i *installation) takeForegroundOnFirstOnline() func() {
	fn := i.foregroundOnFirstOnline
	i.foregroundOnFirstOnline = nil
	return fn
}

func (i *installation) setupFlow(ctx context.Context, p pairing, stdin *os.File, out, diagnostics io.Writer) (setupMachineOutcome, error) {
	if p.resumeReplacement != "" {
		return i.resumeReplacementSetup(ctx, p.resumeReplacement, stdin, out, diagnostics)
	}
	insp, targetReg, plan, card, err := i.inspectForSetup(ctx, p)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	if !insp.needsReplace {
		return i.runFreshSetup(ctx, plan, targetReg, p, card, stdin, out, diagnostics)
	}
	return i.executeReplacementSetup(ctx, insp, p, targetReg, plan, card, stdin, out, diagnostics)
}

func (i *installation) runFreshSetup(
	ctx context.Context,
	plan service.Command,
	r registration,
	p pairing,
	card setupCard,
	stdin *os.File,
	out, diagnostics io.Writer,
) (setupMachineOutcome, error) {
	card.warn(diagnostics)
	mode := hostingModeSystemd
	var err error
	if i.hosting.nonSystemd {
		mode, err = i.selectSetupHostingMode(ctx, plan, p.foreground)
		if err != nil {
			return setupMachineOutcome{}, err
		}
	} else if err = i.manage(plan, ctx, i.launcher, io.Discard); err != nil {
		return setupMachineOutcome{}, clikit.ConfigWithHint(err.Error(), codeUnusedSvcHint)
	}
	if err = i.check(ctx); err != nil {
		return setupMachineOutcome{}, clikit.ConfigWithHint("credential store unavailable", credentialUnavailableHint())
	}
	raw, readErr := readEnrollmentInput(stdin, diagnostics)
	code, parseErr := parseEnrollmentCode(raw)
	if readErr != nil || parseErr != nil {
		return setupMachineOutcome{}, &clikit.ExitError{Code: clikit.ExitDataErr, Err: errors.New(setupHint)}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return setupMachineOutcome{}, mapSetupContextError(ctxErr)
	}
	if !i.valid() {
		return setupMachineOutcome{}, clikit.Configf("registration lock lost before enrollment")
	}
	if err = checkNoActiveUpdate(i.root); err != nil {
		return setupMachineOutcome{}, clikit.ConfigWithHint(err.Error(), codeUnusedUpdateHint)
	}
	return i.enroll(ctx, mode, plan, r, p, code, card, out, diagnostics)
}

func (i *installation) inspectForSetup(
	ctx context.Context,
	p pairing,
) (setupInspection, registration, service.Command, setupCard, error) {
	if !i.valid() {
		return setupInspection{}, registration{}, service.Command{}, setupCard{}, clikit.Configf("unsafe registration lock")
	}
	if err := checkNoActiveUpdate(i.root); err != nil {
		return setupInspection{}, registration{}, service.Command{}, setupCard{}, clikit.ConfigWithHint(err.Error(), codeUnusedUpdateHint)
	}
	dir, err := projectDir(p.workdir)
	if err != nil {
		return setupInspection{}, registration{}, service.Command{}, setupCard{}, err
	}
	targetReg := registration{Server: p.server, Connector: p.connector, Workdir: dir}
	plan, err := i.prepare(targetReg)
	if err != nil {
		return setupInspection{}, registration{}, service.Command{}, setupCard{}, err
	}
	card, err := newSetupCard(dir, p.scope)
	if err != nil {
		return setupInspection{}, registration{}, service.Command{}, setupCard{}, err
	}
	insp, err := i.inspectExistingState(ctx, p.foreground)
	if err != nil {
		return setupInspection{}, registration{}, service.Command{}, setupCard{}, err
	}
	return insp, targetReg, plan, card, nil
}

func newSetupCard(dir string, scope workspacev1.WorkspaceOwnerScope) (setupCard, error) {
	account, err := user.Current()
	if err != nil {
		return setupCard{}, clikit.Configf("cannot identify the current user")
	}
	return setupCard{
		dir:     dir,
		account: account.Username,
		team:    scope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT,
	}, nil
}

func (i *installation) inspectExistingState(ctx context.Context, foreground bool) (setupInspection, error) {
	prevReg, hasReg, err := i.read()
	if err != nil {
		return setupInspection{}, err
	}
	priorRec, hasPrior, err := i.readReplacement()
	if err != nil {
		return setupInspection{}, err
	}
	inv, err := i.inspectVaultState(ctx)
	if err != nil {
		return setupInspection{}, clikit.ConfigWithHint("credential store unavailable", credentialUnavailableHint())
	}
	insp := setupInspection{
		prevReg:  prevReg,
		hasReg:   hasReg,
		priorRec: priorRec,
		hasPrior: hasPrior,
		inv:      inv,
	}
	if hasReg && prevReg.Workspace != "" {
		if target, tErr := vault.NewTarget(prevReg.Connector, prevReg.Workspace); tErr == nil {
			insp.oldTarget = target
			insp.oldVersion, insp.hasOldVersion = inv.Lookup(target)
		}
	}
	if i.hosting.nonSystemd {
		if err = i.inspectLinuxHostingForSetup(ctx, &insp, foreground); err != nil {
			return setupInspection{}, err
		}
	} else if err = i.inspectPlatformServiceForSetup(ctx, &insp); err != nil {
		return setupInspection{}, err
	}
	insp.needsReplace = hasReg || hasPrior || inv.Count() > 0 ||
		insp.priorSnap.State == service.SnapshotOwned ||
		(i.hosting.nonSystemd && insp.priorHosting.mode != hostingModeUnmanaged)
	return insp, nil
}

func (i *installation) inspectPlatformServiceForSetup(ctx context.Context, insp *setupInspection) error {
	insp.requestedMode = hostingModeSystemd
	insp.requestedHosting = platformDefaultHostingMode()
	snap, err := i.inspectServiceState(ctx)
	if err != nil || snap.State == service.SnapshotUnknown {
		if err == nil {
			err = snap.Err
		}
		if err == nil {
			err = errors.New("cannot verify existing background service")
		}
		return clikit.ConfigWithHint(err.Error(), codeUnusedSvcHint)
	}
	if snap.State == service.SnapshotForeign {
		return i.foreignServiceError(snap.Err)
	}
	insp.priorSnap = snap
	return i.verifyPlatformSnapshotAgainstRegistration(insp)
}

func (i *installation) verifyPlatformSnapshotAgainstRegistration(insp *setupInspection) error {
	if insp.priorSnap.State == service.SnapshotOwned {
		if err := i.verifyOwnedSnapshotBinding(insp.priorSnap, insp.prevReg, insp.hasReg); err != nil {
			return err
		}
		insp.currentHostingLabel = formatOwnedServiceLabel(platformDefaultHostingMode(), insp.priorSnap.Running)
		return nil
	}
	insp.currentHostingLabel = hostingNoneLabel
	if insp.hasReg && insp.prevReg.Workspace != "" {
		return i.ensureOldWorkspaceLockFree(insp.prevReg.Workspace)
	}
	return nil
}

func (i *installation) verifyOwnedSnapshotBinding(snap service.Snapshot, reg registration, hasReg bool) error {
	if !hasReg || reg.Workspace == "" {
		return clikit.ConfigWithHint(
			"an existing background service is present without a matching saved registration",
			"Your setup code was not used. Inspect it with memoh daemon status or run memoh daemon unregister first.",
		)
	}
	stateDir, err := canonicalWorkspaceStateDir(i.root.Name(), reg.Workspace)
	if err != nil {
		return err
	}
	if !snap.MatchesBinding(reg.Connector, reg.Workspace, reg.Workdir, stateDir, reg.legacyNoFilesDisabled) {
		return clikit.ConfigWithHint(
			"the existing background service does not match the saved registration",
			"Your setup code was not used. Inspect it with memoh daemon status or run memoh daemon unregister first.",
		)
	}
	return nil
}

func (i *installation) ensureOldWorkspaceLockFree(workspaceID string) error {
	stateDir, err := canonicalWorkspaceStateDir(i.root.Name(), workspaceID)
	if err != nil {
		return err
	}
	lockState, _, _, lockErr := i.hosting.checkLock(stateDir)
	if lockErr != nil || lockState == lockProbeError {
		return clikit.ConfigWithHint("cannot inspect existing workspace lock", "Your setup code was not used. Check memoh daemon status and try again.")
	}
	if lockState == lockProbeHeld {
		return clikit.ConfigWithHint(
			"cannot replace registration while a foreground daemon is active",
			"Your setup code was not used. Stop the running daemon process first, then run setup again.",
		)
	}
	return nil
}

func (i *installation) inspectLinuxHostingForSetup(ctx context.Context, insp *setupInspection, foreground bool) error {
	res := i.resolveHosting(ctx, insp.prevReg, insp.hasReg)
	if res.conflict != nil {
		return clikit.ConfigWithHint(res.conflict.Error(), "your setup code was not used. Check memoh daemon status before running setup.")
	}
	if res.foreign {
		return i.foreignServiceError(errors.New("foreign hosting installation"))
	}
	insp.priorHosting = res
	if err := i.validateLinuxExistingHosting(ctx, insp); err != nil {
		return err
	}
	return selectLinuxRequestedMode(insp, foreground)
}

func (i *installation) validateLinuxExistingHosting(ctx context.Context, insp *setupInspection) error {
	res := insp.priorHosting
	if !insp.hasReg || insp.prevReg.Workspace == "" {
		if res.hasHost || res.hasProc || res.probe.unitOwnership != unitAbsent || res.mode != hostingModeUnmanaged {
			return clikit.ConfigWithHint(
				"existing daemon hosting or unit conflicts with the current registration state",
				"Your setup code was not used. Inspect it with memoh daemon status before running setup.",
			)
		}
		insp.priorSnap = service.Snapshot{State: service.SnapshotAbsent}
		insp.currentHostingLabel = hostingNoneLabel
		return nil
	}
	return i.validateLinuxBoundHosting(ctx, insp)
}

func (i *installation) validateLinuxBoundHosting(ctx context.Context, insp *setupInspection) error {
	res := insp.priorHosting
	switch res.mode {
	case hostingModeUnmanaged:
		insp.priorSnap = service.Snapshot{State: service.SnapshotAbsent}
		insp.priorState = instanceStateStopped
		insp.currentHostingLabel = hostingNoneLabel
		return nil
	case hostingModeSystemd:
		return i.validateLinuxSystemdReplacement(ctx, insp)
	case hostingModeDetached:
		return i.validateLinuxDetachedReplacement(ctx, insp)
	case hostingModeForeground:
		return i.validateLinuxForegroundReplacement(ctx, insp)
	default:
		return clikit.ConfigWithHint("cannot verify current hosting mode", "Your setup code was not used. Check memoh daemon status before running setup.")
	}
}

func (i *installation) validateLinuxSystemdReplacement(ctx context.Context, insp *setupInspection) error {
	res := insp.priorHosting
	if res.probe.unitOwnership == unitAbsent {
		insp.priorSnap = service.Snapshot{State: service.SnapshotAbsent}
		insp.priorState = instanceStateStopped
		insp.currentHostingLabel = "systemd (stopped)"
		return i.ensureOldWorkspaceLockFree(insp.prevReg.Workspace)
	}
	if res.probe.status != userManagerAvailable {
		return clikit.ConfigWithHint(
			fmt.Sprintf("systemd user manager is unavailable (%s); cannot replace existing systemd service", res.probe.reason),
			"Your setup code was not used. Restore the systemd user manager before replacing this registration.",
		)
	}
	state, err := inspectSystemdProbe(res.probe)
	if err != nil || (state != instanceStateRunning && state != instanceStateStopped) {
		return clikit.ConfigWithHint(
			"existing systemd service is in a transient or unverifiable state",
			"Your setup code was not used. Inspect it with memoh daemon status before running setup.",
		)
	}
	snap, snapErr := i.inspectServiceState(ctx)
	if snapErr != nil || snap.State == service.SnapshotUnknown {
		return clikit.ConfigWithHint("cannot verify existing systemd service", codeUnusedSvcHint)
	}
	if snap.State == service.SnapshotForeign {
		return i.foreignServiceError(snap.Err)
	}
	if err := i.verifyOwnedSnapshotBinding(snap, insp.prevReg, insp.hasReg); err != nil {
		return err
	}
	insp.priorSnap = snap
	insp.priorState = state
	insp.currentHostingLabel = formatOwnedServiceLabel(string(hostingModeSystemd), state == instanceStateRunning || snap.Running)
	return nil
}

func (i *installation) validateLinuxDetachedReplacement(ctx context.Context, insp *setupInspection) error {
	state, _, inspectErr := i.inspectResolved(ctx, insp.priorHosting)
	if inspectErr != nil || (state != instanceStateRunning && state != instanceStateStopped) {
		if inspectErr == nil {
			inspectErr = clikit.Configf("existing detached daemon is in state %s", state)
		}
		return clikit.ConfigWithHint(inspectErr.Error(), "Your setup code was not used. Inspect it with memoh daemon status before running setup.")
	}
	if state == instanceStateRunning && !insp.priorHosting.hasProc {
		return clikit.ConfigWithHint("cannot verify running detached daemon identity", "Your setup code was not used. Check memoh daemon status.")
	}
	insp.priorSnap = service.Snapshot{State: service.SnapshotAbsent}
	insp.priorState = state
	insp.currentHostingLabel = formatOwnedServiceLabel(string(hostingModeDetached), state == instanceStateRunning)
	return nil
}

func (i *installation) validateLinuxForegroundReplacement(ctx context.Context, insp *setupInspection) error {
	state, _, inspectErr := i.inspectResolved(ctx, insp.priorHosting)
	if state != instanceStateStopped {
		if state == instanceStateUnknown && inspectErr != nil {
			return &clikit.ExitError{Code: clikit.ExitUnavailable, Err: inspectErr}
		}
		return clikit.ConfigWithHint(
			"cannot replace registration while a foreground daemon is active",
			"Your setup code was not used. Stop the foreground process from your terminal or external supervisor first, then run setup again.",
		)
	}
	insp.priorSnap = service.Snapshot{State: service.SnapshotAbsent}
	insp.priorState = instanceStateStopped
	insp.currentHostingLabel = "foreground (stopped)"
	return nil
}

func selectLinuxRequestedMode(insp *setupInspection, foreground bool) error {
	if foreground {
		insp.requestedMode = hostingModeForeground
		insp.requestedHosting = string(hostingModeForeground)
		return nil
	}
	probe := insp.priorHosting.probe
	switch probe.status {
	case userManagerAvailable:
		insp.requestedMode = hostingModeSystemd
		insp.requestedHosting = string(hostingModeSystemd)
		return nil
	case userManagerUnavailable:
		insp.requestedMode = hostingModeDetached
		insp.requestedHosting = string(hostingModeDetached)
		return nil
	default:
		reason := probe.reason
		if reason == "" {
			reason = string(probe.status)
		}
		return clikit.ConfigWithHint(
			fmt.Sprintf("systemd user manager check failed (%s); refusing to fall back to detached mode", reason),
			"your setup code was not used. Fix the user service manager or pass --foreground to run explicitly in the foreground.",
		)
	}
}

func formatOwnedServiceLabel(mode string, running bool) string {
	if running {
		return mode + " (running)"
	}
	return mode + " (stopped)"
}

func vaultStoreLabel() string {
	if usesCredentialFile() {
		return vaultStoreFileLabel
	}
	if runtime.GOOS == windowsOS {
		return vaultStoreWinLabel
	}
	return vaultStoreSysLabel
}

func scopeString(scope workspacev1.WorkspaceOwnerScope) string {
	if scope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT {
		return scopeTenantValue
	}
	return scopeUserValue
}

func formatPriorPendingAttempt(rec *setupReplacementRecord) string {
	if rec == nil {
		return ""
	}
	if rec.OldCleanupPending {
		if rec.Previous != nil && rec.Previous.Workspace != "" {
			return "previous local credential cleanup pending for " + rec.Previous.Workspace
		}
		return "previous local credential cleanup pending"
	}
	if rec.NewWorkspaceID != "" && rec.CredentialSaved {
		return fmt.Sprintf("staged workspace %s saved locally for %s (not activated)", rec.NewWorkspaceID, rec.RequestedConnector)
	}
	if rec.NewWorkspaceID != "" {
		return fmt.Sprintf("workspace %s issued for %s but local credential save was not confirmed", rec.NewWorkspaceID, rec.RequestedConnector)
	}
	return fmt.Sprintf("unresolved replacement attempt for %s (outcome unknown)", rec.RequestedConnector)
}

func buildReplacementSummary(insp setupInspection, newScope, newServer, newConnector, newWorkdir, newHosting string) replacementSummary {
	s := replacementSummary{
		NewScope:     newScope,
		NewServer:    newServer,
		NewConnector: newConnector,
		NewWorkdir:   newWorkdir,
		NewHosting:   newHosting,
	}
	if insp.hasPrior {
		s.PriorPendingAttempt = formatPriorPendingAttempt(&insp.priorRec)
	}
	populateExistingSummary(&s, insp)
	return s
}

func populateExistingSummary(s *replacementSummary, insp setupInspection) {
	switch {
	case insp.hasReg && insp.prevReg.Workspace != "":
		s.Kind = existingKindRegistered
		s.CurrentWorkspace = insp.prevReg.Workspace
		s.CurrentServer = insp.prevReg.Server
		s.CurrentConnector = insp.prevReg.Connector
		s.CurrentWorkdir = insp.prevReg.Workdir
		s.CurrentHosting = insp.currentHostingLabel
		s.CurrentLegacyNoFiles = insp.prevReg.legacyNoFilesDisabled
	case insp.hasReg:
		s.Kind = existingKindPending
		s.CurrentServer = insp.prevReg.Server
		s.CurrentConnector = insp.prevReg.Connector
		s.CurrentWorkdir = insp.prevReg.Workdir
		s.CurrentLegacyNoFiles = insp.prevReg.legacyNoFilesDisabled
	case insp.inv.Count() > 0:
		s.Kind = existingKindOrphan
		s.CurrentOrphanCount = insp.inv.Count()
		s.CurrentVaultStore = vaultStoreLabel()
	case insp.hasPrior:
		s.Kind = existingKindPending
		s.CurrentServer = insp.priorRec.RequestedServer
		s.CurrentConnector = insp.priorRec.RequestedConnector
		s.CurrentWorkdir = insp.priorRec.RequestedWorkdir
		if insp.priorRec.Previous != nil {
			s.CurrentServer = insp.priorRec.Previous.Server
			s.CurrentConnector = insp.priorRec.Previous.Connector
			s.CurrentWorkdir = insp.priorRec.Previous.Workdir
		}
	default:
		s.Kind = existingKindPending
	}
}

func (i *installation) executeReplacementSetup(
	ctx context.Context,
	insp setupInspection,
	p pairing,
	targetReg registration,
	plan service.Command,
	card setupCard,
	stdin *os.File,
	out, diagnostics io.Writer,
) (setupMachineOutcome, error) {
	summary := buildReplacementSummary(insp, scopeString(p.scope), targetReg.Server, targetReg.Connector, targetReg.Workdir, insp.requestedHosting)
	if err := i.confirmState(ctx, summary); err != nil {
		return setupMachineOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return setupMachineOutcome{}, mapSetupContextError(err)
	}
	if err := i.preflightReplacement(ctx, insp.requestedMode, insp.priorSnap, plan); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return setupMachineOutcome{}, mapSetupContextError(ctxErr)
		}
		return setupMachineOutcome{}, err
	}
	raw, readErr := readEnrollmentInput(stdin, diagnostics)
	code, parseErr := parseEnrollmentCode(raw)
	if readErr != nil || parseErr != nil {
		return setupMachineOutcome{}, &clikit.ExitError{Code: clikit.ExitDataErr, Err: errors.New(setupHint)}
	}
	if err := i.verifyNoSetupDrift(ctx, insp, p.foreground); err != nil {
		return setupMachineOutcome{}, err
	}
	return i.redeemAndStageReplacement(ctx, insp, p, targetReg, plan, code, card, out, diagnostics)
}

func (i *installation) preflightReplacement(ctx context.Context, requestedMode hostingMode, priorSnap service.Snapshot, plan service.Command) error {
	if err := i.check(ctx); err != nil {
		return clikit.ConfigWithHint("credential store unavailable", credentialUnavailableHint())
	}
	if !i.hosting.nonSystemd || requestedMode == hostingModeSystemd {
		if err := i.manage(plan.Replacing(priorSnap), ctx, i.launcher, io.Discard); err != nil {
			return clikit.ConfigWithHint(err.Error(), codeUnusedSvcHint)
		}
	}
	if i.hosting.nonSystemd {
		rtRoot, _, err := openRuntimeRoot(i.root, true)
		if err != nil {
			return clikit.ConfigWithHint(err.Error(), "your setup code was not used. Check permissions on the service directory.")
		}
		_ = rtRoot.Close()
	}
	return nil
}

func (i *installation) verifyNoSetupDrift(ctx context.Context, insp setupInspection, foreground bool) error {
	if err := ctx.Err(); err != nil {
		return mapSetupContextError(err)
	}
	if !i.valid() {
		return clikit.Configf("registration lock lost before enrollment")
	}
	if err := checkNoActiveUpdate(i.root); err != nil {
		return clikit.ConfigWithHint(err.Error(), codeUnusedUpdateHint)
	}
	cur, err := i.inspectExistingState(ctx, foreground)
	if err != nil {
		return err
	}
	if !inspectionsConsistent(insp, cur) {
		return clikit.ConfigWithHint(
			"local registration or service state changed after confirmation",
			"Your setup code was not used. Re-run setup to inspect and confirm the current state.",
		)
	}
	return nil
}

func inspectionsConsistent(before, after setupInspection) bool {
	if before.hasReg != after.hasReg || (before.hasReg && before.prevReg != after.prevReg) {
		return false
	}
	if before.hasPrior != after.hasPrior || (before.hasPrior && !before.priorRec.equal(after.priorRec)) {
		return false
	}
	if before.hasOldVersion != after.hasOldVersion || before.oldVersion != after.oldVersion {
		return false
	}
	if before.inv.Count() != after.inv.Count() {
		return false
	}
	return hostingInspectionsConsistent(before, after)
}

func hostingInspectionsConsistent(before, after setupInspection) bool {
	if before.requestedMode != after.requestedMode || before.requestedHosting != after.requestedHosting {
		return false
	}
	if before.priorSnap.State != after.priorSnap.State ||
		before.priorSnap.Launcher != after.priorSnap.Launcher ||
		before.priorSnap.WorkspaceID != after.priorSnap.WorkspaceID {
		return false
	}
	return before.priorHosting.mode == after.priorHosting.mode && before.priorState == after.priorState
}

func isConfirmedExchangeRefusal(err error) bool {
	if errors.Is(err, errEnrollmentRefused) {
		return true
	}
	pe, ok := errors.AsType[*pairingExchangeError](err)
	return ok && pe.failure.outcome == pairingOutcomeRejected
}

func (i *installation) redeemAndStageReplacement(
	ctx context.Context,
	insp setupInspection,
	p pairing,
	targetReg registration,
	plan service.Command,
	code enrollmentCode,
	card setupCard,
	out, diagnostics io.Writer,
) (setupMachineOutcome, error) {
	staged := setupReplacementRecord{
		Schema:             setupReplacementSchema,
		Previous:           buildPreviousRecord(insp.prevReg, insp.hasReg, insp.hasOldVersion),
		RequestedServer:    targetReg.Server,
		RequestedConnector: targetReg.Connector,
		RequestedWorkdir:   targetReg.Workdir,
		RequestedScope:     scopeString(p.scope),
		RequestedHosting:   insp.requestedHosting,
	}
	if err := i.writeReplacement(staged); err != nil {
		return setupMachineOutcome{}, err
	}
	receipt, err := code.redeem(ctx, newPairingClient(targetReg.Server, newTransport), p.name, p.scope)
	if err != nil {
		return setupMachineOutcome{}, i.handleReplacementRedeemError(insp, targetReg, err)
	}
	newTarget, err := i.validateAndSaveReplacementCredential(ctx, insp, &staged, targetReg, p.scope, receipt)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	newReg := targetReg
	newReg.Workspace = receipt.GetWorkspaceId()
	card.name = workspaceLabel(receipt.GetWorkspaceName(), newReg.Workspace)
	card.mode = insp.requestedMode
	rc := replacementContext{
		staged:        staged,
		newReg:        newReg,
		newTarget:     newTarget,
		plan:          plan,
		requestedMode: insp.requestedMode,
		priorSnap:     insp.priorSnap,
		priorHosting:  insp.priorHosting,
		priorRunning:  insp.priorSnap.Running || insp.priorState == instanceStateRunning,
		oldReg:        insp.prevReg,
		hasOldReg:     insp.hasReg,
		oldTarget:     insp.oldTarget,
		oldVersion:    insp.oldVersion,
		hasOldVersion: insp.hasOldVersion,
		tenantID:      strings.TrimSpace(receipt.GetTenantId()),
		ownerScope:    receipt.GetOwnerScope(),
		card:          card,
	}
	return i.handoffAndActivateReplacement(ctx, rc, out, diagnostics)
}

func (i *installation) handleReplacementRedeemError(insp setupInspection, targetReg registration, cause error) error {
	if isConfirmedExchangeRefusal(cause) && i.valid() {
		if insp.hasPrior {
			if i.writeReplacement(insp.priorRec) == nil {
				return cause
			}
		} else if i.removeReplacement() == nil {
			return cause
		}
	}
	return i.uncertainReplacementExchange(targetReg, cause)
}

func (i *installation) uncertainReplacementExchange(r registration, cause error) error {
	msg := "replacement registration was not confirmed. Do not repeat the setup command."
	code := clikit.ExitUnavailable
	if pe, ok := errors.AsType[*pairingExchangeError](cause); ok {
		if tag := pe.failure.tag(); tag != "" {
			msg = fmt.Sprintf("replacement registration was not confirmed %s. Do not repeat the setup command.", tag)
		}
		if pe.code != 0 {
			code = pe.code
		}
	}
	return &clikit.ExitError{Code: code, Err: clikit.ConfigWithHint(
		msg,
		fmt.Sprintf("The existing local registration and service were not changed. "+
			"The server may have issued a new credential; check Settings > Workspaces on %s and revoke any unexpected workspace before trying again.", r.Server),
	)}
}

func (i *installation) validateAndSaveReplacementCredential(
	ctx context.Context,
	insp setupInspection,
	staged *setupReplacementRecord,
	targetReg registration,
	requestedScope workspacev1.WorkspaceOwnerScope,
	receipt *workspacev1.RedeemConnectTokenResponse,
) (vault.Target, error) {
	newWS := receipt.GetWorkspaceId()
	newTarget, err := i.validateReplacementReceipt(insp, targetReg, requestedScope, receipt)
	if err != nil {
		staged.NewWorkspaceID = newWS
		staged.CredentialSaved = false
		_ = i.writeReplacement(*staged)
		return vault.Target{}, err
	}
	staged.NewWorkspaceID = newWS
	staged.CredentialSaved = false
	if writeErr := i.writeReplacement(*staged); writeErr != nil {
		return vault.Target{}, clikit.Configf(
			"could not record the issued replacement workspace %s. The existing local registration was not changed; revoke %s in Settings > Workspaces before trying again.",
			newWS, newWS,
		)
	}
	token := receipt.GetCredentialToken()
	if saveErr := i.save(newTarget, ctx, token); saveErr != nil {
		return vault.Target{}, clikit.Configf(
			"could not confirm that the new credential for %s was saved. The existing local registration and service were not changed; revoke %s in Settings > Workspaces before trying again.",
			newWS, newWS,
		)
	}
	loaded, loadErr := i.load(newTarget, ctx)
	if loadErr != nil || loaded != token {
		return vault.Target{}, clikit.Configf(
			"could not verify the saved credential for %s. The existing local registration and service were not changed; revoke %s in Settings > Workspaces before trying again.",
			newWS, newWS,
		)
	}
	staged.CredentialSaved = true
	if writeErr := i.writeReplacement(*staged); writeErr != nil {
		return vault.Target{}, clikit.Configf(
			"saved the new credential for %s locally, but could not record staged replacement progress. The existing local registration and service were not changed.",
			newWS,
		)
	}
	return newTarget, nil
}

func (i *installation) validateReplacementReceipt(
	insp setupInspection,
	targetReg registration,
	requestedScope workspacev1.WorkspaceOwnerScope,
	receipt *workspacev1.RedeemConnectTokenResponse,
) (vault.Target, error) {
	newWS := receipt.GetWorkspaceId()
	if gotScope := receipt.GetOwnerScope(); gotScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED && gotScope != requestedScope {
		return vault.Target{}, clikit.Configf(
			"server returned an unexpected workspace scope for %s. The existing local registration was not changed; revoke %s in Settings > Workspaces.",
			newWS, newWS,
		)
	}
	if insp.hasReg && insp.prevReg.Workspace != "" && newWS == insp.prevReg.Workspace {
		return vault.Target{}, clikit.Configf(
			"server returned the existing workspace ID %s; refusing to overwrite the local credential",
			newWS,
		)
	}
	newTarget, err := vault.NewTarget(targetReg.Connector, newWS)
	if err != nil {
		return vault.Target{}, clikit.Configf("server returned an invalid workspace target for %s", newWS)
	}
	if _, exists := insp.inv.Lookup(newTarget); exists {
		return vault.Target{}, clikit.Configf(
			"a local credential already exists for %s; refusing to overwrite it. The existing local registration was not changed.",
			newWS,
		)
	}
	if err = ensureFreshWorkspaceStateDir(i.root, newWS, i.hosting.checkLock); err != nil {
		return vault.Target{}, clikit.Configf(
			"state directory for new workspace %s is not clean. The existing local registration was not changed; revoke %s in Settings > Workspaces.",
			newWS, newWS,
		)
	}
	return newTarget, nil
}

func ensureFreshWorkspaceStateDir(
	serviceRoot *os.Root,
	workspaceID string,
	checkLock func(string) (lockProbeState, uint64, uint64, error),
) error {
	info, err := serviceRoot.Lstat(workspaceID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return store.ErrNotEmpty
	}
	wsRoot, err := serviceRoot.OpenRoot(workspaceID)
	if err != nil {
		return err
	}
	defer func() { _ = wsRoot.Close() }()
	dir, err := wsRoot.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(3)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || entry.Name() != statelock.FileName {
			return store.ErrNotEmpty
		}
	}
	wsDir, err := canonicalWorkspaceStateDir(serviceRoot.Name(), workspaceID)
	if err != nil {
		return err
	}
	st, _, _, lockErr := checkLock(wsDir)
	if lockErr != nil || st != lockProbeFree {
		return statelock.ErrHeld
	}
	return nil
}

func (i *installation) handoffAndActivateReplacement(
	ctx context.Context,
	rc replacementContext,
	out, diagnostics io.Writer,
) (setupMachineOutcome, error) {
	if !i.valid() {
		return setupMachineOutcome{}, i.resumeReplacementError("registration lock lost before handoff", rc.staged.NewWorkspaceID)
	}
	if err := checkNoActiveUpdate(i.root); err != nil {
		return setupMachineOutcome{}, i.resumeReplacementError(err.Error(), rc.staged.NewWorkspaceID)
	}
	releaseWOld, err := i.handoffOldInstance(ctx, rc)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	defer releaseWOld()

	if !rc.alreadyPublished {
		if err = i.publishNewRegistration(ctx, rc, releaseWOld); err != nil {
			return setupMachineOutcome{}, err
		}
	}
	if i.hosting.nonSystemd && rc.requestedMode == hostingModeForeground {
		if fgErr := i.activateForegroundReplacement(ctx, rc, releaseWOld, out, diagnostics); fgErr != nil {
			return setupMachineOutcome{}, fgErr
		}
		return setupMachineOutcome{
			server:               rc.newReg.Server,
			connector:            rc.newReg.Connector,
			workspaceID:          rc.newReg.Workspace,
			tenantID:             rc.tenantID,
			ownerScope:           rc.ownerScope,
			wasReplacement:       true,
			wasResumeReplacement: rc.isResume,
			wasForeground:        true,
		}, nil
	}
	online, err := i.activateBackgroundReplacement(ctx, rc)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	rc.card.online = online
	i.finalizeReplacementCleanup(ctx, rc, out, diagnostics)
	return setupMachineOutcome{
		server:                rc.newReg.Server,
		connector:             rc.newReg.Connector,
		workspaceID:           rc.newReg.Workspace,
		tenantID:              rc.tenantID,
		ownerScope:            rc.ownerScope,
		machineOnline:         rc.card.online,
		wasReplacement:        true,
		wasResumeReplacement:  rc.isResume,
		wasForeground:         false,
		stagedCleanupComplete: i.stagedCleanupComplete(),
		serviceDir:            i.root.Name(),
	}, nil
}

func (i *installation) handoffOldInstance(ctx context.Context, rc replacementContext) (func(), error) {
	if !rc.alreadyPublished {
		if err := i.stopVerifiedOldService(ctx, rc); err != nil {
			return nil, i.resumeReplacementError(err.Error(), rc.staged.NewWorkspaceID)
		}
	}
	if !rc.hasOldReg || rc.oldReg.Workspace == "" {
		return func() {}, nil
	}
	wait := !rc.alreadyPublished && rc.priorRunning
	wOld, err := i.acquireReplacementOldLock(ctx, rc.oldReg.Workspace, wait)
	if err != nil {
		return nil, i.resumeReplacementError(
			"previous workspace lock is still held; refusing to publish the new registration",
			rc.staged.NewWorkspaceID,
		)
	}
	return sync.OnceFunc(func() {
		_ = wOld.Release()
	}), nil
}

func (i *installation) stopVerifiedOldService(ctx context.Context, rc replacementContext) error {
	if !i.hosting.nonSystemd {
		return i.unregisterVerifiedSnapshot(ctx, rc.priorSnap)
	}
	switch rc.priorHosting.mode {
	case hostingModeUnmanaged:
		return nil
	case hostingModeSystemd:
		if err := i.unregisterVerifiedSnapshot(ctx, rc.priorSnap); err != nil {
			return err
		}
		return removeHostingRecord(i.root)
	case hostingModeDetached:
		if err := i.stopDetachedHosting(ctx, rc.priorHosting); err != nil {
			return err
		}
		if err := removeProcessRecord(i.root); err != nil {
			return err
		}
		return removeHostingRecord(i.root)
	case hostingModeForeground:
		state, _, err := i.inspectResolved(ctx, rc.priorHosting)
		if err != nil || state != instanceStateStopped {
			return clikit.Configf("foreground daemon is active; stop it before replacing the registration")
		}
		if err := removeProcessRecord(i.root); err != nil {
			return err
		}
		return removeHostingRecord(i.root)
	default:
		return clikit.Configf("cannot stop unrecognized existing hosting mode")
	}
}

func (i *installation) unregisterVerifiedSnapshot(ctx context.Context, snap service.Snapshot) error {
	if snap.State != service.SnapshotOwned {
		return nil
	}
	if err := i.manage(snap.Unregister(), ctx, i.launcher, io.Discard); err != nil {
		return err
	}
	if err := i.manage(service.CheckAbsent(), ctx, i.launcher, io.Discard); err != nil {
		return err
	}
	return nil
}

func (i *installation) acquireReplacementOldLock(ctx context.Context, oldWorkspace string, wait bool) (*statelock.Lock, error) {
	wsDir, err := canonicalWorkspaceStateDir(i.root.Name(), oldWorkspace)
	if err != nil {
		return nil, err
	}
	lock, err := acquireWorkspaceLockOnce(i.root, oldWorkspace, wsDir)
	if err == nil || !wait || !errors.Is(err, statelock.ErrHeld) {
		return lock, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, i.hosting.stopTimeout())
	defer cancel()
	ticker := time.NewTicker(i.hosting.stopInterval())
	defer ticker.Stop()
	for {
		select {
		case <-waitCtx.Done():
			return nil, statelock.ErrHeld
		case <-ticker.C:
			lock, err = acquireWorkspaceLockOnce(i.root, oldWorkspace, wsDir)
			if err == nil || !errors.Is(err, statelock.ErrHeld) {
				return lock, err
			}
		}
	}
}

func acquireWorkspaceLockOnce(serviceRoot *os.Root, workspaceID, wsDir string) (*statelock.Lock, error) {
	if mkErr := serviceRoot.Mkdir(workspaceID, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
		return nil, clikit.Configf("cannot access workspace state directory")
	}
	info, err := serviceRoot.Lstat(workspaceID)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !verifyExclusivePrivateDir(wsDir) {
		return nil, clikit.Configf("unsafe workspace state directory")
	}
	return statelock.Acquire(wsDir)
}

func (i *installation) publishNewRegistration(ctx context.Context, rc replacementContext, releaseWOld func()) error {
	if i.installMeta != nil {
		if err := i.writeInstallation(*i.installMeta); err != nil {
			releaseWOld()
			restored := i.tryRestoreOldService(ctx, rc)
			return i.publishFailureError("cannot save installation metadata", rc.staged.NewWorkspaceID, restored, false)
		}
	}
	if err := i.write(rc.newReg); err != nil {
		got, ok, readErr := i.read()
		if readErr == nil && ok && got == rc.newReg {
			return i.publishFailureError(
				"registration file was updated to the new workspace, but durability sync failed",
				rc.staged.NewWorkspaceID, false, true,
			)
		}
		restored := false
		if readErr == nil && ok && rc.hasOldReg && got == rc.oldReg {
			releaseWOld()
			restored = i.tryRestoreOldService(ctx, rc)
		}
		return i.publishFailureError("could not durably write the new registration", rc.staged.NewWorkspaceID, restored, false)
	}
	if rc.hasOldReg {
		if freezeErr := freezeOwnerContextForTargetChange(
			i.root.Name(),
			rc.oldReg.Server,
			rc.oldReg.Connector,
			rc.newReg.Server,
			rc.newReg.Connector,
		); freezeErr != nil {
			return i.resumeReplacementError("could not freeze previous owner link binding for new target", rc.staged.NewWorkspaceID)
		}
	}
	return nil
}

func (i *installation) tryRestoreOldService(ctx context.Context, rc replacementContext) bool {
	if !rc.hasOldReg || rc.oldReg.Workspace == "" || rc.oldReg.legacyNoFilesDisabled || !rc.hasOldVersion {
		return false
	}
	if !rc.priorRunning && rc.priorSnap.State != service.SnapshotOwned && rc.priorHosting.mode != hostingModeDetached {
		return false
	}
	plan, err := i.prepare(rc.oldReg)
	if err != nil {
		return false
	}
	if !i.hosting.nonSystemd {
		return i.activate(ctx, rc.oldReg, plan, registerCommand) == nil
	}
	switch rc.priorHosting.mode {
	case hostingModeSystemd:
		if i.activate(ctx, rc.oldReg, plan, registerCommand) != nil {
			return false
		}
		return i.writeSystemdHosting(rc.oldReg) == nil
	case hostingModeDetached:
		return i.launchDetached(ctx, rc.oldReg) == nil
	default:
		return false
	}
}

func (i *installation) publishFailureError(reason, newWorkspaceID string, restoredOld, publishedNew bool) error {
	cmd := i.launcherCommand()
	var detail string
	switch {
	case publishedNew:
		detail = fmt.Sprintf("Both credentials remain saved locally. Resume activation without a new code:\n  %s setup --resume-replacement %s", cmd, newWorkspaceID)
	case restoredOld:
		detail = fmt.Sprintf("The previous service was restored and both credentials remain saved locally. Resume replacement without a new code:\n  %s setup --resume-replacement %s", cmd, newWorkspaceID)
	default:
		detail = fmt.Sprintf("Both credentials remain saved locally and the old credential was not removed. Resume replacement without a new code:\n  %s setup --resume-replacement %s", cmd, newWorkspaceID)
	}
	return clikit.ConfigWithHint(reason, detail)
}

func (i *installation) resumeReplacementError(reason, newWorkspaceID string) error {
	cmd := i.launcherCommand()
	hint := fmt.Sprintf(
		"The new credential for %s is saved locally and the previous credential was not removed. "+
			"Resolve the local service issue, then resume without a new code:\n  %s setup --resume-replacement %s",
		newWorkspaceID, cmd, newWorkspaceID,
	)
	return clikit.ConfigWithHint(reason, hint)
}

func (i *installation) activateBackgroundReplacement(ctx context.Context, rc replacementContext) (bool, error) {
	if i.hosting.nonSystemd && rc.requestedMode == hostingModeDetached {
		return i.activateDetachedReplacement(ctx, rc)
	}
	activatePlan := rc.plan
	if rc.alreadyPublished && rc.priorSnap.State == service.SnapshotOwned {
		activatePlan = rc.plan.Replacing(rc.priorSnap)
	}
	online, err := i.startAndConfirm(ctx, rc.newReg, func() error {
		if actErr := i.activate(ctx, rc.newReg, activatePlan, registerCommand); actErr != nil {
			return actErr
		}
		if i.hosting.nonSystemd {
			return i.writeSystemdHosting(rc.newReg)
		}
		return nil
	})
	if err != nil {
		return false, i.activationFailureError(err, rc.staged.NewWorkspaceID)
	}
	return online, nil
}

func (i *installation) activateDetachedReplacement(ctx context.Context, rc replacementContext) (bool, error) {
	if rc.alreadyPublished && rc.priorHosting.mode == hostingModeDetached {
		if st, _, err := i.inspectResolved(ctx, rc.priorHosting); err == nil && st == instanceStateRunning {
			if stopErr := i.stopDetachedHosting(ctx, rc.priorHosting); stopErr != nil {
				return false, i.resumeReplacementError(stopErr.Error(), rc.staged.NewWorkspaceID)
			}
		}
	}
	online, err := i.startAndConfirm(ctx, rc.newReg, func() error {
		return i.launchDetached(ctx, rc.newReg)
	})
	if err != nil {
		return false, i.activationFailureError(err, rc.staged.NewWorkspaceID)
	}
	return online, nil
}

func (i *installation) activationFailureError(err error, newWorkspaceID string) error {
	cmd := i.launcherCommand()
	hint := fmt.Sprintf(
		"Your new registration and credential for %s are saved locally; the previous credential was retained. "+
			"Fix the service issue, then resume activation without a new code:\n  %s setup --resume-replacement %s\n  %s daemon register",
		newWorkspaceID, cmd, newWorkspaceID, cmd,
	)
	return clikit.ConfigWithHint(err.Error(), hint)
}

func (i *installation) activateForegroundReplacement(
	ctx context.Context,
	rc replacementContext,
	releaseWOld func(),
	out, diagnostics io.Writer,
) error {
	releaseWOld()
	i.foregroundOnFirstOnline = i.makeForegroundCleanupCallback(ctx, rc, diagnostics)
	defer func() { _ = i.takeForegroundOnFirstOnline() }()
	return i.activateSetupForeground(ctx, rc.newReg, rc.newTarget, rc.card, out, diagnostics)
}

func (i *installation) makeForegroundCleanupCallback(
	parentCtx context.Context,
	rc replacementContext,
	diagnostics io.Writer,
) func() {
	launcher := i.launcher
	serviceDir := i.root.Name()
	removeFn := i.removeCredentialIfUnchanged
	if removeFn == nil {
		removeFn = removeVaultCredentialIfUnchanged
	}
	return sync.OnceFunc(func() {
		runForegroundDeferredCleanup(parentCtx, launcher, serviceDir, rc, removeFn, diagnostics)
	})
}

func runForegroundDeferredCleanup(
	parentCtx context.Context,
	launcher, serviceDir string,
	rc replacementContext,
	removeFn func(context.Context, vault.Target, vault.Version) error,
	diagnostics io.Writer,
) {
	local, err := openInstallation(launcher, serviceDir)
	if err != nil {
		writeCleanupWarning(diagnostics, rc.oldReg.Workspace, "could not acquire registration lock")
		return
	}
	defer local.close()
	gotReg, ok, err := local.read()
	if err != nil || !ok || gotReg != rc.newReg {
		return
	}
	gotRec, recOK, recErr := local.readReplacement()
	if recErr != nil || !recOK || gotRec.NewWorkspaceID != rc.newReg.Workspace {
		return
	}
	if !rc.hasOldVersion || rc.oldReg.Workspace == "" {
		_ = local.removeReplacement()
		return
	}
	if err = removeOldCredUnderLock(parentCtx, local, rc, removeFn); err != nil {
		gotRec.OldCleanupPending = true
		_ = local.writeReplacement(gotRec)
		writeCleanupWarning(diagnostics, rc.oldReg.Workspace, err.Error())
		return
	}
	_ = local.removeReplacement()
}

func removeOldCredUnderLock(
	parentCtx context.Context,
	local *installation,
	rc replacementContext,
	removeFn func(context.Context, vault.Target, vault.Version) error,
) error {
	if rc.oldTarget == rc.newTarget || rc.oldReg.Workspace == rc.newReg.Workspace {
		return errors.New("refusing to remove the active replacement credential")
	}
	oldStateDir, err := canonicalWorkspaceStateDir(local.root.Name(), rc.oldReg.Workspace)
	if err != nil {
		return err
	}
	wOld, err := acquireWorkspaceLockOnce(local.root, rc.oldReg.Workspace, oldStateDir)
	if err != nil {
		return errors.New("previous workspace lock is busy")
	}
	defer func() { _ = wOld.Release() }()
	rmCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), requestTimeout)
	defer cancel()
	return removeFn(rmCtx, rc.oldTarget, rc.oldVersion)
}

func writeCleanupWarning(w io.Writer, oldWorkspace, reason string) {
	if w == nil || oldWorkspace == "" {
		return
	}
	_, _ = fmt.Fprintf(w, "Warning: the new workspace is online, but the previous local credential for %s could not be removed (%s) and may remain locally. Revoke it on the server separately.\n",
		displayValue(oldWorkspace), reason)
}

func (i *installation) finalizeReplacementCleanup(ctx context.Context, rc replacementContext, out, diagnostics io.Writer) {
	if !rc.hasOldVersion || rc.oldTarget == rc.newTarget || rc.oldReg.Workspace == rc.newReg.Workspace {
		_ = i.removeReplacement()
		rc.card.print(out)
		return
	}
	if !rc.card.online {
		rc.staged.OldCleanupPending = true
		_ = i.writeReplacement(rc.staged)
		rc.card.print(out)
		if diagnostics != nil {
			_, _ = fmt.Fprintf(diagnostics, "Note: online confirmation was not received yet, so the previous local credential for %s was retained. Revoke it on the server separately.\n",
				displayValue(rc.oldReg.Workspace))
		}
		return
	}
	got, ok, err := i.read()
	if !i.valid() || err != nil || !ok || got != rc.newReg {
		rc.staged.OldCleanupPending = true
		_ = i.writeReplacement(rc.staged)
		rc.card.print(out)
		writeCleanupWarning(diagnostics, rc.oldReg.Workspace, "registration could not be re-verified")
		return
	}
	if rmErr := i.removeOldCredential(ctx, rc.oldTarget, rc.oldVersion); rmErr != nil {
		rc.staged.OldCleanupPending = true
		_ = i.writeReplacement(rc.staged)
		rc.card.print(out)
		writeCleanupWarning(diagnostics, rc.oldReg.Workspace, rmErr.Error())
		return
	}
	if rmRecErr := i.removeReplacement(); rmRecErr != nil && diagnostics != nil {
		_, _ = fmt.Fprintln(diagnostics, "Warning: could not remove the completed staged replacement record.")
	}
	rc.card.print(out)
}

func (i *installation) resumeReplacementSetup(
	ctx context.Context,
	workspaceID string,
	stdin *os.File,
	out, diagnostics io.Writer,
) (setupMachineOutcome, error) {
	if isPipeStdin(stdin) {
		return setupMachineOutcome{}, clikit.Usagef("cannot pass an enrollment code on stdin with --resume-replacement")
	}
	if !i.valid() {
		return setupMachineOutcome{}, clikit.Configf("unsafe registration lock")
	}
	if err := checkNoActiveUpdate(i.root); err != nil {
		return setupMachineOutcome{}, clikit.ConfigWithHint(err.Error(), "Resolve the pending update before resuming replacement.")
	}
	staged, newTarget, newReg, plan, reqMode, card, err := i.loadResumeCandidate(ctx, workspaceID)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	insp, alreadyPublished, err := i.inspectForResume(ctx, staged, newReg, reqMode)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	summary := buildReplacementSummary(insp, staged.RequestedScope, staged.RequestedServer, staged.RequestedConnector, staged.RequestedWorkdir, staged.RequestedHosting)
	if err = i.confirmState(ctx, summary); err != nil {
		return setupMachineOutcome{}, err
	}
	if err = ctx.Err(); err != nil {
		return setupMachineOutcome{}, mapSetupContextError(err)
	}
	if err = i.preflightReplacement(ctx, reqMode, insp.priorSnap, plan); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return setupMachineOutcome{}, mapSetupContextError(ctxErr)
		}
		return setupMachineOutcome{}, err
	}
	if err := ctx.Err(); err != nil {
		return setupMachineOutcome{}, mapSetupContextError(err)
	}
	if !i.valid() || checkNoActiveUpdate(i.root) != nil {
		return setupMachineOutcome{}, clikit.Configf("local registration or update state changed after confirmation")
	}
	rc := buildResumeContext(staged, newReg, newTarget, plan, reqMode, insp, alreadyPublished, card)
	return i.handoffAndActivateReplacement(ctx, rc, out, diagnostics)
}

func mapSetupContextError(err error) error {
	if errors.Is(err, context.Canceled) {
		return &clikit.ExitError{Code: exitCodeInterrupted, Err: context.Canceled}
	}
	return err
}

func (i *installation) loadResumeCandidate(
	ctx context.Context,
	workspaceID string,
) (setupReplacementRecord, vault.Target, registration, service.Command, hostingMode, setupCard, error) {
	staged, hasPrior, err := i.readReplacement()
	if err != nil {
		return setupReplacementRecord{}, vault.Target{}, registration{}, service.Command{}, "", setupCard{}, err
	}
	if !hasPrior || staged.NewWorkspaceID != workspaceID || !staged.CredentialSaved {
		return setupReplacementRecord{}, vault.Target{}, registration{}, service.Command{}, "", setupCard{},
			clikit.Configf("no saved staged replacement candidate matches workspace %s", workspaceID)
	}
	newTarget, err := vault.NewTarget(staged.RequestedConnector, staged.NewWorkspaceID)
	if err != nil {
		return setupReplacementRecord{}, vault.Target{}, registration{}, service.Command{}, "", setupCard{},
			clikit.Configf("staged replacement target is invalid")
	}
	if _, err = i.load(newTarget, ctx); err != nil {
		return setupReplacementRecord{}, vault.Target{}, registration{}, service.Command{}, "", setupCard{},
			clikit.Configf("staged replacement credential for %s is missing or unreadable in the local store", workspaceID)
	}
	reqMode, err := resolveResumeHostingMode(staged.RequestedHosting, i.hosting.nonSystemd)
	if err != nil {
		return setupReplacementRecord{}, vault.Target{}, registration{}, service.Command{}, "", setupCard{}, err
	}
	newReg := registration{
		Server:    staged.RequestedServer,
		Connector: staged.RequestedConnector,
		Workspace: staged.NewWorkspaceID,
		Workdir:   staged.RequestedWorkdir,
	}
	plan, err := i.prepare(newReg)
	if err != nil {
		return setupReplacementRecord{}, vault.Target{}, registration{}, service.Command{}, "", setupCard{}, err
	}
	scope := workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER
	if staged.RequestedScope == scopeTenantValue {
		scope = workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	}
	card, err := newSetupCard(newReg.Workdir, scope)
	if err != nil {
		return setupReplacementRecord{}, vault.Target{}, registration{}, service.Command{}, "", setupCard{}, err
	}
	card.name = newReg.Workspace
	card.mode = reqMode
	return staged, newTarget, newReg, plan, reqMode, card, nil
}

func resolveResumeHostingMode(requested string, nonSystemd bool) (hostingMode, error) {
	if !nonSystemd {
		if requested != platformDefaultHostingMode() {
			return "", clikit.Configf("staged replacement hosting mode %q is not supported on this platform", requested)
		}
		return hostingModeSystemd, nil
	}
	switch hostingMode(requested) {
	case hostingModeSystemd, hostingModeDetached, hostingModeForeground:
		return hostingMode(requested), nil
	default:
		return "", clikit.Configf("staged replacement hosting mode %q is invalid", requested)
	}
}

func (i *installation) inspectForResume(
	ctx context.Context,
	staged setupReplacementRecord,
	newReg registration,
	reqMode hostingMode,
) (setupInspection, bool, error) {
	insp, err := i.inspectExistingState(ctx, reqMode == hostingModeForeground)
	if err != nil {
		return setupInspection{}, false, err
	}
	if i.hosting.nonSystemd && reqMode != hostingModeForeground && insp.requestedMode != reqMode {
		return setupInspection{}, false, clikit.Configf(
			"requested hosting mode %s is unavailable (detected %s); refusing to switch hosting mode while resuming",
			reqMode, insp.requestedMode,
		)
	}
	alreadyPublished := insp.hasReg && insp.prevReg == newReg && !insp.prevReg.legacyNoFilesDisabled
	if !alreadyPublished && !matchesStagedPrevious(staged.Previous, insp.prevReg, insp.hasReg) {
		return setupInspection{}, false, clikit.Configf(
			"current local registration does not match the staged replacement record; refusing to resume",
		)
	}
	if alreadyPublished {
		insp.oldTarget = vault.Target{}
		insp.oldVersion = vault.Version{}
		insp.hasOldVersion = false
		if staged.Previous != nil && staged.Previous.Workspace != "" && staged.Previous.HasCredential {
			if oldTarget, tErr := vault.NewTarget(staged.Previous.Connector, staged.Previous.Workspace); tErr == nil {
				insp.oldTarget = oldTarget
				insp.oldVersion, insp.hasOldVersion = insp.inv.Lookup(oldTarget)
			}
		}
	}
	return insp, alreadyPublished, nil
}

func matchesStagedPrevious(prev *replacementPreviousRecord, cur registration, hasCur bool) bool {
	if prev == nil {
		return !hasCur
	}
	return hasCur && cur == prev.toRegistration()
}

func buildResumeContext(
	staged setupReplacementRecord,
	newReg registration,
	newTarget vault.Target,
	plan service.Command,
	reqMode hostingMode,
	insp setupInspection,
	alreadyPublished bool,
	card setupCard,
) replacementContext {
	var oldReg registration
	hasOldReg := false
	if staged.Previous != nil {
		oldReg = staged.Previous.toRegistration()
		hasOldReg = true
	}
	return replacementContext{
		staged:           staged,
		newReg:           newReg,
		newTarget:        newTarget,
		plan:             plan,
		requestedMode:    reqMode,
		priorSnap:        insp.priorSnap,
		priorHosting:     insp.priorHosting,
		priorRunning:     insp.priorSnap.Running || insp.priorState == instanceStateRunning,
		oldReg:           oldReg,
		hasOldReg:        hasOldReg,
		oldTarget:        insp.oldTarget,
		oldVersion:       insp.oldVersion,
		hasOldVersion:    insp.hasOldVersion,
		alreadyPublished: alreadyPublished,
		isResume:         true,
		card:             card,
	}
}
