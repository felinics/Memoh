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
	"strings"
	"sync"
	"time"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/ownerauth"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/internal/statelock"
	"github.com/felinics/memoh/v2/daemon/internal/store"
	"github.com/felinics/memoh/v2/daemon/owneripc"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	setupReplacementFile      = "setup-replacement.json"
	setupReplacementSchema    = 1
	maxReplacementRecordBytes = 16 << 10

	hostingNoneLabel     = "none"
	scopeUserValue       = "user"
	scopeTenantValue     = "tenant"
	codeUnusedUpdateHint = "your setup code was not used. Resolve the pending update before running setup."
	codeUnusedSvcHint    = "your setup code was not used. Check the background service and try again."
)

type replacementPreviousRecord struct {
	Server             string `json:"server"`
	Connector          string `json:"connector"`
	Workspace          string `json:"workspace_id"`
	Workdir            string `json:"workdir"`
	TenantID           string `json:"tenant_id,omitempty"`
	OwnerScope         string `json:"owner_scope,omitempty"`
	NoFiles            bool   `json:"no_files,omitzero"`
	HasCredential      bool   `json:"has_credential,omitzero"`
	NativeCredentialID string `json:"native_credential_id,omitempty"`
	NativeLinkTenantID string `json:"native_link_tenant_id,omitempty"`
}

type setupReplacementRecord struct {
	portalCheckpoint
	Schema             int                        `json:"schema"`
	Previous           *replacementPreviousRecord `json:"previous,omitzero"`
	AttemptID          string                     `json:"attempt_id,omitempty"`
	RequestedServer    string                     `json:"requested_server"`
	RequestedConnector string                     `json:"requested_connector"`
	RequestedWorkdir   string                     `json:"requested_workdir"`
	RequestedScope     string                     `json:"requested_scope"`
	RequestedHosting   string                     `json:"requested_hosting"`
	NewWorkspaceID     string                     `json:"new_workspace_id,omitempty"`
	NewTenantID        string                     `json:"new_tenant_id,omitempty"`
	NewOwnerScope      string                     `json:"new_owner_scope,omitempty"`
	ReceiptConfirmed   bool                       `json:"receipt_confirmed,omitzero"`
	CredentialSaved    bool                       `json:"credential_saved,omitzero"`
	OldBindingFrozen   bool                       `json:"old_binding_frozen,omitzero"`
	OldCleanupPending  bool                       `json:"old_cleanup_pending,omitzero"`
}

type ownerBindingSnapshot struct {
	teamID            string
	contextGeneration uint64
	hasState          bool
	mode              owneripc.Mode
	userID            string
	sessionID         string
	server            string
	connector         string
	hasBinding        bool
	binding           ownerauth.LinkBinding
}

type setupInspection struct {
	prevReg             registration
	hasReg              bool
	priorRec            setupReplacementRecord
	hasPrior            bool
	pendingEnroll       pendingEnrollmentRecord
	hasPendingEnroll    bool
	ownerSnap           ownerBindingSnapshot
	oldNativeBinding    *ownerauth.LinkBinding
	priorSnap           service.Snapshot
	priorHosting        resolvedHosting
	priorState          instanceCheckState
	currentHostingLabel string
	requestedMode       hostingMode
	requestedHosting    string
	needsReplace        bool
}

type replacementContext struct {
	staged            setupReplacementRecord
	newReg            registration
	plan              service.Command
	requestedMode     hostingMode
	priorSnap         service.Snapshot
	priorHosting      resolvedHosting
	priorRunning      bool
	oldReg            registration
	hasOldReg         bool
	expectedOwnerSnap *ownerBindingSnapshot
	oldNativeBinding  *frozenOwnerBinding
	alreadyPublished  bool
	isResume          bool
	tenantID          string
	ownerScope        workspacev1.WorkspaceOwnerScope
	card              setupCard
}

func (p replacementPreviousRecord) toRegistration() registration {
	return registration{
		Server:                p.Server,
		Connector:             p.Connector,
		Workspace:             p.Workspace,
		Workdir:               p.Workdir,
		TenantID:              p.TenantID,
		OwnerScope:            p.OwnerScope,
		legacyNoFilesDisabled: p.NoFiles,
	}
}

func buildPreviousRecord(r registration, hasReg bool) *replacementPreviousRecord {
	if !hasReg {
		return nil
	}
	return &replacementPreviousRecord{
		Server:     r.Server,
		Connector:  r.Connector,
		Workspace:  r.Workspace,
		Workdir:    r.Workdir,
		TenantID:   r.TenantID,
		OwnerScope: r.OwnerScope,
		NoFiles:    r.legacyNoFilesDisabled,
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
	if !r.validReceiptFields() {
		return false
	}
	if r.OldCleanupPending && (r.Previous == nil || r.Previous.Workspace == "") {
		return false
	}
	return validReplacementPrevious(r.Previous)
}

func (r setupReplacementRecord) validReceiptFields() bool {
	if r.AttemptID != "" && !validAttemptID(r.AttemptID) {
		return false
	}
	if (r.ReceiptConfirmed || r.CredentialSaved) && r.NewWorkspaceID == "" {
		return false
	}
	if r.NewWorkspaceID != "" {
		if wsID, err := wspub.ParseWorkspaceID(r.NewWorkspaceID); err != nil || wsID.String() != r.NewWorkspaceID {
			return false
		}
	}
	if r.NewTenantID != "" && (displayValue(r.NewTenantID) != r.NewTenantID || containsConfirmationSecret(r.NewTenantID)) {
		return false
	}
	return r.NewOwnerScope == "" || validReplacementScope(r.NewOwnerScope)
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
		containsConfirmationSecret(prev.Workspace) || containsConfirmationSecret(prev.Workdir) ||
		containsConfirmationSecret(prev.TenantID) || containsConfirmationSecret(prev.NativeCredentialID) ||
		containsConfirmationSecret(prev.NativeLinkTenantID) {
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

func (i *installation) inspectServiceState(ctx context.Context) (service.Snapshot, error) {
	if i.inspectService != nil {
		return i.inspectService(ctx, i.launcher)
	}
	return service.Inspect(ctx, i.launcher)
}

func (i *installation) resumeSetup(ctx context.Context, p pairing, stdin *os.File, out, diagnostics io.Writer) (*installation, setupMachineOutcome, error) {
	if handled, err := i.resumePortal(ctx, p, stdin, out, diagnostics); handled || err != nil {
		return i, setupMachineOutcome{portal: handled}, mapSetupContextError(err)
	}
	if p.authorization == nil && !isPipeStdin(stdin) {
		if err := i.confirmLegacyResume(ctx); err != nil {
			return i, setupMachineOutcome{}, err
		}
	}
	if p.resumeEnrollment {
		return i.resumeEnrollmentSetup(ctx, stdin, out, diagnostics)
	}
	return i.resumeReplacementSetup(ctx, p.resumeReplacement, stdin, out, diagnostics)
}

func (i *installation) setupFlow(ctx context.Context, p pairing, stdin *os.File, out, diagnostics io.Writer) (*installation, setupMachineOutcome, error) {
	if p.resumeEnrollment || p.resumeReplacement != "" {
		return i.resumeSetup(ctx, p, stdin, out, diagnostics)
	}
	insp, targetReg, plan, card, err := i.inspectForSetup(ctx, p)
	if err != nil {
		return i, setupMachineOutcome{}, err
	}
	if insp.hasPrior && insp.priorRec.PortalMode != "" || insp.hasPendingEnroll && insp.pendingEnroll.PortalMode != "" {
		return i, setupMachineOutcome{}, clikit.Configf("finish the interrupted portal setup with --resume-enrollment or --resume-replacement before starting another")
	}
	if !insp.needsReplace {
		return i.runFreshSetup(ctx, insp, plan, targetReg, p, card, stdin, out, diagnostics)
	}
	return i.executeReplacementSetup(ctx, insp, p, targetReg, plan, card, stdin, out, diagnostics)
}

func (i *installation) runFreshSetup(
	ctx context.Context,
	insp setupInspection,
	plan service.Command,
	r registration,
	p pairing,
	card setupCard,
	stdin *os.File,
	out, diagnostics io.Writer,
) (*installation, setupMachineOutcome, error) {
	card.warn(diagnostics)
	mode := hostingModeSystemd
	var err error
	if i.hosting.nonSystemd {
		mode, err = i.selectSetupHostingMode(ctx, plan, p.foreground)
		if err != nil {
			return i, setupMachineOutcome{}, err
		}
	} else if err = i.manage(plan, ctx, i.launcher, io.Discard); err != nil {
		return i, setupMachineOutcome{}, clikit.ConfigWithHint(err.Error(), codeUnusedSvcHint)
	}
	code, err := readAndParseEnrollment(ctx, stdin, diagnostics)
	if err != nil {
		return i, setupMachineOutcome{}, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return i, setupMachineOutcome{}, mapSetupContextError(ctxErr)
	}
	if !i.valid() {
		return i, setupMachineOutcome{}, clikit.Configf("registration lock lost before enrollment")
	}
	if err = checkNoActiveUpdate(i.root); err != nil {
		return i, setupMachineOutcome{}, clikit.ConfigWithHint(err.Error(), codeUnusedUpdateHint)
	}
	insp.requestedMode = mode
	return i.authorizeAndEnroll(ctx, insp, p, r, plan, code, card, out, diagnostics)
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
	if migErr := i.checkPendingBindingMigration(nil); migErr != nil {
		return setupInspection{}, registration{}, service.Command{}, setupCard{}, migErr
	}
	return insp, targetReg, plan, card, nil
}

func (i *installation) checkPendingBindingMigration(resumeTarget *setupReplacementRecord) error {
	if i == nil || i.root == nil {
		return nil
	}
	mig, hasMig, err := readPendingBindingMigration(i.root.Name())
	if err != nil {
		return clikit.ConfigWithHint(
			"cannot inspect pending workspace binding migration state",
			"Your setup code was not used. Inspect service directory permissions or resolve the pending migration before running setup again.",
		)
	}
	if !hasMig {
		return nil
	}
	if resumeTarget != nil && pendingBindingMigrationMatchesStaged(mig, *resumeTarget) {
		return nil
	}
	return clikit.ConfigWithHint(
		fmt.Sprintf(
			"cannot replace local registration while a previous workspace binding migration (%s -> %s) is still pending",
			displayValue(mig.PreviousWorkspaceID),
			displayValue(mig.TargetWorkspaceID),
		),
		"Your setup code was not used. Resolve the previous migration before replacing again.",
	)
}

func pendingBindingMigrationMatchesStaged(mig pendingBindingMigrationRecord, staged setupReplacementRecord) bool {
	if !staged.OldBindingFrozen || staged.Previous == nil {
		return false
	}
	if staged.NewWorkspaceID == "" || staged.Previous.Workspace == "" || staged.Previous.NativeCredentialID == "" {
		return false
	}
	return mig.TargetWorkspaceID == staged.NewWorkspaceID &&
		sameNormalizedOrigin(mig.TargetServerOrigin, staged.RequestedServer) &&
		sameNormalizedOrigin(mig.TargetConnectorOrigin, staged.RequestedConnector) &&
		mig.PreviousWorkspaceID == staged.Previous.Workspace &&
		mig.PreviousCredentialID == staged.Previous.NativeCredentialID &&
		mig.PreviousLinkTenantID == staged.Previous.NativeLinkTenantID &&
		sameNormalizedOrigin(mig.PreviousServerOrigin, staged.Previous.Server) &&
		sameNormalizedOrigin(mig.PreviousConnectorOrigin, staged.Previous.Connector)
}

// finalizeForegroundLocalReady clears any pending enrollment record while
// local.root and registration lock G are still valid, then closes local to
// release G for the running foreground daemon.
func finalizeForegroundLocalReady(local *installation) error {
	if local.lock == nil {
		// Portal enrollment transferred its checkpoint and released G before startup.
		local.close()
		return nil
	}
	if err := local.removePendingEnrollment(); err != nil {
		return err
	}
	local.close()
	return nil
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
	pendingEnroll, hasPendingEnroll, err := i.readPendingEnrollment()
	if err != nil {
		return setupInspection{}, err
	}
	sum, found, sumErr := ownerauth.ReadStateSummary(i.root.Name())
	if sumErr != nil {
		return setupInspection{}, clikit.ConfigWithHint(
			"cannot inspect existing owner session binding state",
			"Your setup code was not used. Check owner state permissions or run memoh daemon status before trying again.",
		)
	}
	ownerSnap := ownerBindingSnapshot{
		teamID:            sum.TeamID,
		contextGeneration: sum.ContextGeneration,
		hasState:          found,
		mode:              sum.Mode,
		userID:            sum.UserID,
		sessionID:         sum.SessionID,
		server:            sum.Server,
		connector:         sum.Connector,
	}
	var oldNativeBinding *ownerauth.LinkBinding
	if found && sum.LinkBinding != nil {
		cp := *sum.LinkBinding
		oldNativeBinding = &cp
		ownerSnap.hasBinding = true
		ownerSnap.binding = cp
	}
	insp := setupInspection{
		prevReg:          prevReg,
		hasReg:           hasReg,
		priorRec:         priorRec,
		hasPrior:         hasPrior,
		pendingEnroll:    pendingEnroll,
		hasPendingEnroll: hasPendingEnroll,
		ownerSnap:        ownerSnap,
		oldNativeBinding: oldNativeBinding,
	}
	if i.hosting.nonSystemd {
		if err = i.inspectLinuxHostingForSetup(ctx, &insp, foreground); err != nil {
			return setupInspection{}, err
		}
	} else if err = i.inspectPlatformServiceForSetup(ctx, &insp); err != nil {
		return setupInspection{}, err
	}
	insp.needsReplace = hasReg || hasPrior || hasPendingEnroll ||
		insp.priorSnap.State == service.SnapshotOwned ||
		(i.hosting.nonSystemd && insp.priorHosting.mode != hostingModeUnmanaged)
	return insp, nil
}

func (i *installation) inspectPlatformServiceForSetup(ctx context.Context, insp *setupInspection) error {
	insp.requestedMode = hostingModeSystemd
	insp.requestedHosting = platformDefaultHostingMode()
	snap, err := i.inspectServiceState(ctx)
	if err == nil && snap.State == service.SnapshotUnknown {
		err = snap.Err
	}
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		return mapSetupContextError(context.Canceled)
	}
	if err != nil || snap.State == service.SnapshotUnknown {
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
			return "previous local cleanup pending for " + rec.Previous.Workspace
		}
		return "previous local cleanup pending"
	}
	if rec.NewWorkspaceID != "" && rec.ReceiptConfirmed {
		return fmt.Sprintf("staged workspace %s confirmed locally for %s (not activated)", rec.NewWorkspaceID, rec.RequestedConnector)
	}
	if rec.NewWorkspaceID != "" && rec.CredentialSaved {
		return fmt.Sprintf("legacy staged workspace %s for %s (cannot be automatically resumed)", rec.NewWorkspaceID, rec.RequestedConnector)
	}
	if rec.AttemptID != "" {
		return fmt.Sprintf("unconfirmed replacement attempt %s for %s (run --resume-enrollment)", rec.AttemptID, rec.RequestedConnector)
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
	} else if insp.hasPendingEnroll {
		s.PriorPendingAttempt = fmt.Sprintf("unconfirmed enrollment attempt %s for %s", insp.pendingEnroll.AttemptID, insp.pendingEnroll.ConnectorOrigin)
	}
	populateExistingSummary(&s, insp)
	return s
}

func populateExistingSummary(s *replacementSummary, insp setupInspection) {
	switch {
	case insp.hasReg && insp.prevReg.Workspace != "":
		s.Kind = existingKindRegistered
		s.CurrentWorkspace = insp.prevReg.Workspace
		setExistingTargets(s, insp.prevReg.Server, insp.prevReg.Connector, insp.prevReg.Workdir)
		s.CurrentHosting = insp.currentHostingLabel
		s.CurrentLegacyNoFiles = insp.prevReg.legacyNoFilesDisabled
	case insp.hasReg:
		s.Kind = existingKindPending
		setExistingTargets(s, insp.prevReg.Server, insp.prevReg.Connector, insp.prevReg.Workdir)
		s.CurrentLegacyNoFiles = insp.prevReg.legacyNoFilesDisabled
	case insp.hasPendingEnroll:
		s.Kind = existingKindPending
		setExistingTargets(s, insp.pendingEnroll.ServerOrigin, insp.pendingEnroll.ConnectorOrigin, insp.pendingEnroll.Workdir)
	case insp.hasPrior:
		s.Kind = existingKindPending
		if insp.priorRec.Previous != nil {
			setExistingTargets(s, insp.priorRec.Previous.Server, insp.priorRec.Previous.Connector, insp.priorRec.Previous.Workdir)
		} else {
			setExistingTargets(s, insp.priorRec.RequestedServer, insp.priorRec.RequestedConnector, insp.priorRec.RequestedWorkdir)
		}
	default:
		s.Kind = existingKindPending
	}
}

func setExistingTargets(s *replacementSummary, server, connector, workdir string) {
	s.CurrentServer = server
	s.CurrentConnector = connector
	s.CurrentWorkdir = workdir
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
) (*installation, setupMachineOutcome, error) {
	summary := buildReplacementSummary(insp, scopeString(p.scope), targetReg.Server, targetReg.Connector, targetReg.Workdir, insp.requestedHosting)
	// Release lock G before blocking on interactive human confirmation, then
	// acquire a brand-new installation instance (never reusing closed closeOnce)
	// and verify zero state drift before consuming the enrollment code.
	reopened, err := i.reopenFresh(func() error {
		return i.confirmState(ctx, summary)
	})
	if err != nil {
		return nil, setupMachineOutcome{}, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return reopened, setupMachineOutcome{}, mapSetupContextError(ctxErr)
	}
	if preErr := reopened.preflightReplacement(ctx, insp.requestedMode, insp.priorSnap, plan); preErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reopened, setupMachineOutcome{}, mapSetupContextError(ctxErr)
		}
		return reopened, setupMachineOutcome{}, preErr
	}
	code, err := readAndParseEnrollment(ctx, stdin, diagnostics)
	if err != nil {
		return reopened, setupMachineOutcome{}, err
	}
	if err := reopened.verifyNoSetupDrift(ctx, insp, p.foreground, nil); err != nil {
		return reopened, setupMachineOutcome{}, err
	}
	return reopened.authorizeAndEnroll(ctx, insp, p, targetReg, plan, code, card, out, diagnostics)
}

func readAndParseEnrollment(ctx context.Context, stdin *os.File, diagnostics io.Writer) (enrollmentCode, error) {
	raw, readErr := readEnrollmentInputContext(ctx, stdin, diagnostics)
	if ctxErr := ctx.Err(); errors.Is(ctxErr, context.Canceled) {
		return enrollmentCode{}, &clikit.ExitError{
			Code: exitCodeInterrupted,
			Err:  fmt.Errorf("enrollment canceled; the code was not used: %w", context.Canceled),
			Hint: setupHint,
		}
	}
	if readErr != nil {
		if errors.Is(readErr, context.Canceled) {
			return enrollmentCode{}, &clikit.ExitError{
				Code: exitCodeInterrupted,
				Err:  fmt.Errorf("enrollment canceled; the code was not used: %w", context.Canceled),
				Hint: setupHint,
			}
		}
		return enrollmentCode{}, readErr
	}
	code, parseErr := parseEnrollmentCode(raw)
	if parseErr != nil {
		return enrollmentCode{}, &clikit.ExitError{Code: clikit.ExitDataErr, Err: errors.New(setupHint)}
	}
	return code, nil
}

func (i *installation) preflightReplacement(ctx context.Context, requestedMode hostingMode, priorSnap service.Snapshot, plan service.Command) error {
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

func (i *installation) verifyNoSetupDrift(ctx context.Context, insp setupInspection, foreground bool, resumeTarget *setupReplacementRecord) error {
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
	if migErr := i.checkPendingBindingMigration(resumeTarget); migErr != nil {
		return migErr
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
	if before.hasPendingEnroll != after.hasPendingEnroll || (before.hasPendingEnroll && before.pendingEnroll != after.pendingEnroll) {
		return false
	}
	if before.ownerSnap != after.ownerSnap {
		return false
	}
	return hostingInspectionsConsistent(before, after)
}

func hostingInspectionsConsistent(before, after setupInspection) bool {
	if before.requestedMode != after.requestedMode || before.requestedHosting != after.requestedHosting {
		return false
	}
	if before.priorSnap.State != after.priorSnap.State ||
		before.priorSnap.Running != after.priorSnap.Running ||
		before.priorSnap.Launcher != after.priorSnap.Launcher ||
		before.priorSnap.WorkspaceID != after.priorSnap.WorkspaceID {
		return false
	}
	return before.priorHosting.mode == after.priorHosting.mode && before.priorState == after.priorState
}

func isConfirmedExchangeRefusal(err error) bool {
	if errors.Is(err, errEnrollmentRefused) || errors.Is(err, errClientUpgradeReq) {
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
	attemptID := newAttemptID()
	staged := setupReplacementRecord{
		Schema:             setupReplacementSchema,
		Previous:           buildPreviousRecord(insp.prevReg, insp.hasReg),
		AttemptID:          attemptID,
		RequestedServer:    targetReg.Server,
		RequestedConnector: targetReg.Connector,
		RequestedWorkdir:   targetReg.Workdir,
		RequestedScope:     scopeString(p.scope),
		RequestedHosting:   insp.requestedHosting,
	}
	if err := i.writeReplacement(staged); err != nil {
		return setupMachineOutcome{}, err
	}
	receipt, err := code.redeem(ctx, newPairingClient(targetReg.Server, newTransport), p.name, p.scope, attemptID, p.authorization.teamID)
	if err != nil {
		return setupMachineOutcome{}, i.handleReplacementRedeemError(insp, targetReg, attemptID, err)
	}
	gotScope, err := i.validateAndStageReplacementReceipt(insp, &staged, p.scope, receipt)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	rc := i.buildRedeemedReplacementContext(insp, staged, targetReg, plan, receipt, gotScope, card)
	return i.handoffAndActivateReplacement(ctx, rc, out, diagnostics)
}

func (i *installation) buildRedeemedReplacementContext(
	insp setupInspection,
	staged setupReplacementRecord,
	targetReg registration,
	plan service.Command,
	receipt *workspacev1.RedeemWorkspaceEnrollmentResponse,
	gotScope workspacev1.WorkspaceOwnerScope,
	card setupCard,
) replacementContext {
	newReg := targetReg
	newReg.Workspace = receipt.GetWorkspaceId()
	newReg.TenantID = strings.TrimSpace(receipt.GetTenantId())
	newReg.OwnerScope = scopeString(gotScope)
	card.name = workspaceLabel(receipt.GetWorkspaceName(), newReg.Workspace)
	card.workspaceID = newReg.Workspace
	card.tenantID = newReg.TenantID
	card.mode = insp.requestedMode
	if insp.requestedMode == hostingModeDetached {
		card.updatePolicy = effectiveDetachedUpdatePolicy(i.root, os.LookupEnv)
	}
	var oldNative *frozenOwnerBinding
	if insp.oldNativeBinding != nil {
		oldNative = &frozenOwnerBinding{
			WorkspaceID:   insp.oldNativeBinding.WorkspaceID,
			CredentialID:  insp.oldNativeBinding.CredentialID,
			LinkTenantID:  insp.oldNativeBinding.LinkTenantID,
			SessionID:     insp.ownerSnap.sessionID,
			APIBase:       insp.oldNativeBinding.APIBase,
			ConnectorBase: insp.oldNativeBinding.ConnectorBase,
		}
	}
	ownerSnapCopy := insp.ownerSnap
	return replacementContext{
		staged:            staged,
		newReg:            newReg,
		plan:              plan,
		requestedMode:     insp.requestedMode,
		priorSnap:         insp.priorSnap,
		priorHosting:      insp.priorHosting,
		priorRunning:      insp.priorSnap.Running || insp.priorState == instanceStateRunning,
		oldReg:            insp.prevReg,
		hasOldReg:         insp.hasReg,
		expectedOwnerSnap: &ownerSnapCopy,
		oldNativeBinding:  oldNative,
		tenantID:          newReg.TenantID,
		ownerScope:        gotScope,
		card:              card,
	}
}

func (i *installation) handleReplacementRedeemError(insp setupInspection, targetReg registration, attemptID string, cause error) error {
	if isConfirmedExchangeRefusal(cause) && i.valid() {
		if insp.hasPrior {
			if i.writeReplacement(insp.priorRec) == nil {
				return cause
			}
		} else if i.removeReplacement() == nil {
			return cause
		}
	}
	return i.uncertainReplacementExchange(targetReg, attemptID, cause)
}

func (i *installation) uncertainReplacementExchange(r registration, attemptID string, cause error) error {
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
			"Recover the enrollment receipt for attempt %s without a new code:\n  %s setup --resume-enrollment\n"+
			"Or inspect Settings > Workspaces on %s before trying again.",
			displayValue(attemptID), i.launcherCommand(), r.Server),
	)}
}

func (i *installation) validateAndStageReplacementReceipt(
	insp setupInspection,
	staged *setupReplacementRecord,
	requestedScope workspacev1.WorkspaceOwnerScope,
	receipt *workspacev1.RedeemWorkspaceEnrollmentResponse,
) (workspacev1.WorkspaceOwnerScope, error) {
	newWS := receipt.GetWorkspaceId()
	gotScope := receipt.GetOwnerScope()
	if gotScope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED {
		gotScope = requestedScope
	}
	if gotScope != requestedScope {
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED, clikit.Configf(
			"server returned an unexpected workspace scope for %s. The existing local registration was not changed.",
			newWS,
		)
	}
	if insp.hasReg && insp.prevReg.Workspace != "" && newWS == insp.prevReg.Workspace {
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED, clikit.Configf(
			"server returned the existing workspace ID %s; refusing to overwrite the current registration",
			newWS,
		)
	}
	if err := ensureFreshWorkspaceStateDir(i.root, newWS, i.hosting.checkLock); err != nil {
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED, clikit.Configf(
			"state directory for new workspace %s is not clean. The existing local registration was not changed.",
			newWS,
		)
	}
	staged.NewWorkspaceID = newWS
	staged.NewTenantID = strings.TrimSpace(receipt.GetTenantId())
	staged.NewOwnerScope = scopeString(gotScope)
	staged.ReceiptConfirmed = true
	if writeErr := i.writeReplacement(*staged); writeErr != nil {
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED, clikit.Configf(
			"could not record the confirmed replacement workspace %s. The existing local registration was not changed.",
			newWS,
		)
	}
	return gotScope, nil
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
		if err = i.publishNewRegistration(ctx, &rc, releaseWOld); err != nil {
			return setupMachineOutcome{}, err
		}
	} else if migErr := i.ensurePendingBindingMigrationForReplacement(&rc); migErr != nil {
		return setupMachineOutcome{}, i.resumeReplacementError(
			"could not persist pending binding migration record before cleanup",
			rc.staged.NewWorkspaceID,
		)
	}
	_ = i.removePendingEnrollment()

	if i.hosting.nonSystemd && rc.requestedMode == hostingModeForeground {
		// Perform zero-read legacy cleanup and remove replacement record while
		// still holding G and before starting the foreground daemon (which holds
		// new W/O). Never re-acquire G/W from an onFirstOnline callback.
		if rc.hasOldReg && rc.oldReg.Workspace != "" && rc.oldReg.Workspace != rc.newReg.Workspace {
			if purgeErr := i.purgeLegacyCredential(ctx, rc.oldReg.Connector, rc.oldReg.Workspace); purgeErr != nil {
				writeCleanupWarning(diagnostics, rc.oldReg.Workspace, purgeErr.Error())
			}
		}
		_ = i.removeReplacement()
		releaseWOld()
		outcome := buildReplacementOutcome(rc, false, true, true, "")
		if fgErr := i.activateForegroundWithOutcome(ctx, rc.newReg, rc.card, outcome, out, diagnostics); fgErr != nil {
			return setupMachineOutcome{}, fgErr
		}
		return outcome, nil
	}

	localReady, err := i.activateBackgroundReplacement(ctx, rc)
	if err != nil {
		return setupMachineOutcome{}, err
	}
	rc.card.localReady = localReady
	i.finalizeReplacementCleanup(ctx, rc, out, diagnostics)
	return buildReplacementOutcome(rc, localReady, false, i.stagedCleanupComplete(), i.root.Name()), nil
}

func buildReplacementOutcome(rc replacementContext, localReady, wasForeground, cleanupComplete bool, serviceDir string) setupMachineOutcome {
	outcome := setupMachineOutcome{
		server:                rc.newReg.Server,
		connector:             rc.newReg.Connector,
		workspaceID:           rc.newReg.Workspace,
		tenantID:              rc.tenantID,
		ownerScope:            rc.ownerScope,
		localReady:            localReady,
		wasReplacement:        true,
		wasResumeReplacement:  rc.isResume,
		wasForeground:         wasForeground,
		stagedCleanupComplete: cleanupComplete,
		serviceDir:            serviceDir,
	}
	if rc.oldNativeBinding != nil && rc.oldNativeBinding.WorkspaceID != "" && rc.oldNativeBinding.CredentialID != "" {
		if sameNormalizedOrigin(rc.oldNativeBinding.APIBase, rc.newReg.Server) {
			outcome.replaceSessionWorkspaceID = rc.oldNativeBinding.WorkspaceID
			outcome.replaceSessionCredentialID = rc.oldNativeBinding.CredentialID
		}
	}
	return outcome
}

func (i *installation) handoffOldInstance(ctx context.Context, rc replacementContext) (func(), error) {
	if err := i.stopReplacementService(ctx, rc); err != nil {
		return nil, err
	}
	return i.lockPreviousWorkspace(ctx, rc)
}

func (i *installation) stopReplacementService(ctx context.Context, rc replacementContext) error {
	if !rc.alreadyPublished {
		if err := i.stopVerifiedOldService(ctx, rc); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
				return mapSetupContextError(context.Canceled)
			}
			return i.resumeReplacementError(err.Error(), rc.staged.NewWorkspaceID)
		}
	}
	return nil
}

// A failed stop can mean the process exited but a subsequent record removal
// or absence check failed. Never infer a stop from the error alone.
func (i *installation) previousServiceState(ctx context.Context, rc replacementContext) instanceCheckState {
	if rc.alreadyPublished || !previousServiceManaged(rc) {
		return instanceStateUnknown
	}
	if rc.priorHosting.mode == hostingModeDetached {
		state, _, err := i.inspectResolved(ctx, rc.priorHosting)
		if err != nil {
			return instanceStateUnknown
		}
		return state
	}
	snap, err := i.inspectServiceState(ctx)
	if err != nil {
		return instanceStateUnknown
	}
	if snap.State == service.SnapshotAbsent {
		return instanceStateStopped
	}
	if snap.State != service.SnapshotOwned || i.verifyOwnedSnapshotBinding(snap, rc.oldReg, rc.hasOldReg) != nil {
		return instanceStateUnknown
	}
	if snap.Running {
		return instanceStateRunning
	}
	if !rc.priorRunning {
		return instanceStateUnknown
	}
	return instanceStateStopped
}

func (i *installation) lockPreviousWorkspace(ctx context.Context, rc replacementContext) (func(), error) {
	if !rc.hasOldReg || rc.oldReg.Workspace == "" {
		if err := ctx.Err(); err != nil {
			return nil, mapSetupContextError(err)
		}
		return func() {}, nil
	}
	// A verified service can still hold the workspace lock while exiting.
	wait := !rc.alreadyPublished && (rc.priorRunning || rc.priorSnap.State == service.SnapshotOwned)
	wOld, err := i.acquireReplacementOldLock(ctx, rc.oldReg.Workspace, wait)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, mapSetupContextError(ctxErr)
		}
		if errors.Is(err, context.Canceled) {
			return nil, mapSetupContextError(context.Canceled)
		}
		return nil, i.resumeReplacementError(
			"previous workspace lock is still held; refusing to publish the new registration",
			rc.staged.NewWorkspaceID,
		)
	}
	releaseWOld := sync.OnceFunc(func() {
		_ = wOld.Release()
	})
	if err = ctx.Err(); err != nil {
		releaseWOld()
		return nil, mapSetupContextError(err)
	}
	return releaseWOld, nil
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wsDir, err := canonicalWorkspaceStateDir(i.root.Name(), oldWorkspace)
	if err != nil {
		return nil, err
	}
	lock, err := acquireWorkspaceLockOnce(ctx, i.root, oldWorkspace, wsDir)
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
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, statelock.ErrHeld
		case <-ticker.C:
			lock, err = acquireWorkspaceLockOnce(ctx, i.root, oldWorkspace, wsDir)
			if err == nil || !errors.Is(err, statelock.ErrHeld) {
				return lock, err
			}
		}
	}
}

func acquireWorkspaceLockOnce(ctx context.Context, serviceRoot *os.Root, workspaceID, wsDir string) (*statelock.Lock, error) {
	if mkErr := serviceRoot.Mkdir(workspaceID, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
		return nil, clikit.Configf("cannot access workspace state directory")
	}
	info, err := serviceRoot.Lstat(workspaceID)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !verifyExclusivePrivateDir(wsDir) {
		return nil, clikit.Configf("unsafe workspace state directory")
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	lock, err := statelock.Acquire(wsDir)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		_ = lock.Release()
		return nil, err
	}
	return lock, nil
}

func (i *installation) publishNewRegistration(ctx context.Context, rc *replacementContext, releaseWOld func()) error {
	if i.installMeta != nil {
		if err := i.writeInstallation(*i.installMeta); err != nil {
			releaseWOld()
			restored := i.tryRestoreOldService(ctx, *rc)
			return i.publishFailureError("cannot save installation metadata", rc.staged.NewWorkspaceID, restored, false)
		}
	}
	if err := ctx.Err(); err != nil {
		releaseWOld()
		return mapSetupContextError(err)
	}
	if err := i.write(rc.newReg); err != nil {
		return i.handlePublishWriteFailure(ctx, *rc, releaseWOld)
	}
	return i.freezePreviousOwnerBindingForReplacement(ctx, rc)
}

func (i *installation) handlePublishWriteFailure(ctx context.Context, rc replacementContext, releaseWOld func()) error {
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

func (i *installation) freezePreviousOwnerBindingForReplacement(ctx context.Context, rc *replacementContext) error {
	oldServer, oldConn, oldWS := "", "", ""
	if rc.hasOldReg {
		oldServer, oldConn, oldWS = rc.oldReg.Server, rc.oldReg.Connector, rc.oldReg.Workspace
	}
	beforeClear := func(frozen frozenOwnerBinding) error {
		if err := i.persistPendingBindingMigrationIfSameServer(rc, &frozen); err != nil {
			return err
		}
		rc.staged.OldBindingFrozen = true
		if rc.staged.Previous != nil && rc.staged.Previous.Workspace == frozen.WorkspaceID {
			rc.staged.Previous.NativeCredentialID = frozen.CredentialID
			rc.staged.Previous.NativeLinkTenantID = frozen.LinkTenantID
		}
		return i.writeReplacement(rc.staged)
	}
	frozen, hadFrozen, freezeErr := freezeOwnerContextForTargetChange(
		ctx,
		i.root.Name(),
		oldServer,
		oldConn,
		oldWS,
		rc.newReg.Server,
		rc.newReg.Connector,
		rc.newReg.Workspace,
		rc.expectedOwnerSnap,
		beforeClear,
	)
	if freezeErr != nil {
		if errors.Is(freezeErr, errOwnerBindingDrift) {
			// Clear any stale pre-freeze binding metadata so a subsequent
			// --resume-replacement never fabricates a migration record from it.
			rc.staged.OldBindingFrozen = false
			if rc.staged.Previous != nil {
				rc.staged.Previous.NativeCredentialID = ""
				rc.staged.Previous.NativeLinkTenantID = ""
			}
			_ = i.writeReplacement(rc.staged)
			return clikit.ConfigWithHint(
				"owner session binding changed after confirmation; refusing to clear the updated binding",
				fmt.Sprintf("Inspect 'memoh config status' and resume replacement with '%s setup --resume-replacement %s'.", i.launcherCommand(), rc.staged.NewWorkspaceID),
			)
		}
		return i.resumeReplacementError("could not freeze previous owner link binding for new target", rc.staged.NewWorkspaceID)
	}
	if hadFrozen {
		cp := frozen
		rc.oldNativeBinding = &cp
		return nil
	}
	return nil
}

func (i *installation) persistPendingBindingMigrationIfSameServer(rc *replacementContext, old *frozenOwnerBinding) error {
	if rc == nil || i == nil || i.root == nil {
		return nil
	}
	if old != nil && old.WorkspaceID != "" && old.CredentialID != "" &&
		old.WorkspaceID != rc.newReg.Workspace &&
		sameNormalizedOrigin(old.APIBase, rc.newReg.Server) {
		return writePendingBindingMigration(i.root, pendingBindingMigrationRecord{
			Schema:                  pendingBindingMigrationSchema,
			TargetWorkspaceID:       rc.newReg.Workspace,
			TargetServerOrigin:      rc.newReg.Server,
			TargetConnectorOrigin:   rc.newReg.Connector,
			PreviousWorkspaceID:     old.WorkspaceID,
			PreviousCredentialID:    old.CredentialID,
			PreviousLinkTenantID:    old.LinkTenantID,
			PreviousSessionID:       old.SessionID,
			PreviousServerOrigin:    old.APIBase,
			PreviousConnectorOrigin: old.ConnectorBase,
		})
	}
	return nil
}

func (i *installation) ensurePendingBindingMigrationForReplacement(rc *replacementContext) error {
	if rc == nil || i == nil || i.root == nil {
		return nil
	}
	old := rc.oldNativeBinding
	if old == nil || old.WorkspaceID == "" || old.CredentialID == "" ||
		old.WorkspaceID == rc.newReg.Workspace ||
		!sameNormalizedOrigin(old.APIBase, rc.newReg.Server) {
		return nil
	}
	if existing, ok, err := readPendingBindingMigration(i.root.Name()); err == nil && ok &&
		existing.TargetWorkspaceID == rc.newReg.Workspace &&
		existing.PreviousWorkspaceID == old.WorkspaceID &&
		existing.PreviousCredentialID == old.CredentialID {
		return nil
	}
	return i.persistPendingBindingMigrationIfSameServer(rc, old)
}

func (i *installation) tryRestoreOldService(ctx context.Context, rc replacementContext) bool {
	if !rc.hasOldReg || rc.oldReg.Workspace == "" || rc.oldReg.legacyNoFilesDisabled {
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
		detail = fmt.Sprintf("The replacement registration receipt is saved locally. Resume activation without a new code:\n  %s setup --resume-replacement %s", cmd, newWorkspaceID)
	case restoredOld:
		detail = fmt.Sprintf("The previous service was restored and the new registration receipt remains saved locally. Resume replacement without a new code:\n  %s setup --resume-replacement %s", cmd, newWorkspaceID)
	default:
		detail = fmt.Sprintf("The new registration receipt remains saved locally. Resume replacement without a new code:\n  %s setup --resume-replacement %s", cmd, newWorkspaceID)
	}
	return clikit.ConfigWithHint(reason, detail)
}

func (i *installation) resumeReplacementError(reason, newWorkspaceID string) error {
	cmd := i.launcherCommand()
	hint := fmt.Sprintf(
		"The confirmed replacement registration for %s is saved locally. "+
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
	localReady, err := i.startAndConfirm(ctx, rc.newReg, func() error {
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
	return localReady, nil
}

func (i *installation) activateDetachedReplacement(ctx context.Context, rc replacementContext) (bool, error) {
	if rc.alreadyPublished && rc.priorHosting.mode == hostingModeDetached {
		if st, _, err := i.inspectResolved(ctx, rc.priorHosting); err == nil && st == instanceStateRunning {
			if stopErr := i.stopDetachedHosting(ctx, rc.priorHosting); stopErr != nil {
				return false, i.resumeReplacementError(stopErr.Error(), rc.staged.NewWorkspaceID)
			}
		}
	}
	localReady, err := i.startAndConfirm(ctx, rc.newReg, func() error {
		return i.launchDetached(ctx, rc.newReg)
	})
	if err != nil {
		return false, i.activationFailureError(err, rc.staged.NewWorkspaceID)
	}
	return localReady, nil
}

func (i *installation) activationFailureError(err error, newWorkspaceID string) error {
	cmd := i.launcherCommand()
	hint := fmt.Sprintf(
		"Your new registration for %s is saved locally. "+
			"Fix the service issue, then resume activation without a new code:\n  %s setup --resume-replacement %s\n  %s daemon register",
		newWorkspaceID, cmd, newWorkspaceID, cmd,
	)
	return clikit.ConfigWithHint(err.Error(), hint)
}

func writeCleanupWarning(w io.Writer, oldWorkspace, reason string) {
	if w == nil || oldWorkspace == "" {
		return
	}
	_, _ = fmt.Fprintf(w, "Warning: legacy static credential cleanup for %s did not complete (%s).\n",
		displayValue(oldWorkspace), reason)
}

func (i *installation) finalizeReplacementCleanup(ctx context.Context, rc replacementContext, out, diagnostics io.Writer) {
	if !rc.hasOldReg || rc.oldReg.Workspace == "" || rc.oldReg.Workspace == rc.newReg.Workspace {
		_ = i.removeReplacement()
		rc.card.print(out)
		return
	}
	if rmErr := i.purgeLegacyCredential(ctx, rc.oldReg.Connector, rc.oldReg.Workspace); rmErr != nil {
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

func (i *installation) resumeReplacementEnrollmentAttempt(
	ctx context.Context,
	staged setupReplacementRecord,
	stdin *os.File,
	out, diagnostics io.Writer,
) (*installation, setupMachineOutcome, error) {
	receipt, err := i.fetchEnrollmentReceiptViaOwner(ctx, staged.RequestedServer, staged.AttemptID)
	if err != nil {
		return i, setupMachineOutcome{}, err
	}
	if receipt.AttemptID != staged.AttemptID || receipt.AccessRevision != 0 {
		return i, setupMachineOutcome{}, clikit.Configf("replacement enrollment receipt is no longer eligible for automatic recovery")
	}
	reqScope := parseScopeValue(staged.RequestedScope)
	if receipt.OwnerScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED && receipt.OwnerScope != reqScope {
		return i, setupMachineOutcome{}, clikit.Configf("recovered replacement scope does not match the staged attempt")
	}
	staged.NewWorkspaceID = receipt.WorkspaceID
	staged.NewTenantID = receipt.TenantID
	staged.NewOwnerScope = scopeString(reqScope)
	staged.ReceiptConfirmed = true
	if err := i.writeReplacement(staged); err != nil {
		return i, setupMachineOutcome{}, err
	}
	return i.resumeReplacementSetup(ctx, receipt.WorkspaceID, stdin, out, diagnostics)
}

func (i *installation) resumeReplacementSetup(
	ctx context.Context,
	workspaceID string,
	stdin *os.File,
	out, diagnostics io.Writer,
) (*installation, setupMachineOutcome, error) {
	if isPipeStdin(stdin) {
		return i, setupMachineOutcome{}, clikit.Usagef("cannot pass an enrollment code on stdin with --resume-replacement")
	}
	if !i.valid() {
		return i, setupMachineOutcome{}, clikit.Configf("unsafe registration lock")
	}
	if err := checkNoActiveUpdate(i.root); err != nil {
		return i, setupMachineOutcome{}, clikit.ConfigWithHint(err.Error(), "Resolve the pending update before resuming replacement.")
	}
	staged, newReg, plan, reqMode, card, err := i.loadResumeCandidate(workspaceID)
	if err != nil {
		return i, setupMachineOutcome{}, err
	}
	insp, alreadyPublished, err := i.inspectForResume(ctx, staged, newReg, reqMode)
	if err != nil {
		return i, setupMachineOutcome{}, err
	}
	summary := buildReplacementSummary(insp, staged.RequestedScope, staged.RequestedServer, staged.RequestedConnector, staged.RequestedWorkdir, staged.RequestedHosting)
	reopened, err := i.reopenFresh(func() error {
		return i.confirmState(ctx, summary)
	})
	if err != nil {
		return nil, setupMachineOutcome{}, err
	}
	if err = ctx.Err(); err != nil {
		return reopened, setupMachineOutcome{}, mapSetupContextError(err)
	}
	if err = reopened.preflightReplacement(ctx, reqMode, insp.priorSnap, plan); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return reopened, setupMachineOutcome{}, mapSetupContextError(ctxErr)
		}
		return reopened, setupMachineOutcome{}, err
	}
	if err := reopened.verifyNoSetupDrift(ctx, insp, reqMode == hostingModeForeground, &staged); err != nil {
		return reopened, setupMachineOutcome{}, err
	}
	rc := buildResumeContext(staged, newReg, plan, reqMode, insp, alreadyPublished, card)
	outcome, runErr := reopened.handoffAndActivateReplacement(ctx, rc, out, diagnostics)
	return reopened, outcome, runErr
}

func mapSetupContextError(err error) error {
	if errors.Is(err, context.Canceled) {
		return &clikit.ExitError{Code: exitCodeInterrupted, Err: context.Canceled}
	}
	return err
}

func (i *installation) loadResumeCandidate(
	workspaceID string,
) (setupReplacementRecord, registration, service.Command, hostingMode, setupCard, error) {
	staged, hasPrior, err := i.readReplacement()
	if err != nil {
		return setupReplacementRecord{}, registration{}, service.Command{}, "", setupCard{}, err
	}
	if !hasPrior || staged.NewWorkspaceID != workspaceID {
		return setupReplacementRecord{}, registration{}, service.Command{}, "", setupCard{},
			clikit.Configf("no saved staged replacement candidate matches workspace %s", workspaceID)
	}
	if !staged.ReceiptConfirmed {
		if staged.CredentialSaved && staged.AttemptID == "" {
			return setupReplacementRecord{}, registration{}, service.Command{}, "", setupCard{},
				clikit.ConfigWithHint(
					"legacy staged replacement record cannot be automatically resumed without a session-only registration receipt",
					"Re-run memoh setup with a fresh one-time enrollment code.",
				)
		}
		return setupReplacementRecord{}, registration{}, service.Command{}, "", setupCard{},
			clikit.ConfigWithHint(
				"staged replacement receipt has not been confirmed yet",
				fmt.Sprintf("Recover the receipt with the existing session on this device: '%s setup --resume-enrollment'.", i.launcherCommand()),
			)
	}
	reqMode, err := resolveResumeHostingMode(staged.RequestedHosting, i.hosting.nonSystemd)
	if err != nil {
		return setupReplacementRecord{}, registration{}, service.Command{}, "", setupCard{}, err
	}
	scope := parseScopeValue(staged.NewOwnerScope)
	if staged.NewOwnerScope == "" {
		scope = parseScopeValue(staged.RequestedScope)
	}
	newReg := registration{
		Server:     staged.RequestedServer,
		Connector:  staged.RequestedConnector,
		Workspace:  staged.NewWorkspaceID,
		Workdir:    staged.RequestedWorkdir,
		TenantID:   staged.NewTenantID,
		OwnerScope: scopeString(scope),
	}
	plan, err := i.prepare(newReg)
	if err != nil {
		return setupReplacementRecord{}, registration{}, service.Command{}, "", setupCard{}, err
	}
	card, err := newSetupCard(newReg.Workdir, scope)
	if err != nil {
		return setupReplacementRecord{}, registration{}, service.Command{}, "", setupCard{}, err
	}
	card.name = newReg.Workspace
	card.workspaceID = newReg.Workspace
	card.tenantID = newReg.TenantID
	card.mode = reqMode
	return staged, newReg, plan, reqMode, card, nil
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
	oldNative := resumeOldNativeBinding(staged, insp, alreadyPublished)
	scope := parseScopeValue(staged.NewOwnerScope)
	if staged.NewOwnerScope == "" {
		scope = parseScopeValue(staged.RequestedScope)
	}
	var expectedOwnerSnap *ownerBindingSnapshot
	if !alreadyPublished {
		snapCopy := insp.ownerSnap
		expectedOwnerSnap = &snapCopy
	}
	return replacementContext{
		staged:            staged,
		newReg:            newReg,
		plan:              plan,
		requestedMode:     reqMode,
		priorSnap:         insp.priorSnap,
		priorHosting:      insp.priorHosting,
		priorRunning:      insp.priorSnap.Running || insp.priorState == instanceStateRunning,
		oldReg:            oldReg,
		hasOldReg:         hasOldReg,
		expectedOwnerSnap: expectedOwnerSnap,
		oldNativeBinding:  oldNative,
		alreadyPublished:  alreadyPublished,
		isResume:          true,
		tenantID:          staged.NewTenantID,
		ownerScope:        scope,
		card:              card,
	}
}

func resumeOldNativeBinding(staged setupReplacementRecord, insp setupInspection, alreadyPublished bool) *frozenOwnerBinding {
	if staged.OldBindingFrozen && staged.Previous != nil &&
		staged.Previous.NativeCredentialID != "" && staged.Previous.Workspace != "" {
		return &frozenOwnerBinding{
			WorkspaceID:   staged.Previous.Workspace,
			CredentialID:  staged.Previous.NativeCredentialID,
			LinkTenantID:  staged.Previous.NativeLinkTenantID,
			APIBase:       staged.Previous.Server,
			ConnectorBase: staged.Previous.Connector,
		}
	}
	if !alreadyPublished && insp.oldNativeBinding != nil {
		return &frozenOwnerBinding{
			WorkspaceID:   insp.oldNativeBinding.WorkspaceID,
			CredentialID:  insp.oldNativeBinding.CredentialID,
			LinkTenantID:  insp.oldNativeBinding.LinkTenantID,
			SessionID:     insp.ownerSnap.sessionID,
			APIBase:       insp.oldNativeBinding.APIBase,
			ConnectorBase: insp.oldNativeBinding.ConnectorBase,
		}
	}
	return nil
}
