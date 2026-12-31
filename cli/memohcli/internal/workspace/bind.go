package workspace

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"
	"golang.org/x/term"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	flagYes                = "yes"
	staticCredentialPrefix = "mc_wk_"

	BindStageResolve        BindStage = "resolve"
	BindStageAccess         BindStage = "access"
	BindStageLookup         BindStage = "lookup"
	BindStageVerifyRevision BindStage = "verify_revision"
	BindStageRemoteBind     BindStage = "remote_bind"
	BindStageRemoteConfirm  BindStage = "remote_confirm"
	BindStageLocalBindLink  BindStage = "local_bind_link"
)

var (
	// ErrStaticCredentialMissing reports that the workspace has no active static
	// machine credential (mc_wk_*) to replace during setup-time session binding.
	ErrStaticCredentialMissing = errors.New("workspace has no active static machine credential")
	// ErrBindTargetMismatch reports that the daemon's local workspace target does
	// not match the expected workspace or endpoint origins.
	ErrBindTargetMismatch = errors.New("local workspace target does not match expected setup target")
	// ErrBindTeamMismatch reports that the active owner session team does not match
	// the expected workspace tenant.
	ErrBindTeamMismatch = errors.New("active owner session team does not match expected workspace tenant")
	// ErrOtherWorkspaceBound reports that another workspace on this host is already
	// bound to the active native session.
	ErrOtherWorkspaceBound = errors.New("another workspace is already bound to the active owner session")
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
	Yes                     bool
	RequireStaticCredential bool
	ExpectedWorkspaceID     string
	ExpectedTenantID        string
	ExpectedServer          string
	ExpectedConnector       string
}

// BindSessionResult holds sanitized non-secret output for an explicit workspace
// native-session binding.
type BindSessionResult struct {
	WorkspaceID  string `json:"workspace_id"`
	CredentialID string `json:"credential_id"`
	SessionID    string `json:"session_id"`
	Bound        bool   `json:"bound"`
	AlreadyBound bool   `json:"already_bound,omitempty"`
	Revision     uint64 `json:"revision,omitzero"`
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
// origin matching, explicit user confirmation, CAS credential lookup, revision
// verification, server-side binding, and local daemon IPC persistence.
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
	rc, local, err := resolveBindTarget(ctx, rt, inv)
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageResolve, Err: err}
	}
	if err := validateExpectedBindTarget(rc, local, opts); err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageResolve, Err: err}
	}
	if local.Bound && strings.TrimSpace(local.CredentialID) != "" {
		return BindSessionResult{
			WorkspaceID:  local.WorkspaceID,
			CredentialID: local.CredentialID,
			SessionID:    rc.SessionID,
			Bound:        true,
			AlreadyBound: true,
			Revision:     rc.Revision,
		}, nil
	}
	if opts.RequireStaticCredential && rc.OwnerLinkBound && !local.Bound {
		return BindSessionResult{}, &BindError{Stage: BindStageResolve, Err: ErrOtherWorkspaceBound}
	}
	if !opts.Yes {
		if confirmErr := requireBindConfirmation(inv, local.WorkspaceID, rc.APIBase, rc.UserID, rc.TeamID); confirmErr != nil {
			return BindSessionResult{}, confirmErr
		}
	}
	return executeWorkspaceBind(ctx, rt, inv, rc, local, opts)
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
func PromptBindConfirmation(inv *clikit.Invocation, workspaceID, server, userID, teamID string) (bool, error) {
	if !IsInteractiveInput(inv) {
		return false, nil
	}
	_, _ = fmt.Fprintf(
		inv.Stderr,
		"Bind local workspace to your native device session:\n"+
			"  workspace_id: %s\n"+
			"  server:       %s\n"+
			"  user_id:      %s\n"+
			"  team_id:      %s\n"+
			"Note: signing out on this device will also disconnect this workspace link.\n",
		workspaceID, server, userID, teamID,
	)
	return readYesNoPrompt(inv.Stdin, inv.Stderr, "Bind this workspace to the current session? [y/N]: ")
}

func resolveBindTarget(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
) (*runtime.ResolvedContext, *ownercontract.LocalWorkspaceInfo, error) {
	rc, err := rt.Resolve(ctx, inv)
	if err != nil {
		return nil, nil, err
	}
	if rc.Source != runtime.AuthSourceOwnerDaemon {
		return nil, nil, clikit.ConfigWithHint(
			"binding a local workspace requires an active native owner daemon session",
			fmt.Sprintf("omit --token/--profile, ensure the local daemon is running, and run '%s config login'", runtime.AppName),
		)
	}
	if rc.OwnerUnavailable || rc.OwnerErr != nil || rc.AccessProvider == nil {
		if rc.OwnerErr != nil {
			return nil, nil, runtime.MapOwnerError(rc.OwnerErr)
		}
		return nil, nil, runtime.MapOwnerError(ownercontract.ErrDaemonUnavailable)
	}
	if rc.OwnerMode != ownercontract.ModeActive {
		return nil, nil, runtime.OwnerModeError(rc.OwnerMode, rc.Revision)
	}
	if err := runtime.CheckOwnerServerMatch(rc.ExplicitServer, rc.APIBase); err != nil {
		return nil, nil, err
	}
	local := rc.LocalWorkspace
	if local == nil || strings.TrimSpace(local.WorkspaceID) == "" ||
		strings.TrimSpace(local.APIBase) == "" || strings.TrimSpace(local.ConnectorBase) == "" {
		return nil, nil, clikit.ConfigWithHint(
			"no locally registered workspace found on this daemon",
			fmt.Sprintf("run '%s setup' first to register a workspace on this machine", runtime.AppName),
		)
	}
	if err := runtime.CheckOwnerServerMatch(local.APIBase, rc.APIBase); err != nil {
		return nil, nil, clikit.ConfigWithHint(
			"local workspace server does not match the active native owner session",
			"sign in to the same server as the local workspace registration before binding",
		)
	}
	return rc, local, nil
}

func validateExpectedBindTarget(
	rc *runtime.ResolvedContext,
	local *ownercontract.LocalWorkspaceInfo,
	opts BindOptions,
) error {
	if expWS := strings.TrimSpace(opts.ExpectedWorkspaceID); expWS != "" && strings.TrimSpace(local.WorkspaceID) != expWS {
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
	if expTenant := strings.TrimSpace(opts.ExpectedTenantID); expTenant != "" && strings.TrimSpace(rc.TeamID) != expTenant {
		return ErrBindTeamMismatch
	}
	return nil
}

func canonicalURLsEqual(a, b string) bool {
	normA, okA := runtime.NormalizeCanonicalServerURL(a)
	normB, okB := runtime.NormalizeCanonicalServerURL(b)
	return okA && okB && normA == normB
}

func requireBindConfirmation(inv *clikit.Invocation, workspaceID, server, userID, teamID string) error {
	if !IsInteractiveInput(inv) {
		return clikit.UsageWithHint(
			"explicit confirmation is required to bind the local workspace in non-interactive mode",
			"pass --yes to confirm binding, or run interactively in a terminal",
		)
	}
	confirmed, err := PromptBindConfirmation(inv, workspaceID, server, userID, teamID)
	if err != nil {
		return err
	}
	if !confirmed {
		return clikit.Configf("workspace binding canceled; existing local registration left unchanged")
	}
	return nil
}

func executeWorkspaceBind(
	ctx context.Context,
	rt *runtime.Runtime,
	inv *clikit.Invocation,
	rc *runtime.ResolvedContext,
	local *ownercontract.LocalWorkspaceInfo,
	opts BindOptions,
) (BindSessionResult, error) {
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageAccess, Err: err}
	}
	expectedCredID, err := lookupActiveCredentialID(ctx, rpc, local.WorkspaceID, opts.RequireStaticCredential)
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageLookup, Err: err}
	}
	if revErr := rt.VerifyRevision(ctx, inv); revErr != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageVerifyRevision, Err: revErr}
	}
	bindResp, err := workspacev1connect.NewWorkspaceNativeBindingServiceClient(rpc.Conn()).BindWorkspaceNativeSession(
		ctx,
		&workspacev1.BindWorkspaceNativeSessionRequest{
			WorkspaceId:          local.WorkspaceID,
			ExpectedCredentialId: expectedCredID,
			NativeSessionId:      rc.SessionID,
		},
	)
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageRemoteBind, Err: err}
	}
	credID := strings.TrimSpace(bindResp.GetCredentialId())
	respWorkspaceID := strings.TrimSpace(bindResp.GetWorkspaceId())
	if credID == "" || !bindResp.GetBound() || respWorkspaceID != local.WorkspaceID {
		return BindSessionResult{}, &BindError{
			Stage: BindStageRemoteConfirm,
			Err:   clikit.Configf("server did not confirm workspace native session binding"),
		}
	}
	return persistLocalBindLink(ctx, rc, local, credID)
}

func persistLocalBindLink(
	ctx context.Context,
	rc *runtime.ResolvedContext,
	local *ownercontract.LocalWorkspaceInfo,
	credID string,
) (BindSessionResult, error) {
	ipcResp, err := rc.AccessProvider.BindLink(ctx, ownercontract.LinkBindingRequest{
		WorkspaceID:      local.WorkspaceID,
		CredentialID:     credID,
		APIBase:          local.APIBase,
		ConnectorBase:    local.ConnectorBase,
		ExpectedRevision: rc.Revision,
	})
	if err != nil {
		return BindSessionResult{}, &BindError{Stage: BindStageLocalBindLink, Err: runtime.MapOwnerError(err)}
	}
	if !ipcResp.Bound || strings.TrimSpace(ipcResp.WorkspaceID) != local.WorkspaceID ||
		strings.TrimSpace(ipcResp.CredentialID) != credID {
		return BindSessionResult{}, &BindError{
			Stage: BindStageLocalBindLink,
			Err:   clikit.Configf("local daemon did not confirm workspace link binding"),
		}
	}
	return BindSessionResult{
		WorkspaceID:  ipcResp.WorkspaceID,
		CredentialID: ipcResp.CredentialID,
		SessionID:    rc.SessionID,
		Bound:        ipcResp.Bound,
		Revision:     ipcResp.Revision,
	}, nil
}

func lookupActiveCredentialID(
	ctx context.Context,
	rpc *clikit.RPC,
	workspaceID string,
	requireStatic bool,
) (string, error) {
	resp, err := workspacev1connect.NewMachineCredentialServiceClient(rpc.Conn()).GetWorkspaceCredential(
		ctx,
		&workspacev1.GetWorkspaceCredentialRequest{WorkspaceId: workspaceID},
	)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeNotFound {
			if requireStatic {
				return "", ErrStaticCredentialMissing
			}
			return "", nil
		}
		return "", err
	}
	cred := resp.GetCredential()
	if !requireStatic {
		if cred != nil {
			return strings.TrimSpace(cred.GetId()), nil
		}
		return "", nil
	}
	if cred == nil ||
		strings.TrimSpace(cred.GetId()) == "" ||
		strings.TrimSpace(cred.GetWorkspaceId()) != workspaceID ||
		cred.GetRevokedAt() != nil ||
		!strings.HasPrefix(strings.TrimSpace(cred.GetTokenPrefix()), staticCredentialPrefix) {
		return "", ErrStaticCredentialMissing
	}
	return strings.TrimSpace(cred.GetId()), nil
}

func readYesNoPrompt(r io.Reader, w io.Writer, label string) (bool, error) {
	if _, err := fmt.Fprint(w, label); err != nil {
		return false, err
	}
	line, err := readConfirmLine(r)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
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
	if res.Revision > 0 {
		fields = append(fields, clikit.Field{Key: "revision", Value: strconv.FormatUint(res.Revision, 10)})
	}
	return fields
}
