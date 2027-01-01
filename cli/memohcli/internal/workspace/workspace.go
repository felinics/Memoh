package workspace

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clientdist"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	scopeUser        = "user"
	unknownLabel     = "unknown"
	flagName         = "name"
	flagWorkdir      = "workdir"
	flagScope        = "scope"
	flagPowerShell   = "powershell"
	flagForSetup     = "for-setup"
	maxConnectName   = 120
	maxEnrollCodeLen = 256
)

type connectGuideResult struct {
	Server     string `json:"server"`
	Command    string `json:"command"`
	OwnerScope string `json:"owner_scope"`
	NextStep   string `json:"next_step"`
}

type connectOptions struct {
	scope    workspacev1.WorkspaceOwnerScope
	name     string
	workdir  string
	forSetup bool
}

// NewCommand builds the workspace command group (aliased as environment).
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
		Name:    "workspace",
		Aliases: []string{"environment"},
		Short:   "Manage connected workspaces and environments",
	}
	cmd.Add(
		clikit.Unary("list", "List your private and team-shared workspaces", wsClient, workspacev1connect.WorkspaceServiceClient.ListWorkspaces, readOnlyAuth,
			clikit.Render(func(inv *clikit.Invocation, res *workspacev1.ListWorkspacesResponse) error {
				return inv.Print(clikit.Result{Data: res, View: workspaceListTable(res.GetItems())})
			})),
		clikit.Unary("get", "Show details of a workspace", wsClient, workspacev1connect.WorkspaceServiceClient.GetWorkspace, clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), readOnlyAuth),
		connectCommand(rt),
		bindSessionCommand(rt),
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
		Short: "Show native client setup instructions or issue a one-time connection code (private by default)",
		Long: "Prints the secret-free native installer download and setup command for the target project.\n" +
			"In an interactive terminal, it also issues a separate one-time connection code.\n" +
			"Using this code requires an active native session on the target machine and confirmation in its terminal.\n" +
			"With --json or redirected output, no code is issued. Pipe --for-setup to memoh setup to pass a code directly.",
		Flags: []clikit.FlagSpec{
			{Name: flagPowerShell, Type: clikit.FlagBool, Description: "Generate a Windows PowerShell command"},
			{Name: flagForSetup, Type: clikit.FlagBool, Description: "Write only the single-use code to a pipe for memoh setup"},
			{Name: flagName, Type: clikit.FlagString, Description: "Optional display name for the connected device"},
			{Name: flagWorkdir, Type: clikit.FlagString, Description: "Optional initial working directory on the target machine"},
			scopeFlag(),
		},
		Examples: []string{
			runtime.AppName + " workspace connect",
			runtime.AppName + " environment connect",
			runtime.AppName + " workspace connect --name my-laptop --workdir /path/to/repo --scope user",
			runtime.AppName + " workspace connect --name build-box --scope tenant",
			runtime.AppName + " workspace connect --json",
			"memoh workspace connect --for-setup --server https://example.com | memoh setup --server https://example.com",
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			return runConnect(ctx, rt, inv)
		},
	}
}

// A setup code is a bearer secret. Check the destination before asking the
// server to issue one; never let a formatter, a terminal or a file receive it.
func isPipe(w io.Writer) bool {
	out, ok := w.(*os.File)
	if !ok || out == nil {
		return false
	}
	stat, err := out.Stat()
	return err == nil && stat.Mode()&os.ModeNamedPipe != 0
}

func parseConnectOptions(inv *clikit.Invocation) (connectOptions, error) {
	for _, key := range []string{flagScope, flagName, flagWorkdir, runtime.FlagServer} {
		if ContainsSecretMarker(inv.String(key)) {
			return connectOptions{}, clikit.Usagef("invalid --%s value", key)
		}
	}
	scope, err := parseOwnerScopeFlag(inv.String(flagScope))
	if err != nil {
		return connectOptions{}, err
	}
	name, err := validateConnectName(inv.String(flagName))
	if err != nil {
		return connectOptions{}, err
	}
	workdir, err := connectcommand.ValidateWorkdir(inv.String(flagWorkdir))
	if err != nil {
		return connectOptions{}, clikit.Usagef("invalid --workdir value")
	}
	forSetup := inv.Bool(flagForSetup)
	if forSetup && (inv.Bool(flagPowerShell) || inv.JSON() || inv.FlagSet(flagWorkdir) || !isPipe(inv.Stdout)) {
		return connectOptions{}, clikit.Usagef("pipe --for-setup to memoh setup without --json, --powershell or --workdir; pass --workdir to setup")
	}
	return connectOptions{scope: scope, name: name, workdir: workdir, forSetup: forSetup}, nil
}

func resolveConnectServerOrigin(inv *clikit.Invocation, fallbackURL string) (string, error) {
	raw := fallbackURL
	if inv.FlagSet(runtime.FlagServer) {
		raw = inv.String(runtime.FlagServer)
	}
	return clikit.ParseWorkspaceOrigin(raw)
}

func runConnect(ctx context.Context, rt *runtime.Runtime, inv *clikit.Invocation) error {
	opts, err := parseConnectOptions(inv)
	if err != nil {
		return err
	}
	rpc, err := rt.RPC(ctx, inv, true)
	if err != nil {
		return err
	}
	serverOrigin := ""
	if inv.FlagSet(runtime.FlagServer) {
		serverOrigin, err = clikit.ParseWorkspaceOrigin(inv.String(runtime.FlagServer))
		if err != nil {
			return err
		}
	}
	// Never issue an enrollment token for JSON or redirected non-TTY output.
	if !opts.forSetup && (inv.JSON() || !clikit.IsTerminal(inv.Stdout)) {
		guideOrigin, originErr := resolveConnectServerOrigin(inv, rpc.BaseURL())
		if originErr != nil {
			return originErr
		}
		return printConnectGuide(ctx, inv, guideOrigin, opts.workdir, opts.scope)
	}
	client := workspacev1connect.NewWorkspacePairingServiceClient(rpc.Conn())
	resp, err := client.CreateConnectToken(ctx, &workspacev1.CreateConnectTokenRequest{
		Name:         opts.name,
		Workdir:      opts.workdir,
		ServerOrigin: serverOrigin,
		OwnerScope:   opts.scope,
	})
	if err != nil {
		return err
	}
	if opts.forSetup {
		return printSetupToken(inv.Stdout, resp.GetToken())
	}
	return printInteractiveConnectResponse(inv, resp, opts.workdir, opts.scope)
}

func validateConnectName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if utf8.RuneCountInString(trimmed) > maxConnectName || connectcommand.HasDisallowedControl(trimmed) {
		return "", clikit.Usagef("invalid --name value")
	}
	return trimmed, nil
}

func printConnectGuide(ctx context.Context, inv *clikit.Invocation, serverOrigin, workdir string, scope workspacev1.WorkspaceOwnerScope) error {
	tenantScope := scope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	normOrigin, ok := connectcommand.NormalizeOrigin(serverOrigin)
	if !ok || ContainsSecretMarker(normOrigin) {
		return clikit.UsageWithHint("invalid --server value", "use HTTPS or a localhost/loopback HTTP origin")
	}
	target, err := resolveClientInstallTarget(ctx)
	if err != nil {
		return err
	}
	command, err := connectcommand.Format(target, normOrigin, workdir, tenantScope, inv.Bool(flagPowerShell))
	if err != nil {
		return clikit.Usagef("unable to format install command")
	}
	if inv.JSON() {
		return inv.Print(clikit.Result{
			Data: connectGuideResult{
				Server:     normOrigin,
				Command:    command,
				OwnerScope: formatOwnerScope(scope),
				NextStep:   connectcommand.CLINextStep,
			},
		})
	}
	_, err = fmt.Fprintf(inv.Stdout, "Run this command on the target machine:\n\n%s\n\n%s\n", command, connectcommand.CLINextStep)
	return err
}

func resolveClientInstallTarget(ctx context.Context) (clientdist.InstallTarget, error) {
	rawBase := strings.TrimSpace(clientdist.DefaultPublicBaseURL)
	if rawBase == "" {
		return clientdist.InstallTarget{}, clikit.Configf("client download base URL is not configured")
	}
	baseURL, err := clientdist.NormalizeBaseURL(rawBase)
	if err != nil {
		return clientdist.InstallTarget{}, clikit.Configf("client download base URL is invalid")
	}
	var client *http.Client
	if strings.HasPrefix(baseURL, "https://") {
		client = clientdist.NewHTTPClient()
	}
	resolved, err := clientdist.FetchRelease(ctx, client, baseURL)
	if err != nil {
		return clientdist.InstallTarget{}, clikit.Configf("unable to fetch client release metadata")
	}
	return resolved.InstallTarget(), nil
}

func printSetupToken(w io.Writer, token string) error {
	if !validEnrollmentToken(token) {
		return clikit.Configf("invalid enrollment response")
	}
	_, err := fmt.Fprintln(w, token)
	return err
}

func printInteractiveConnectResponse(inv *clikit.Invocation, resp *workspacev1.CreateConnectTokenResponse, workdir string, scope workspacev1.WorkspaceOwnerScope) error {
	token := resp.GetToken()
	if !validEnrollmentToken(token) {
		return clikit.Configf("invalid enrollment response")
	}
	powerShell := inv.Bool(flagPowerShell)
	command := resp.GetCommand()
	if powerShell {
		command = resp.GetPowershellCommand()
	}
	allowTenant := scope == workspacev1.WorkspaceOwnerScope_WORKSPACE_OWNER_SCOPE_TENANT
	if ContainsSecretMarker(command) || !connectcommand.VerifyCanonicalForIntent(clientdist.DefaultPublicBaseURL, resp.GetServerOrigin(), workdir, allowTenant, powerShell, command) {
		return clikit.Configf("server returned an invalid install command")
	}
	expiresAt := ""
	if ts := resp.GetExpiresAt(); ts != nil && ts.IsValid() {
		expiresAt = ts.AsTime().UTC().Format(time.RFC3339)
	}
	return printInteractiveConnect(inv.Stdout, command, token, expiresAt)
}

func printInteractiveConnect(w io.Writer, command, token, expiresAt string) error {
	_, err := fmt.Fprintf(
		w,
		"Run this command on a machine already signed in to this server and team:\n\n%s\n\nWhen prompted, paste this one-time connection code:\n\n%s\n\nConfirm the account and team in the terminal before setup uses the code.\nExpires at: %s\nDo not share the code or paste it into a command.\n",
		command,
		token,
		expiresAt,
	)
	return err
}

func validEnrollmentToken(token string) bool {
	payload, ok := strings.CutPrefix(token, "mc_enr_")
	return ok && payload != "" && len(token) <= maxEnrollCodeLen && !ContainsSecretMarker(payload) &&
		!connectcommand.HasDisallowedControl(payload) && !strings.Contains(payload, " ")
}

// ContainsSecretMarker rejects credentials in workspace metadata and terminal output.
func ContainsSecretMarker(value string) bool {
	lower := strings.ToLower(value)
	for _, marker := range []string{"mc_penr_", "mc_enr_", "mc_wk_", "mc_pat_", "mc_tk_", "mc_ng_", "mc_nta_", "mc_ntc_", "mc_ntl_"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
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
