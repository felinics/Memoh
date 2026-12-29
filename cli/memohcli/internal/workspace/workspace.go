package workspace

import (
	"context"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const connectExampleTeam = "tnt_01j00000000000000000000000"

type connectResult struct {
	Server   string `json:"server"`
	TenantID string `json:"tenant_id"`
	Command  string `json:"command"`
}

// NewCommand builds the workspace command group.
func NewCommand() *clikit.Command {
	cmd := &clikit.Command{
		Name:  "workspace",
		Short: "Generate commands to connect devices to a team workspace",
	}
	cmd.Add(connectCommand())
	return cmd
}

func connectCommand() *clikit.Command {
	return &clikit.Command{
		Name:  "connect",
		Short: "Print a secret-free command to connect a new device",
		Long: "Prints the memoh-client daemon connect command for a trusted HTTPS or loopback HTTP origin\n" +
			"and team tenant ID (tnt_...). This command runs offline without signing in,\n" +
			"reading saved profiles, or contacting the server.\n\n" +
			"Both --server and --team must be passed explicitly on the command line;\n" +
			runtime.EnvServer + ", " + runtime.EnvTeam + ", --" + runtime.FlagToken + ", and --" + runtime.FlagProfile + " are not accepted.\n\n" +
			"Run the printed command on the target device. The owner interactively selects\n" +
			"an absolute working directory (defaulting to the current directory, without\n" +
			"auto-confirm) and approves the pairing request in a trusted browser.",
		Examples: []string{
			runtime.AppName + " workspace connect --server https://memoh.example.com --team " + connectExampleTeam,
			runtime.AppName + " workspace connect --server https://memoh.example.com --team " + connectExampleTeam + " --json",
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true},
		Run:         runConnect,
	}
}

func runConnect(_ context.Context, inv *clikit.Invocation) error {
	if inv.FlagSet(runtime.FlagToken) {
		return clikit.UsageWithHint(
			"--"+runtime.FlagToken+" is not accepted by workspace connect",
			"remove --"+runtime.FlagToken+"; this command runs offline without credentials",
		)
	}
	if inv.FlagSet(runtime.FlagProfile) {
		return clikit.UsageWithHint(
			"--"+runtime.FlagProfile+" is not accepted by workspace connect",
			"remove --"+runtime.FlagProfile+"; this command does not read saved profiles",
		)
	}
	if !inv.FlagSet(runtime.FlagServer) {
		return clikit.UsageWithHint(
			"required flag --"+runtime.FlagServer+" not provided",
			"pass --"+runtime.FlagServer+" https://host[:port]",
		)
	}
	if !inv.FlagSet(runtime.FlagTeam) {
		return clikit.UsageWithHint(
			"required flag --"+runtime.FlagTeam+" not provided",
			"pass --"+runtime.FlagTeam+" tnt_<id>",
		)
	}
	server, err := clikit.ParseWorkspaceOrigin(inv.String(runtime.FlagServer))
	if err != nil {
		return err
	}
	tenantID, err := clikit.ParseWorkspaceTeam(inv.String(runtime.FlagTeam))
	if err != nil {
		return err
	}
	command := formatConnectCommand(server, tenantID)
	return inv.Print(clikit.Result{
		Data: connectResult{
			Server:   server,
			TenantID: tenantID,
			Command:  command,
		},
		View: clikit.Message(command),
	})
}

func formatConnectCommand(server, tenantID string) string {
	arg := server
	if strings.ContainsAny(server, "[]") {
		arg = "'" + server + "'"
	}
	return "memoh-client daemon connect --server " + arg + " --team " + tenantID
}
