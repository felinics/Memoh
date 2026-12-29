package workspace

import (
	"context"
	"strings"
	"time"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	flagName    = "name"
	flagWorkdir = "workdir"
)

type connectResult struct {
	EnrollmentID string `json:"enrollment_id"`
	Server       string `json:"server"`
	Command      string `json:"command"`
	ExpiresAt    string `json:"expires_at,omitempty"`
	Name         string `json:"name,omitempty"`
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
		clikit.Unary("list", "List connected workspaces in the active team", wsClient, workspacev1connect.WorkspaceServiceClient.ListWorkspaces, readOnlyAuth),
		clikit.Unary("get", "Show details of a workspace", wsClient, workspacev1connect.WorkspaceServiceClient.GetWorkspace, clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), readOnlyAuth),
		connectCommand(rt),
		clikit.Unary("rename", "Rename a workspace", wsClient, workspacev1connect.WorkspaceServiceClient.RenameWorkspace, clikit.OptionalArgs("workspace_id", "name"), clikit.Require("workspace_id", "name"), writeAuth),
		clikit.Unary("enable", "Enable a disabled workspace", wsClient, workspacev1connect.WorkspaceServiceClient.EnableWorkspace, clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), writeAuth),
		clikit.Unary("disable", "Disable a workspace", wsClient, workspacev1connect.WorkspaceServiceClient.DisableWorkspace, clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), writeAuth),
		clikit.Unary("remove", "Delete a workspace", wsClient, workspacev1connect.WorkspaceServiceClient.DeleteWorkspace, clikit.Aliases("delete"), clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), destructiveAuth),
		clikit.Unary("register", "Register a new workspace machine", wsClient, workspacev1connect.WorkspaceServiceClient.RegisterMachine, clikit.OptionalArgs("name"), clikit.Require("name"), writeAuth),
	)
	return cmd
}

func connectCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "connect",
		Short: "Issue a one-line command to connect a new device",
		Long: "Issues a short-lived single-use enrollment token for the active team and prints\n" +
			"a ready-to-run single-line memoh daemon connect command.\n\n" +
			"Run the printed command on the target machine to register the workspace,\n" +
			"enable file access for the working directory, and start the daemon immediately.",
		Flags: []clikit.FlagSpec{
			{Name: flagName, Type: clikit.FlagString, Description: "Optional display name for the connected device"},
			{Name: flagWorkdir, Type: clikit.FlagString, Description: "Optional initial working directory on the target machine"},
		},
		Examples: []string{
			runtime.AppName + " environment connect",
			runtime.AppName + " workspace connect",
			runtime.AppName + " environment connect --name my-laptop --workdir /path/to/repo",
			runtime.AppName + " environment connect --json",
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runConnect(ctx, rt, inv)
		},
	}
}

func runConnect(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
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
		},
		View: clikit.Message(resp.GetCommand()),
	})
}
