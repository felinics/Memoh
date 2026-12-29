package workspace

import (
	"context"
	"fmt"
	"strings"
	"time"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	scopeUser    = "user"
	unknownLabel = "unknown"
	flagName     = "name"
	flagWorkdir  = "workdir"
	flagScope    = "scope"
)

type connectResult struct {
	EnrollmentID string `json:"enrollment_id"`
	Server       string `json:"server"`
	Command      string `json:"command"`
	ExpiresAt    string `json:"expires_at,omitempty"`
	Name         string `json:"name,omitempty"`
	OwnerScope   string `json:"owner_scope,omitempty"`
}

// NewCommand builds the environment command group (aliased as workspace).
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	wsClient := func(ctx context.Context, inv *clikit.Invocation) (workspacev1connect.WorkspaceServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return workspacev1connect.NewWorkspaceServiceClient(rpc.Conn()), nil
	}
	readOnlyAuth := clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true})
	writeAuth := clikit.Annotate(clikit.Annotations{RequiresAuth: true})
	destructiveAuth := clikit.Annotate(clikit.Annotations{Destructive: true, RequiresAuth: true})

	cmd := &clikit.Command{
		Name:    "environment",
		Aliases: []string{"workspace"},
		Short:   "Manage connected team environments and workspaces",
	}
	cmd.Add(
		clikit.Unary("list", "List your private and team-shared workspaces", wsClient, workspacev1connect.WorkspaceServiceClient.ListWorkspaces, readOnlyAuth,
			clikit.Render(func(inv *clikit.Invocation, res *workspacev1.ListWorkspacesResponse) error {
				return inv.Print(clikit.Result{Data: res, View: workspaceListTable(res.GetItems())})
			})),
		clikit.Unary("get", "Show details of a workspace", wsClient, workspacev1connect.WorkspaceServiceClient.GetWorkspace, clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), readOnlyAuth),
		connectCommand(rt),
		clikit.Unary("rename", "Rename a workspace", wsClient, workspacev1connect.WorkspaceServiceClient.RenameWorkspace, clikit.OptionalArgs("workspace_id", "name"), clikit.Require("workspace_id", "name"), writeAuth),
		clikit.Unary("enable", "Enable a disabled workspace", wsClient, workspacev1connect.WorkspaceServiceClient.EnableWorkspace, clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), writeAuth),
		clikit.Unary("disable", "Disable a workspace", wsClient, workspacev1connect.WorkspaceServiceClient.DisableWorkspace, clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), writeAuth),
		clikit.Unary("remove", "Delete a workspace", wsClient, workspacev1connect.WorkspaceServiceClient.DeleteWorkspace, clikit.Aliases("delete"), clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), destructiveAuth),
		clikit.Unary("register", "Register a machine (private by default)", wsClient, workspacev1connect.WorkspaceServiceClient.RegisterMachine, clikit.OptionalArgs("name"), clikit.Require("name"), writeAuth,
			clikit.Hide("owner_scope"), clikit.ExtraFlagSpecs(scopeFlag()),
			clikit.Prepare(func(_ context.Context, inv *clikit.Invocation, req *workspacev1.RegisterMachineRequest) error {
				scope, err := parseOwnerScopeFlag(inv.String(flagScope))
				req.OwnerScope = scope
				return err
			})),
		clikit.Unary("transfer-scope", "Change ownership to user (yourself) or tenant (shared)", wsClient, workspacev1connect.WorkspaceServiceClient.TransferWorkspaceScope, clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id", "target_scope"), writeAuth),
	)
	return cmd
}

func scopeFlag() clikit.FlagSpec {
	return clikit.FlagSpec{Name: flagScope, Type: clikit.FlagString, Default: scopeUser, Description: "Ownership: user (private) or tenant (shared; requires admin)"}
}

func connectCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "connect",
		Short: "Issue a one-line command to connect a new device (private by default)",
		Long: "Issues a short-lived single-use enrollment token for the active team and prints\n" +
			"a ready-to-run single-line memoh daemon connect command.\n\n" +
			"Run the printed command on the target machine to register the workspace,\n" +
			"enable file access for the working directory, and start the daemon immediately.",
		Flags: []clikit.FlagSpec{
			{Name: flagName, Type: clikit.FlagString, Description: "Optional display name for the connected device"},
			{Name: flagWorkdir, Type: clikit.FlagString, Description: "Optional initial working directory on the target machine"},
			scopeFlag(),
		},
		Examples: []string{
			runtime.AppName + " environment connect",
			runtime.AppName + " workspace connect",
			runtime.AppName + " environment connect --name my-laptop --workdir /path/to/repo --scope user",
			runtime.AppName + " environment connect --name build-box --scope tenant",
			runtime.AppName + " environment connect --json",
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runConnect(ctx, rt, inv)
		},
	}
}

func runConnect(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	scope, err := parseOwnerScopeFlag(inv.String(flagScope))
	if err != nil {
		return err
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	serverOrigin := ""
	if inv.FlagSet(runtime.FlagServer) {
		parsed, parseErr := clikit.ParseWorkspaceOrigin(inv.String(runtime.FlagServer))
		if parseErr != nil {
			return parseErr
		}
		serverOrigin = parsed
	}
	client := workspacev1connect.NewWorkspacePairingServiceClient(rpc.Conn())
	resp, err := client.CreateConnectToken(ctx, &workspacev1.CreateConnectTokenRequest{
		Name:         strings.TrimSpace(inv.String(flagName)),
		Workdir:      strings.TrimSpace(inv.String(flagWorkdir)),
		ServerOrigin: serverOrigin,
		OwnerScope:   scope,
	})
	if err != nil {
		return err
	}
	expiresAt := ""
	if ts := resp.GetExpiresAt(); ts != nil && ts.IsValid() {
		expiresAt = ts.AsTime().UTC().Format(time.RFC3339)
	}
	return inv.Print(clikit.Result{
		Data: connectResult{
			EnrollmentID: resp.GetEnrollmentId(),
			Server:       resp.GetServerOrigin(),
			Command:      resp.GetCommand(),
			ExpiresAt:    expiresAt,
			Name:         resp.GetName(),
			OwnerScope:   formatOwnerScope(resp.GetOwnerScope()),
		},
		View: clikit.Message(resp.GetCommand()),
	})
}

func parseOwnerScopeFlag(raw string) (workspacev1.WorkspaceOwnerScope, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case scopeUser:
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER, nil
	case "tenant":
		return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT, nil
	}
	return workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_UNSPECIFIED, clikit.Usagef("invalid scope %q: must be user or tenant", raw)
}

func formatOwnerScope(scope workspacev1.WorkspaceOwnerScope) string {
	switch scope {
	case workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER:
		return scopeUser
	case workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT:
		return "tenant"
	default:
		return unknownLabel
	}
}

func formatLifecycle(lc workspacev1.WorkspaceLifecycle) string {
	switch lc {
	case workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED:
		return "registered"
	case workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_DISABLED:
		return "disabled"
	case workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_DELETED:
		return "deleted"
	default:
		return unknownLabel
	}
}

func formatAvailability(env *workspacev1.Environment) string {
	if env == nil {
		return unknownLabel
	}
	switch env.GetAvailability() {
	case workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE:
		return "online"
	case workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE:
		return "offline"
	default:
		return unknownLabel
	}
}

func workspaceListTable(items []*workspacev1.Workspace) any {
	if len(items) == 0 {
		return clikit.Message("No workspaces found.")
	}
	rows := make([][]string, 0, len(items))
	for _, item := range items {
		owner := formatOwnerScope(item.GetOwnerScope())
		if item.GetOwnerScope() == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_USER && item.GetOwnerUserId() != "" {
			owner = fmt.Sprintf("user (%s)", item.GetOwnerUserId())
		}
		rows = append(rows, []string{
			item.GetId(),
			item.GetName(),
			owner,
			formatLifecycle(item.GetLifecycle()),
			formatAvailability(item.GetEnvironment()),
		})
	}
	return &clikit.Table{
		Columns: []string{"ID", "NAME", "OWNER", "LIFECYCLE", "STATUS"},
		Rows:    rows,
	}
}
