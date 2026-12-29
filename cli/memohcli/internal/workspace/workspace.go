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

// NewCommand builds the workspace command group.
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	cmd := &clikit.Command{
		Name:  "workspace",
		Short: "Generate commands to connect devices to a team workspace",
	}
	cmd.Add(connectCommand(rt))
	return cmd
}

func connectCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "connect",
		Short: "Issue a one-line command to connect a new device",
		Long: "Issues a short-lived single-use enrollment token for the active team and prints\n" +
			"a ready-to-run single-line memoh-client daemon connect command.\n\n" +
			"Run the printed command on the target machine to register the workspace,\n" +
			"enable file access for the working directory, and start the daemon immediately.",
		Flags: []clikit.FlagSpec{
			{Name: flagName, Type: clikit.FlagString, Description: "Optional display name for the connected device"},
			{Name: flagWorkdir, Type: clikit.FlagString, Description: "Optional initial working directory on the target machine"},
		},
		Examples: []string{
			runtime.AppName + " workspace connect",
			runtime.AppName + " workspace connect --name my-laptop --workdir /path/to/repo",
			runtime.AppName + " workspace connect --json",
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
