package workspace

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/term"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	flagYes                 = "yes"
	maxFallbackConfirmTries = 3

	BindStageResolve        BindStage = "resolve"
	BindStageAccess         BindStage = "access"
	BindStageLookup         BindStage = "lookup"
	BindStageVerifyRevision BindStage = "verify_revision"
	BindStageRemoteBind     BindStage = "remote_bind"
	BindStageRemoteConfirm  BindStage = "remote_confirm"
	BindStageLocalBindLink  BindStage = "local_bind_link"
)

var (
	// ErrActiveBindingConflict reports that the target workspace is already
	// bound to another active native session and cannot be silently overwritten.
	ErrActiveBindingConflict = errors.New("workspace is already bound to another active native session")
	// ErrBindCanceled reports that the user declined interactive binding confirmation.
	ErrBindCanceled = errors.New("workspace binding canceled")
	// ErrBindSnapshotDrift reports that the active owner session identity or remote
	// workspace authorization snapshot changed between confirmation and submission.
	ErrBindSnapshotDrift = errors.New("owner session or remote workspace binding changed after confirmation; please re-confirm")
	// ErrBindTargetMismatch reports that the daemon's local workspace target does
	// not match the expected workspace or endpoint origins.
	ErrBindTargetMismatch = errors.New("local workspace target does not match expected setup target")
	// ErrBindTeamMismatch reports that the active owner session team does not match
	// the expected workspace tenant.
	ErrBindTeamMismatch = errors.New("active owner session team does not match expected workspace tenant")
	// ErrOtherWorkspaceBound reports that another workspace on this host is already
	// bound to the active native session.
	ErrOtherWorkspaceBound = errors.New("another workspace is already bound to the active owner session")
	// ErrWorkspaceNotActive reports that the target workspace is disabled or deleted.
	ErrWorkspaceNotActive = errors.New("workspace registration is not active")
)

// BindStage identifies which stage of explicit local workspace binding failed.
type BindStage string

// BindError annotates a binding failure with the stage where it occurred while
// preserving unwrap behavior for ConnectRPC and clikit exit-code inspection.
type BindError struct {
	Stage BindStage
	Err   error
}

// BindOptions controls confirmation behavior for explicit local workspace binding.
type BindOptions struct {
	Yes                        bool
	ExpectedWorkspaceID        string
	ExpectedTenantID           string
	ExpectedServer             string
	ExpectedConnector          string
	ExpectedOwnerScope         workspacev1.WorkspaceOwnerScope
	ExpectedUserID             string
	ExpectedSessionID          string
	ExpectedRevision           *uint64
	ExpectedContextGeneration  *uint64
	ExpectedAccessRevision     *int64
	ExpectedCurrentCredential  *string
	ReplaceSessionWorkspaceID  string
	ReplaceSessionCredentialID string
	ReplaceSessionLinkTenantID string
	Confirm                    runtime.ConfirmFunc
}

// RemoteBindSnapshot captures the authoritative remote workspace and native
// binding state read prior to confirmation so post-confirmation drift is rejected.
type RemoteBindSnapshot struct {
	WorkspaceID          string
	OwnerScope           workspacev1.WorkspaceOwnerScope
	AccessRevision       int64
	Bound                bool
	BoundToCallerSession bool
	CredentialID         string
}

type bindConfirmationSnapshot struct {
	userID              string
	sessionID           string
	teamID              string
	revision            uint64
	contextGeneration   uint64
	workspaceID         string
	apiBase             string
	connectorBase       string
	ownerScope          workspacev1.WorkspaceOwnerScope
	accessRevision      int64
	currentCredentialID string
	bound               bool
	boundToCaller       bool
}

type effectiveReplacementCAS struct {
	workspaceID  string
	credentialID string
	linkTenantID string
	inferred     bool
}

type bindCanceledConfigError struct {
	cfg *clikit.ConfigError
}

type bindSnapshotDriftError struct {
	exit *clikit.ExitError
}

// BindSessionResult holds sanitized non-secret output for an explicit workspace
// native-session binding.
type BindSessionResult struct {
	WorkspaceID          string `json:"workspace_id"`
	CredentialID         string `json:"credential_id"`
	SessionID            string `json:"session_id"`
	LinkTenantID         string `json:"link_tenant_id,omitempty"`
	Bound                bool   `json:"bound"`
	AlreadyBound         bool   `json:"already_bound,omitempty"`
	LinkState            string `json:"link_state,omitempty"`
	ConnectionGeneration int64  `json:"connection_generation,omitzero"`
	Ready                bool   `json:"ready,omitzero"`
	Revision             uint64 `json:"revision,omitzero"`
}

func (e *bindCanceledConfigError) Error() string { return e.cfg.Error() }

func (e *bindCanceledConfigError) Unwrap() []error { return []error{e.cfg, ErrBindCanceled} }

func newBindCanceledError() error {
	return &bindCanceledConfigError{
		cfg: &clikit.ConfigError{
			Message: "workspace binding canceled; existing local registration left unchanged",
		},
	}
}

func (e *bindSnapshotDriftError) Error() string { return e.exit.Error() }

func (e *bindSnapshotDriftError) Unwrap() []error { return []error{e.exit, ErrBindSnapshotDrift} }

func newBindSnapshotDriftError() error {
	return &bindSnapshotDriftError{
		exit: &clikit.ExitError{
			Code: clikit.ExitDataErr,
			Err:  ErrBindSnapshotDrift,
			Hint: fmt.Sprintf("inspect current status with '%s config status' and re-run binding to confirm the current state", runtime.AppName),
		},
	}
}

func (e *BindError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *BindError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func bindSessionCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:      "bind-session",
		Short:     "Bind the locally registered workspace to the active native device session",
		LocalOnly: true,
		Long: "Explicitly binds the locally registered workspace daemon to the active native owner session.\n" +
			"Signing out on this device will also disconnect this workspace link.",
		Flags: []clikit.FlagSpec{
			{Name: flagYes, Type: clikit.FlagBool, Description: "Confirm workspace binding without an interactive prompt"},
		},
		Examples: []string{
			runtime.AppName + " workspace bind-session",
			runtime.AppName + " workspace bind-session --yes",
			runtime.AppName + " environment bind-session --yes --json",
		},
		Annotations: clikit.Annotations{Interactive: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			res, err := BindLocalWorkspace(ctx, rt, inv, BindOptions{Yes: inv.Bool(flagYes)})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{Data: res, View: bindSessionFields(res)})
		},
	}
}

// BindLocalWorkspace explicitly binds the daemon's locally registered workspace
// to the active native owner session after enforcing managed-environment isolation,
// daemon IPC version check, origin matching, explicit user confirmation, CAS
// native binding lookup, revision verification, server-side binding, and local
// daemon IPC persistence.
func BindLocalWorkspace(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	opts BindOptions,
) (BindSessionResult, error) {
	if rt.ManagedMarker(inv) != "" {
		_, storeErr := rt.Store(inv)
		return BindSessionResult{}, storeErr
	}
	rc, local, wsStatus, err := resolveBindTarget(ctx, rt, inv)
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageResolve, Err: err}
	}
	if valErr := validateExpectedBindTarget(rc, local, wsStatus, opts); valErr != nil {
		return BindSessionResult{}, wrapTargetValidationError(valErr)
	}
	if isAlreadyLocallyBound(local, wsStatus) && wsStatus.Ready {
		return alreadyBoundResult(rc, local, wsStatus), nil
	}
	replaceCAS, preErr := precheckBindPreconditions(rc, local, wsStatus, inv, opts)
	if preErr != nil {
		return BindSessionResult{}, preErr
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageAccess, Err: err}
	}
	preSnap, err := InspectRemoteBindTarget(ctx, rpc, local.WorkspaceID, opts.ExpectedOwnerScope)
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageLookup, Err: err}
	}
	if remoteConfirmsAlreadyBound(local, wsStatus, preSnap) {
		return alreadyBoundResult(rc, local, wsStatus), nil
	}
	if preSnap.Bound && !preSnap.BoundToCallerSession {
		return BindSessionResult{}, &BindError{Stage: BindStageLookup, Err: ErrActiveBindingConflict}
	}
	if snapErr := validateExpectedRemoteSnapshot(preSnap, opts); snapErr != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageVerifyRevision, Err: newBindSnapshotDriftError()}
	}
	pinned := buildBindConfirmationSnapshot(rc, local, preSnap)
	if confErr := confirmAndReverifyBind(ctx, rt, inv, rpc, rc.AccessProvider, pinned, replaceCAS, opts); confErr != nil {
		return BindSessionResult{}, confErr
	}
	return executeWorkspaceBind(ctx, rpc, rc, wsStatus, pinned, replaceCAS, opts)
}

func wrapTargetValidationError(err error) error {
	if errors.Is(err, ErrBindSnapshotDrift) {
		return &BindError{Stage: BindStageVerifyRevision, Err: newBindSnapshotDriftError()}
	}
	return &BindError{Stage: BindStageResolve, Err: err}
}

func precheckBindPreconditions(
	rc *runtime.ResolvedContext,
	local *ownercontract.LocalWorkspaceInfo,
	wsStatus ownercontract.WorkspaceStatusResponse,
	inv *clikit.Invocation,
	opts BindOptions,
) (effectiveReplacementCAS, error) {
	replaceCAS := resolveEffectiveReplacementCAS(wsStatus, opts)
	if rc.OwnerLinkBound && !local.Bound && (replaceCAS.workspaceID == "" || replaceCAS.credentialID == "") {
		return effectiveReplacementCAS{}, &BindError{Stage: BindStageResolve, Err: ErrOtherWorkspaceBound}
	}
	if replaceCAS.inferred && opts.Yes {
		return effectiveReplacementCAS{}, &BindError{
			Stage: BindStageResolve,
			Err: clikit.UsageWithHint(
				"explicit interactive confirmation is required to migrate a previous workspace binding to this workspace",
				fmt.Sprintf("run '%s workspace bind-session' interactively to review and confirm replacing workspace %s", runtime.AppName, sanitizePromptField(replaceCAS.workspaceID)),
			),
		}
	}
	if !opts.Yes && !IsInteractiveInput(inv) {
		return effectiveReplacementCAS{}, clikit.UsageWithHint(
			"explicit confirmation is required to bind the local workspace in non-interactive mode",
			"pass --yes to confirm binding, or run interactively in a terminal",
		)
	}
	return replaceCAS, nil
}

func remoteConfirmsAlreadyBound(
	local *ownercontract.LocalWorkspaceInfo,
	wsStatus ownercontract.WorkspaceStatusResponse,
	preSnap RemoteBindSnapshot,
) bool {
	if !isAlreadyLocallyBound(local, wsStatus) {
		return false
	}
	credID := strings.TrimSpace(wsStatus.CredentialID)
	if credID == "" {
		credID = strings.TrimSpace(local.CredentialID)
	}
	return preSnap.Bound && preSnap.BoundToCallerSession && preSnap.CredentialID == credID
}

func confirmAndReverifyBind(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	rpc *clikit.RPC,
	provider runtime.OwnerProvider,
	pinned bindConfirmationSnapshot,
	replaceCAS effectiveReplacementCAS,
	opts BindOptions,
) error {
	if opts.Yes {
		return nil
	}
	confirmFn := opts.Confirm
	if confirmFn == nil {
		confirmFn = rt.ConfirmFunc()
	}
	if confirmErr := requireBindConfirmation(ctx, inv, confirmFn, pinned, replaceCAS); confirmErr != nil {
		return confirmErr
	}
	if driftErr := verifyPostConfirmationSnapshot(ctx, rpc, provider, pinned); driftErr != nil {
		return wrapDriftError(driftErr)
	}
	return nil
}

func wrapDriftError(err error) error {
	if errors.Is(err, ErrBindSnapshotDrift) {
		err = newBindSnapshotDriftError()
	}
	return &BindError{Stage: BindStageVerifyRevision, Err: err}
}

func alreadyBoundResult(
	rc *runtime.ResolvedContext,
	local *ownercontract.LocalWorkspaceInfo,
	wsStatus ownercontract.WorkspaceStatusResponse,
) BindSessionResult {
	credID := strings.TrimSpace(wsStatus.CredentialID)
	if credID == "" {
		credID = strings.TrimSpace(local.CredentialID)
	}
	return BindSessionResult{
		WorkspaceID:          local.WorkspaceID,
		CredentialID:         credID,
		SessionID:            rc.SessionID,
		LinkTenantID:         strings.TrimSpace(wsStatus.LinkTenantID),
		Bound:                true,
		AlreadyBound:         true,
		LinkState:            wsStatus.LinkState,
		ConnectionGeneration: wsStatus.ConnectionGeneration,
		Ready:                wsStatus.Ready,
		Revision:             rc.Revision,
	}
}

func resolveEffectiveReplacementCAS(wsStatus ownercontract.WorkspaceStatusResponse, opts BindOptions) effectiveReplacementCAS {
	if ws := strings.TrimSpace(opts.ReplaceSessionWorkspaceID); ws != "" {
		if cred := strings.TrimSpace(opts.ReplaceSessionCredentialID); cred != "" {
			return effectiveReplacementCAS{
				workspaceID:  ws,
				credentialID: cred,
				linkTenantID: strings.TrimSpace(opts.ReplaceSessionLinkTenantID),
				inferred:     false,
			}
		}
	}
	if ws := strings.TrimSpace(wsStatus.PendingReplaceWorkspaceID); ws != "" {
		if cred := strings.TrimSpace(wsStatus.PendingReplaceCredentialID); cred != "" {
			return effectiveReplacementCAS{
				workspaceID:  ws,
				credentialID: cred,
				linkTenantID: strings.TrimSpace(wsStatus.PendingReplaceLinkTenantID),
				inferred:     true,
			}
		}
	}
	return effectiveReplacementCAS{}
}

// RevokeNativeBinding revokes one exact workspace native session binding on the server.
func RevokeNativeBinding(
	ctx context.Context,
	rpc *clikit.RPC,
	workspaceID, expectedCredentialID string,
) (bool, error) {
	resp, err := workspacev1connect.NewWorkspaceNativeBindingServiceClient(rpc.Conn()).RevokeWorkspaceNativeBinding(
		ctx,
		&workspacev1.RevokeWorkspaceNativeBindingRequest{
			WorkspaceId:          strings.TrimSpace(workspaceID),
			ExpectedCredentialId: strings.TrimSpace(expectedCredentialID),
		},
	)
	if err != nil {
		return false, err
	}
	return resp.GetRevoked(), nil
}

// GetEnrollmentReceipt fetches the registration receipt for a prior attempt_id
// using the caller's authenticated tenant session without consuming any code.
func GetEnrollmentReceipt(
	ctx context.Context,
	rpc *clikit.RPC,
	attemptID string,
) (*workspacev1.GetWorkspaceEnrollmentReceiptResponse, error) {
	return workspacev1connect.NewWorkspacePairingServiceClient(rpc.Conn()).GetWorkspaceEnrollmentReceipt(
		ctx,
		&workspacev1.GetWorkspaceEnrollmentReceiptRequest{
			AttemptId: strings.TrimSpace(attemptID),
		},
	)
}

// IsInteractiveInput reports whether inv is allowed and attached to an
// interactive terminal for confirmation prompts, rejecting /dev/null and pipes.
func IsInteractiveInput(inv *clikit.Invocation) bool {
	if inv == nil || inv.NoInput {
		return false
	}
	if inv.FlagSet("no-input") {
		return true
	}
	f, ok := inv.Stdin.(*os.File)
	if !ok || f == nil {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}

// PromptBindConfirmation prints a clear binding summary to stderr and asks the
// user for an explicit single-turn [y/N] confirmation. Empty input, EOF, or any
// value other than "y"/"yes" declines with zero side effects.
func PromptBindConfirmation(
	ctx context.Context,
	inv *clikit.Invocation,
	confirmFn runtime.ConfirmFunc,
	workspaceID, server, userID, teamID, ownerScope string,
) (bool, error) {
	return promptBindConfirmationWithMigration(ctx, inv, confirmFn, workspaceID, server, userID, teamID, ownerScope, effectiveReplacementCAS{})
}

func promptBindConfirmationWithMigration(
	ctx context.Context,
	inv *clikit.Invocation,
	confirmFn runtime.ConfirmFunc,
	workspaceID, server, userID, teamID, ownerScope string,
	replaceCAS effectiveReplacementCAS,
) (bool, error) {
	if !IsInteractiveInput(inv) {
		return false, nil
	}
	body := formatBindConfirmationBody(workspaceID, server, userID, teamID, ownerScope, replaceCAS)
	if confirmFn != nil {
		return confirmFn(ctx, runtime.ConfirmPrompt{
			Body:       body,
			Question:   "Bind this workspace to the current session?",
			DefaultYes: false,
		})
	}
	_, _ = fmt.Fprint(inv.Stderr, body)
	return readYesNoPrompt(inv.Stdin, inv.Stderr, "Bind this workspace to the current session? [y/N]: ")
}

func formatBindConfirmationBody(workspaceID, server, userID, teamID, ownerScope string, replaceCAS effectiveReplacementCAS) string {
	var b strings.Builder
	b.WriteString("Bind local workspace to your native device session:\n")
	fmt.Fprintf(&b, "  workspace_id: %s\n", sanitizePromptField(workspaceID))
	fmt.Fprintf(&b, "  server:       %s\n", sanitizePromptField(server))
	fmt.Fprintf(&b, "  user_id:      %s\n", sanitizePromptField(userID))
	fmt.Fprintf(&b, "  team_id:      %s\n", sanitizePromptField(teamID))
	if strings.EqualFold(strings.TrimSpace(ownerScope), "tenant") {
		b.WriteString("  scope:        team (shared with active team members; requires workspace:manage)\n")
	}
	if replaceCAS.workspaceID != "" && replaceCAS.credentialID != "" {
		fmt.Fprintf(&b, "  replaces:     workspace %s (credential %s)\n",
			sanitizePromptField(replaceCAS.workspaceID),
			sanitizePromptField(replaceCAS.credentialID),
		)
		if replaceCAS.linkTenantID != "" {
			fmt.Fprintf(&b, "  prev_team:    %s\n", sanitizePromptField(replaceCAS.linkTenantID))
		}
	}
	b.WriteString("Note: signing out on this device will also disconnect this workspace link.\n")
	return b.String()
}

func sanitizePromptField(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "unknown"
	}
	if ContainsSecretMarker(trimmed) {
		return "[hidden]"
	}
	for _, r := range trimmed {
		if !unicode.IsPrint(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "[hidden]"
		}
	}
	return trimmed
}

func resolveBindTarget(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
) (*runtime.ResolvedContext, *ownercontract.LocalWorkspaceInfo, ownercontract.WorkspaceStatusResponse, error) {
	rc, err := rt.Resolve(ctx, inv)
	if err != nil {
		return nil, nil, ownercontract.WorkspaceStatusResponse{}, err
	}
	if rc.Source != runtime.AuthSourceOwnerDaemon {
		return nil, nil, ownercontract.WorkspaceStatusResponse{}, clikit.ConfigWithHint(
			"binding a local workspace requires an active native owner daemon session",
			fmt.Sprintf("omit --token/--profile, ensure the local daemon is running, and run '%s config login'", runtime.AppName),
		)
	}
	if rc.OwnerUnavailable || rc.OwnerErr != nil || rc.AccessProvider == nil {
		if rc.OwnerErr != nil {
			return nil, nil, ownercontract.WorkspaceStatusResponse{}, runtime.MapOwnerError(rc.OwnerErr)
		}
		return nil, nil, ownercontract.WorkspaceStatusResponse{}, runtime.MapOwnerError(ownercontract.ErrDaemonUnavailable)
	}
	if rc.OwnerMode != ownercontract.ModeActive {
		return nil, nil, ownercontract.WorkspaceStatusResponse{}, runtime.OwnerModeError(rc.OwnerMode, rc.Revision)
	}
	if err := runtime.CheckOwnerServerMatch(rc.ExplicitServer, rc.APIBase); err != nil {
		return nil, nil, ownercontract.WorkspaceStatusResponse{}, err
	}
	// Probe WorkspaceStatus before any remote bind so an outdated daemon
	// stops cleanly with ErrDaemonUpgradeRequired before mutating remote state.
	wsStatus, wsErr := rc.AccessProvider.WorkspaceStatus(ctx)
	if wsErr != nil {
		return nil, nil, ownercontract.WorkspaceStatusResponse{}, runtime.MapOwnerError(wsErr)
	}
	local, localErr := pickLocalWorkspaceInfo(rc.LocalWorkspace, wsStatus)
	if localErr != nil {
		return nil, nil, wsStatus, localErr
	}
	if err := runtime.CheckOwnerServerMatch(local.APIBase, rc.APIBase); err != nil {
		return nil, nil, wsStatus, clikit.ConfigWithHint(
			"local workspace server does not match the active native owner session",
			"sign in to the same server as the local workspace registration before binding",
		)
	}
	return rc, local, wsStatus, nil
}

func pickLocalWorkspaceInfo(
	local *ownercontract.LocalWorkspaceInfo,
	wsStatus ownercontract.WorkspaceStatusResponse,
) (*ownercontract.LocalWorkspaceInfo, error) {
	if local != nil && strings.TrimSpace(local.WorkspaceID) != "" &&
		strings.TrimSpace(local.APIBase) != "" && strings.TrimSpace(local.ConnectorBase) != "" {
		return local, nil
	}
	if strings.TrimSpace(wsStatus.WorkspaceID) != "" &&
		strings.TrimSpace(wsStatus.ServerOrigin) != "" &&
		strings.TrimSpace(wsStatus.ConnectorOrigin) != "" {
		return &ownercontract.LocalWorkspaceInfo{
			WorkspaceID:   strings.TrimSpace(wsStatus.WorkspaceID),
			APIBase:       strings.TrimSpace(wsStatus.ServerOrigin),
			ConnectorBase: strings.TrimSpace(wsStatus.ConnectorOrigin),
			Bound:         wsStatus.Bound,
			CredentialID:  strings.TrimSpace(wsStatus.CredentialID),
		}, nil
	}
	return nil, clikit.ConfigWithHint(
		"no locally registered workspace found on this daemon",
		fmt.Sprintf("run '%s setup' first to register a workspace on this machine", runtime.AppName),
	)
}

func isAlreadyLocallyBound(local *ownercontract.LocalWorkspaceInfo, wsStatus ownercontract.WorkspaceStatusResponse) bool {
	if wsStatus.Bound && strings.TrimSpace(wsStatus.WorkspaceID) == strings.TrimSpace(local.WorkspaceID) &&
		strings.TrimSpace(wsStatus.CredentialID) != "" {
		return true
	}
	return local != nil && local.Bound && strings.TrimSpace(local.CredentialID) != ""
}

func validateExpectedBindTarget(
	rc *runtime.ResolvedContext,
	local *ownercontract.LocalWorkspaceInfo,
	wsStatus ownercontract.WorkspaceStatusResponse,
	opts BindOptions,
) error {
	if err := validateExpectedBindEndpoints(rc, local, wsStatus, opts); err != nil {
		return err
	}
	expTenant := strings.TrimSpace(opts.ExpectedTenantID)
	if expTenant == "" {
		expTenant = strings.TrimSpace(wsStatus.TenantID)
	}
	if expTenant != "" && strings.TrimSpace(rc.TeamID) != expTenant {
		return ErrBindTeamMismatch
	}
	if opts.ExpectedOwnerScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED &&
		strings.TrimSpace(wsStatus.OwnerScope) != "" {
		if wantScope := formatOwnerScope(opts.ExpectedOwnerScope); !strings.EqualFold(wantScope, strings.TrimSpace(wsStatus.OwnerScope)) {
			return ErrBindTargetMismatch
		}
	}
	return validateExpectedOwnerIdentity(rc, opts)
}

func validateExpectedOwnerIdentity(rc *runtime.ResolvedContext, opts BindOptions) error {
	if expUser := strings.TrimSpace(opts.ExpectedUserID); expUser != "" && strings.TrimSpace(rc.UserID) != expUser {
		return ErrBindSnapshotDrift
	}
	if expSess := strings.TrimSpace(opts.ExpectedSessionID); expSess != "" && strings.TrimSpace(rc.SessionID) != expSess {
		return ErrBindSnapshotDrift
	}
	if opts.ExpectedRevision != nil && rc.Revision != *opts.ExpectedRevision {
		return ErrBindSnapshotDrift
	}
	if opts.ExpectedContextGeneration != nil && rc.ContextGeneration != *opts.ExpectedContextGeneration {
		return ErrBindSnapshotDrift
	}
	return nil
}

func validateExpectedRemoteSnapshot(snap RemoteBindSnapshot, opts BindOptions) error {
	if opts.ExpectedAccessRevision != nil && snap.AccessRevision != *opts.ExpectedAccessRevision {
		return ErrBindSnapshotDrift
	}
	if opts.ExpectedCurrentCredential != nil &&
		strings.TrimSpace(snap.CredentialID) != strings.TrimSpace(*opts.ExpectedCurrentCredential) {
		return ErrBindSnapshotDrift
	}
	return nil
}

func buildBindConfirmationSnapshot(
	rc *runtime.ResolvedContext,
	local *ownercontract.LocalWorkspaceInfo,
	snap RemoteBindSnapshot,
) bindConfirmationSnapshot {
	return bindConfirmationSnapshot{
		userID:              strings.TrimSpace(rc.UserID),
		sessionID:           strings.TrimSpace(rc.SessionID),
		teamID:              strings.TrimSpace(rc.TeamID),
		revision:            rc.Revision,
		contextGeneration:   rc.ContextGeneration,
		workspaceID:         strings.TrimSpace(local.WorkspaceID),
		apiBase:             strings.TrimSpace(local.APIBase),
		connectorBase:       strings.TrimSpace(local.ConnectorBase),
		ownerScope:          snap.OwnerScope,
		accessRevision:      snap.AccessRevision,
		currentCredentialID: strings.TrimSpace(snap.CredentialID),
		bound:               snap.Bound,
		boundToCaller:       snap.BoundToCallerSession,
	}
}

func verifyPinnedOwnerSnapshot(
	ctx context.Context,
	provider runtime.OwnerProvider,
	pinned bindConfirmationSnapshot,
) error {
	if provider == nil {
		return runtime.MapOwnerError(ownercontract.ErrDaemonUnavailable)
	}
	st, err := provider.Status(ctx, ownercontract.StatusRequest{})
	if err != nil {
		return runtime.MapOwnerError(err)
	}
	if st.Mode != ownercontract.ModeActive {
		return runtime.OwnerModeError(st.Mode, st.Revision)
	}
	if strings.TrimSpace(st.UserID) != pinned.userID ||
		strings.TrimSpace(st.SessionID) != pinned.sessionID ||
		strings.TrimSpace(st.TeamID) != pinned.teamID ||
		st.Revision != pinned.revision ||
		st.ContextGeneration != pinned.contextGeneration {
		return ErrBindSnapshotDrift
	}
	if st.LocalWorkspace != nil {
		if strings.TrimSpace(st.LocalWorkspace.WorkspaceID) != pinned.workspaceID ||
			!canonicalURLsEqual(st.LocalWorkspace.APIBase, pinned.apiBase) ||
			!canonicalURLsEqual(st.LocalWorkspace.ConnectorBase, pinned.connectorBase) {
			return ErrBindSnapshotDrift
		}
	}
	return nil
}

func verifyPostConfirmationSnapshot(
	ctx context.Context,
	rpc *clikit.RPC,
	provider runtime.OwnerProvider,
	pinned bindConfirmationSnapshot,
) error {
	if err := verifyPinnedOwnerSnapshot(ctx, provider, pinned); err != nil {
		return err
	}
	afterSnap, err := InspectRemoteBindTarget(ctx, rpc, pinned.workspaceID, pinned.ownerScope)
	if err != nil {
		if errors.Is(err, ErrBindTargetMismatch) {
			return ErrBindSnapshotDrift
		}
		return err
	}
	if afterSnap.OwnerScope != pinned.ownerScope ||
		afterSnap.AccessRevision != pinned.accessRevision ||
		strings.TrimSpace(afterSnap.CredentialID) != pinned.currentCredentialID ||
		afterSnap.Bound != pinned.bound ||
		afterSnap.BoundToCallerSession != pinned.boundToCaller {
		return ErrBindSnapshotDrift
	}
	return nil
}

func validateExpectedBindEndpoints(
	rc *runtime.ResolvedContext,
	local *ownercontract.LocalWorkspaceInfo,
	wsStatus ownercontract.WorkspaceStatusResponse,
	opts BindOptions,
) error {
	if expWS := strings.TrimSpace(opts.ExpectedWorkspaceID); expWS != "" && strings.TrimSpace(local.WorkspaceID) != expWS {
		return ErrBindTargetMismatch
	}
	if wsID := strings.TrimSpace(wsStatus.WorkspaceID); wsID != "" && wsID != strings.TrimSpace(local.WorkspaceID) {
		return ErrBindTargetMismatch
	}
	if expServer := strings.TrimSpace(opts.ExpectedServer); expServer != "" {
		if !canonicalURLsEqual(local.APIBase, expServer) || !canonicalURLsEqual(rc.APIBase, expServer) {
			return ErrBindTargetMismatch
		}
	}
	if expConn := strings.TrimSpace(opts.ExpectedConnector); expConn != "" {
		if !canonicalURLsEqual(local.ConnectorBase, expConn) {
			return ErrBindTargetMismatch
		}
		if strings.TrimSpace(rc.ConnectorBase) != "" && !canonicalURLsEqual(rc.ConnectorBase, expConn) {
			return ErrBindTargetMismatch
		}
	}
	return nil
}

func canonicalURLsEqual(a, b string) bool {
	normA, okA := runtime.NormalizeCanonicalServerURL(a)
	normB, okB := runtime.NormalizeCanonicalServerURL(b)
	return okA && okB && normA == normB
}

func requireBindConfirmation(
	ctx context.Context,
	inv *clikit.Invocation,
	confirmFn runtime.ConfirmFunc,
	pinned bindConfirmationSnapshot,
	replaceCAS effectiveReplacementCAS,
) error {
	if !IsInteractiveInput(inv) {
		return clikit.UsageWithHint(
			"explicit confirmation is required to bind the local workspace in non-interactive mode",
			"pass --yes to confirm binding, or run interactively in a terminal",
		)
	}
	confirmed, err := promptBindConfirmationWithMigration(
		ctx, inv, confirmFn,
		pinned.workspaceID, pinned.apiBase, pinned.userID, pinned.teamID, formatOwnerScope(pinned.ownerScope),
		replaceCAS,
	)
	if err != nil {
		return err
	}
	if !confirmed {
		return newBindCanceledError()
	}
	return nil
}

func executeWorkspaceBind(
	ctx context.Context,
	rpc *clikit.RPC,
	rc *runtime.ResolvedContext,
	wsStatus ownercontract.WorkspaceStatusResponse,
	pinned bindConfirmationSnapshot,
	replaceCAS effectiveReplacementCAS,
	opts BindOptions,
) (BindSessionResult, error) {
	linkTenantID := resolveBindLinkTenantID(rc, wsStatus, opts)

	// Reconcile when the server already holds a native binding for this exact
	// caller session without replaying a remote mutation; reject if another
	// session holds the active binding.
	if pinned.bound {
		return reconcileExistingRemoteBinding(ctx, rc, pinned, linkTenantID)
	}

	if revErr := verifyPinnedOwnerSnapshot(ctx, rc.AccessProvider, pinned); revErr != nil {
		return BindSessionResult{}, wrapDriftError(revErr)
	}
	expectedAccessRev := pinned.accessRevision
	expectedCtxGen := clampUint64ToInt64(pinned.contextGeneration)
	bindResp, err := workspacev1connect.NewWorkspaceNativeBindingServiceClient(rpc.Conn()).BindWorkspaceNativeSession(
		ctx,
		&workspacev1.BindWorkspaceNativeSessionRequest{
			WorkspaceId:                pinned.workspaceID,
			ExpectedCredentialId:       "",
			NativeSessionId:            pinned.sessionID,
			ExpectedOwnerScope:         pinned.ownerScope,
			ExpectedContextGeneration:  expectedCtxGen,
			ExpectedAccessRevision:     &expectedAccessRev,
			ReplaceSessionWorkspaceId:  replaceCAS.workspaceID,
			ReplaceSessionCredentialId: replaceCAS.credentialID,
		},
	)
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageRemoteBind, Err: err}
	}
	credID := strings.TrimSpace(bindResp.GetCredentialId())
	respWorkspaceID := strings.TrimSpace(bindResp.GetWorkspaceId())
	if credID == "" || ContainsSecretMarker(credID) || !bindResp.GetBound() || respWorkspaceID != pinned.workspaceID {
		return BindSessionResult{}, &BindError{
			Stage: BindStageRemoteConfirm,
			Err:   clikit.Configf("server did not confirm workspace native session binding"),
		}
	}
	return persistLocalBindLink(ctx, rc, pinned, credID, linkTenantID)
}

func reconcileExistingRemoteBinding(
	ctx context.Context,
	rc *runtime.ResolvedContext,
	pinned bindConfirmationSnapshot,
	linkTenantID string,
) (BindSessionResult, error) {
	if !pinned.boundToCaller || pinned.currentCredentialID == "" {
		return BindSessionResult{}, &BindError{Stage: BindStageLookup, Err: ErrActiveBindingConflict}
	}
	if revErr := verifyPinnedOwnerSnapshot(ctx, rc.AccessProvider, pinned); revErr != nil {
		return BindSessionResult{}, wrapDriftError(revErr)
	}
	return persistLocalBindLink(ctx, rc, pinned, pinned.currentCredentialID, linkTenantID)
}

// InspectRemoteBindTarget fetches the remote workspace lifecycle, owner scope,
// and native binding CAS snapshot before confirmation or mutation.
func InspectRemoteBindTarget(
	ctx context.Context,
	rpc *clikit.RPC,
	workspaceID string,
	wantScope workspacev1.WorkspaceOwnerScope,
) (RemoteBindSnapshot, error) {
	wsResp, err := workspacev1connect.NewWorkspaceServiceClient(rpc.Conn()).GetWorkspace(
		ctx,
		&workspacev1.GetWorkspaceRequest{WorkspaceId: workspaceID},
	)
	if err != nil {
		return RemoteBindSnapshot{}, err
	}
	ws := wsResp.GetWorkspace()
	if ws == nil || strings.TrimSpace(ws.GetId()) != workspaceID {
		return RemoteBindSnapshot{}, ErrBindTargetMismatch
	}
	if ws.GetLifecycle() != workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED {
		return RemoteBindSnapshot{}, ErrWorkspaceNotActive
	}
	bindingResp, err := workspacev1connect.NewWorkspaceNativeBindingServiceClient(rpc.Conn()).GetWorkspaceNativeBinding(
		ctx,
		&workspacev1.GetWorkspaceNativeBindingRequest{WorkspaceId: workspaceID},
	)
	if err != nil {
		return RemoteBindSnapshot{}, err
	}
	expectedScope := bindingResp.GetOwnerScope()
	if ContainsSecretMarker(bindingResp.GetCredentialId()) {
		return RemoteBindSnapshot{}, ErrBindTargetMismatch
	}
	if expectedScope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED {
		expectedScope = ws.GetOwnerScope()
	}
	if expectedScope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED ||
		(ws.GetOwnerScope() != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED && ws.GetOwnerScope() != expectedScope) ||
		(wantScope != workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED && wantScope != expectedScope) {
		return RemoteBindSnapshot{}, ErrBindTargetMismatch
	}
	return RemoteBindSnapshot{
		WorkspaceID:          workspaceID,
		OwnerScope:           expectedScope,
		AccessRevision:       bindingResp.GetAccessRevision(),
		Bound:                bindingResp.GetBound(),
		BoundToCallerSession: bindingResp.GetBoundToCallerSession(),
		CredentialID:         strings.TrimSpace(bindingResp.GetCredentialId()),
	}, nil
}

func resolveBindLinkTenantID(
	rc *runtime.ResolvedContext,
	wsStatus ownercontract.WorkspaceStatusResponse,
	opts BindOptions,
) string {
	if t := strings.TrimSpace(wsStatus.TenantID); t != "" {
		return t
	}
	if t := strings.TrimSpace(opts.ExpectedTenantID); t != "" {
		return t
	}
	return strings.TrimSpace(rc.TeamID)
}

func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func persistLocalBindLink(
	ctx context.Context,
	rc *runtime.ResolvedContext,
	pinned bindConfirmationSnapshot,
	credID, linkTenantID string,
) (BindSessionResult, error) {
	ipcResp, err := rc.AccessProvider.BindLink(ctx, ownercontract.LinkBindingRequest{
		WorkspaceID:      pinned.workspaceID,
		CredentialID:     credID,
		APIBase:          pinned.apiBase,
		ConnectorBase:    pinned.connectorBase,
		ExpectedRevision: pinned.revision,
		LinkTenantID:     linkTenantID,
		ForceVerify:      true,
	})
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageLocalBindLink, Err: runtime.MapOwnerError(err)}
	}
	if !ipcResp.Bound || strings.TrimSpace(ipcResp.WorkspaceID) != pinned.workspaceID ||
		strings.TrimSpace(ipcResp.CredentialID) != credID {
		return BindSessionResult{}, &BindError{
			Stage: BindStageLocalBindLink,
			Err:   clikit.Configf("local daemon did not confirm workspace link binding"),
		}
	}
	res := BindSessionResult{
		WorkspaceID:  ipcResp.WorkspaceID,
		CredentialID: ipcResp.CredentialID,
		SessionID:    pinned.sessionID,
		LinkTenantID: linkTenantID,
		Bound:        ipcResp.Bound,
		Revision:     ipcResp.Revision,
	}
	if wsStatus, statusErr := rc.AccessProvider.WorkspaceStatus(ctx); statusErr == nil {
		res.LinkState = wsStatus.LinkState
		res.ConnectionGeneration = wsStatus.ConnectionGeneration
		res.Ready = wsStatus.Ready
		if strings.TrimSpace(wsStatus.LinkTenantID) != "" {
			res.LinkTenantID = strings.TrimSpace(wsStatus.LinkTenantID)
		}
	}
	return res, nil
}

func readYesNoPrompt(r io.Reader, w io.Writer, label string) (bool, error) {
	for attempt := range maxFallbackConfirmTries {
		if _, err := fmt.Fprint(w, label); err != nil {
			return false, err
		}
		line, err := readConfirmLine(r)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		if errors.Is(err, io.EOF) && line == "" {
			return false, nil
		}
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		switch strings.ToLower(line) {
		case "", "n", "no":
			return false, nil
		case "y", "yes":
			return true, nil
		default:
			if attempt+1 >= maxFallbackConfirmTries {
				return false, clikit.Configf("confirmation aborted after invalid responses")
			}
			_, _ = fmt.Fprintln(w, "Please enter y or n and press Enter.")
		}
	}
	return false, nil
}

func readConfirmLine(r io.Reader) (string, error) {
	if br, ok := r.(*bufio.Reader); ok {
		return br.ReadString('\n')
	}
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if buf[0] == '\n' {
				return b.String(), nil
			}
			b.WriteByte(buf[0])
		}
		if err != nil {
			return b.String(), err
		}
	}
}

func bindSessionFields(res BindSessionResult) clikit.Fields {
	fields := clikit.Fields{
		{Key: "workspace_id", Value: res.WorkspaceID},
		{Key: "credential_id", Value: res.CredentialID},
		{Key: "session_id", Value: res.SessionID},
		{Key: "bound", Value: strconv.FormatBool(res.Bound)},
	}
	if res.AlreadyBound {
		fields = append(fields, clikit.Field{Key: "already_bound", Value: "true"})
	}
	if res.LinkTenantID != "" {
		fields = append(fields, clikit.Field{Key: "link_tenant_id", Value: res.LinkTenantID})
	}
	if res.LinkState != "" {
		fields = append(fields, clikit.Field{Key: "link_state", Value: res.LinkState})
	}
	if res.Ready {
		fields = append(fields, clikit.Field{Key: "ready", Value: "true"})
	}
	if res.Revision > 0 {
		fields = append(fields, clikit.Field{Key: "revision", Value: strconv.FormatUint(res.Revision, 10)})
	}
	return fields
}
