package script

import (
	"context"
	"os"
	"strconv"
	"strings"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	defaultReadLimit  = 65536
	maxFileInputBytes = 256 << 10
	flagEnv           = "env"
	flagWorkspace     = "workspace"
	flagRun           = "run"
	flagName          = "name"
	flagFile          = "file"
	flagBase          = "base"
	flagScript        = "script"
	flagDescription   = "description"
	flagCloseStdin    = "close-stdin"
	descWorkspaceID   = "Workspace ID (wks_...)"
	descWorkspaceAli  = "Alias for --env: Workspace ID (wks_...)"
	descScriptName    = "Custom script executor name"
)

// NewCommand builds the Kodex-aligned script command group (aliased as terminal).
func NewCommand(rt *runtime.Runtime) *clikit.Command {
	execClient := func(ctx context.Context, inv *clikit.Invocation) (workspacev1connect.ExecutionServiceClient, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return nil, err
		}
		return workspacev1connect.NewExecutionServiceClient(rpc.Conn()), nil
	}
	procClient := func(ctx context.Context, inv *clikit.Invocation) (workspacev1connect.ProcessControlServiceClient, error) {
		rpc, err := rt.ConnectorRPC(ctx, inv)
		if err != nil {
			return nil, err
		}
		return workspacev1connect.NewProcessControlServiceClient(rpc.Conn()), nil
	}
	readOnlyAuth := clikit.Annotate(clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true})
	writeAuth := clikit.Annotate(clikit.Annotations{RequiresAuth: true})

	cmd := &clikit.Command{
		Name:    flagScript,
		Aliases: []string{"terminal"},
		Short:   "Spawn and inspect script executions on connected environments",
	}
	cmd.Add(
		spawnCommand(rt),
		listCommand(rt),
		addCommand(rt),
		updateCommand(rt),
		removeCommand(rt),
		refreshCommand(rt),
		clikit.Unary("runs", "List recent executions for a workspace", execClient, workspacev1connect.ExecutionServiceClient.ListExecutions,
			clikit.OptionalArgs("workspace_id"), clikit.Require("workspace_id"), readOnlyAuth),
		clikit.Unary("details", "Inspect execution and process status", procClient, workspacev1connect.ProcessControlServiceClient.GetProcess,
			clikit.OptionalArgs("workspace_id", "execution_id"),
			clikit.Prepare(func(_ context.Context, _ *clikit.Invocation, req *workspacev1.GetProcessRequest) error {
				wsID, execID, err := resolveCompositeProcessFields(req.GetWorkspaceId(), req.GetExecutionId())
				if err != nil {
					return err
				}
				req.WorkspaceId, req.ExecutionId = wsID, execID
				return nil
			}),
			clikit.Require("workspace_id", "execution_id"), readOnlyAuth),
		readCommand(rt),
		writeCommand(rt),
		clikit.Unary("kill", "Terminate a running process", procClient, workspacev1connect.ProcessControlServiceClient.KillProcess,
			clikit.OptionalArgs("workspace_id", "execution_id"),
			clikit.Prepare(func(_ context.Context, _ *clikit.Invocation, req *workspacev1.KillProcessRequest) error {
				wsID, execID, err := resolveCompositeProcessFields(req.GetWorkspaceId(), req.GetExecutionId())
				if err != nil {
					return err
				}
				req.WorkspaceId, req.ExecutionId = wsID, execID
				return nil
			}),
			clikit.Require("workspace_id", "execution_id"), writeAuth),
	)
	return cmd
}

func spawnCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "spawn",
		Short: "Run a shell script on a workspace",
		Args:  []clikit.ArgSpec{{Name: flagScript, Description: "Inline script text (or pass --file)"}},
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
			{Name: "cwd", Type: clikit.FlagString, Description: "Working directory relative to the workspace"},
			{Name: "executor", Type: clikit.FlagString, Description: "Builtin interpreter or registered custom script name"},
			{Name: "interpreter", Type: clikit.FlagString, Description: "Alias for --executor"},
			{Name: "shell", Type: clikit.FlagString, Description: "Alias for --executor"},
			{Name: "tty", Type: clikit.FlagBool, Description: "Run inside a 24x80 PTY with merged output instead of separate standard streams"},
			{Name: flagName, Type: clikit.FlagString, Description: "Public display label for this execution"},
			{Name: flagTimeout, Type: clikit.FlagInt64, Default: "10", Description: "Seconds to wait for initial output (0 returns immediately). No longer kills the process; use script kill"},
			{Name: flagTokens, Type: clikit.FlagInt64, Default: "10000", Description: "Initial output cap in approximate tokens (4 bytes each, up to 1 MiB)"},
			{Name: flagFile, Type: clikit.FlagString, Description: "Read script body from a local file"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			opts, err := spawnOptions(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.ConnectorRPC(ctx, inv)
			if err != nil {
				return err
			}
			res, err := spawn(ctx, workspacev1connect.NewProcessControlServiceClient(rpc.Conn()), opts)
			if err != nil {
				return err
			}
			return res.print(inv)
		},
	}
}

func buildSpawnRequest(inv *clikit.Invocation) (*workspacev1.SpawnProcessRequest, error) {
	workspaceID, err := resolveWorkspaceFlag(inv)
	if err != nil {
		return nil, err
	}
	body, err := readScriptBody(inv)
	if err != nil {
		return nil, err
	}
	executor, err := resolveExecutorFlag(inv)
	if err != nil {
		return nil, err
	}
	req := &workspacev1.SpawnProcessRequest{
		WorkspaceId: workspaceID,
		Dir:         inv.String("cwd"),
		Script:      body,
		Tty:         inv.Bool("tty"),
		Executor:    executor,
	}
	if inv.FlagSet(flagName) {
		v := inv.String(flagName)
		req.DisplayName = &v
	}
	return req, nil
}

func readCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "read",
		Short: "Read output bytes from a running or recent execution",
		Args:  []clikit.ArgSpec{{Name: "run-ref", Description: "Optional composite run reference (wks_...:exec_...)"}},
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
			{Name: flagRun, Type: clikit.FlagString, Description: "Execution ID (exec_...) or composite reference (wks_...:exec_...)"},
			{Name: "offset", Type: clikit.FlagInt64, Description: "Starting byte offset"},
			{Name: "limit", Type: clikit.FlagInt32, Default: strconv.Itoa(defaultReadLimit), Description: "Maximum bytes to read"},
			{Name: flagFollow, Short: "f", Type: clikit.FlagBool, Description: "Stream JSON lines with byte offsets until exit and output drain; excludes --limit"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			workspaceID, executionID, err := resolveReadTarget(inv)
			if err != nil {
				return err
			}
			if inv.Bool(flagFollow) && inv.FlagSet("limit") {
				return clikit.Usagef("--follow and --limit are mutually exclusive")
			}
			rpc, err := rt.ConnectorRPC(ctx, inv)
			if err != nil {
				return err
			}
			client := workspacev1connect.NewProcessControlServiceClient(rpc.Conn())
			req := &workspacev1.ReadOutputRequest{
				WorkspaceId: workspaceID,
				ExecutionId: executionID,
				ByteOffset:  inv.Int64("offset"),
				MaxBytes:    inv.Int32("limit"),
			}
			if inv.Bool(flagFollow) {
				watchCtx, stop := rt.WatchRevision(ctx, inv)
				defer stop()
				return runtime.WatchContextError(watchCtx, follow(watchCtx, client, req, inv.Stdout))
			}
			res, err := client.ReadOutput(ctx, req)
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Message(string(res.GetData())),
			})
		},
	}
}

func writeCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "write",
		Short: "Send input bytes to a running execution or close its input",
		Args: []clikit.ArgSpec{
			{Name: "target-or-chars", Description: "Composite run reference (wks_...:exec_...) or input text when using --env/--run"},
			{Name: "chars", Description: "Input text when using a composite run reference (or pass --file)"},
		},
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
			{Name: flagRun, Type: clikit.FlagString, Description: "Execution ID (exec_...) or composite reference (wks_...:exec_...)"},
			{Name: flagFile, Type: clikit.FlagString, Description: "Read input bytes from a local file"},
			{Name: flagEOF, Type: clikit.FlagBool, Description: "Send terminal EOF (Ctrl-D) after optional input; for a PTY only, interpretation depends on terminal mode"},
			{Name: flagCloseStdin, Type: clikit.FlagBool, Description: "Close standard input after optional input so the program reads end of file; not available for a PTY"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			workspaceID, executionID, charsArg, err := resolveWriteTargetAndChars(inv)
			if err != nil {
				return err
			}
			data, err := readWriteDataWithArg(inv, charsArg)
			if err != nil {
				return err
			}
			rpc, err := rt.ConnectorRPC(ctx, inv)
			if err != nil {
				return err
			}
			res, err := workspacev1connect.NewProcessControlServiceClient(rpc.Conn()).SendInput(ctx, &workspacev1.SendInputRequest{
				WorkspaceId: workspaceID,
				ExecutionId: executionID,
				Data:        data,
				CloseStdin:  inv.Bool(flagCloseStdin),
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{{Key: "outcome", Value: res.GetOutcome().String()}},
			})
		},
	}
}

func readScriptBody(inv *clikit.Invocation) (string, error) {
	hasArg := len(inv.Args) > 0 && strings.TrimSpace(inv.Args[0]) != ""
	hasFile := inv.FlagSet(flagFile)
	if hasArg == hasFile {
		return "", clikit.Usagef("pass either a script argument or --file")
	}
	if hasArg {
		return inv.Args[0], nil
	}
	data, err := os.ReadFile(inv.String(flagFile))
	if err != nil {
		return "", clikit.Usagef("read --file: %v", err)
	}
	if len(data) == 0 || len(data) > maxFileInputBytes || strings.TrimSpace(string(data)) == "" {
		return "", clikit.Usagef("--file is empty or exceeds maximum length")
	}
	return string(data), nil
}

func readWriteData(inv *clikit.Invocation) ([]byte, error) {
	_, _, charsArg, err := resolveWriteTargetAndChars(inv)
	if err != nil {
		return nil, err
	}
	return readWriteDataWithArg(inv, charsArg)
}

func readWriteDataWithArg(inv *clikit.Invocation, charsArg string) ([]byte, error) {
	if inv.Bool(flagEOF) && inv.Bool(flagCloseStdin) {
		return nil, clikit.Usagef("pass either --eof for a PTY or --close-stdin for pipes, not both")
	}
	data, err := writePayload(inv, charsArg)
	if err != nil {
		return nil, err
	}
	if inv.Bool(flagEOF) {
		// In canonical mode the first Ctrl-D flushes a partial line. Send
		// both in one authorized write so a lost reply never triggers replay.
		if len(data) != 0 && data[len(data)-1] != '\n' && data[len(data)-1] != '\r' {
			data = append(data, 4)
		}
		data = append(data, 4)
	}
	if len(data) > 64<<10 {
		return nil, clikit.Usagef("terminal input including EOF must not exceed 65536 bytes")
	}
	return data, nil
}

func writePayload(inv *clikit.Invocation, charsArg string) ([]byte, error) {
	hasArg := charsArg != ""
	hasFile := inv.FlagSet(flagFile)
	if !hasArg && !hasFile && (inv.Bool(flagEOF) || inv.Bool(flagCloseStdin)) {
		return nil, nil
	}
	if hasArg == hasFile {
		return nil, clikit.Usagef("pass either input characters or --file")
	}
	if hasArg {
		return []byte(charsArg), nil
	}
	data, err := os.ReadFile(inv.String(flagFile))
	if err != nil {
		return nil, clikit.Usagef("read --file: %v", err)
	}
	if len(data) == 0 || len(data) > maxFileInputBytes {
		return nil, clikit.Usagef("--file is empty or exceeds maximum length")
	}
	return data, nil
}

func parseCompositeRunRef(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	wsID, execID, ok := strings.Cut(trimmed, ":")
	if !ok || strings.Contains(execID, ":") || strings.ContainsAny(trimmed, " \t\r\n") ||
		!strings.HasPrefix(wsID, "wks_") || len(wsID) <= len("wks_") ||
		!strings.HasPrefix(execID, "exec_") || len(execID) <= len("exec_") {
		return "", "", clikit.Usagef("invalid composite run reference %q: expected <wks_...>:<exec_...>", raw)
	}
	return wsID, execID, nil
}

func resolveCompositeProcessFields(wsID, execID string) (string, string, error) {
	wsHasColon := strings.Contains(wsID, ":")
	execHasColon := strings.Contains(execID, ":")
	if wsHasColon {
		if execID != "" {
			return "", "", clikit.Usagef("pass either <workspace_id>:<execution_id> or separate workspace and execution IDs, not both")
		}
		return parseCompositeRunRef(wsID)
	}
	if execHasColon {
		if wsID != "" {
			return "", "", clikit.Usagef("pass either <workspace_id>:<execution_id> or separate workspace and execution IDs, not both")
		}
		return parseCompositeRunRef(execID)
	}
	return wsID, execID, nil
}

func resolveReadTarget(inv *clikit.Invocation) (string, string, error) {
	hasWS := inv.FlagSet(flagEnv) || inv.FlagSet(flagWorkspace)
	hasRun := inv.FlagSet(flagRun)
	if len(inv.Args) > 0 {
		if hasWS || hasRun {
			return "", "", clikit.Usagef("pass either <wks_...>:<exec_...> or (--env|--workspace) with --run, not both")
		}
		return parseCompositeRunRef(inv.Args[0])
	}
	if !hasWS && hasRun && strings.Contains(inv.String(flagRun), ":") {
		return parseCompositeRunRef(inv.String(flagRun))
	}
	workspaceID, err := resolveWorkspaceFlag(inv)
	if err != nil {
		return "", "", err
	}
	executionID := strings.TrimSpace(inv.String(flagRun))
	if executionID == "" {
		return "", "", clikit.Usagef("--run is required (or pass <wks_...>:<exec_...>)")
	}
	if strings.Contains(executionID, ":") {
		return "", "", clikit.Usagef("pass either <wks_...>:<exec_...> or (--env|--workspace) with --run, not both")
	}
	return workspaceID, executionID, nil
}

func resolveWriteTargetAndChars(inv *clikit.Invocation) (string, string, string, error) {
	hasWS := inv.FlagSet(flagEnv) || inv.FlagSet(flagWorkspace)
	hasRun := inv.FlagSet(flagRun)
	switch {
	case hasWS && hasRun:
		return resolveWriteFlagTarget(inv)
	case !hasWS && hasRun:
		return resolveWriteCompositeRunFlag(inv)
	case hasWS && !hasRun:
		return "", "", "", clikit.Usagef("--run is required when --env or --workspace is specified")
	default:
		return resolveWritePositionalComposite(inv)
	}
}

func resolveWriteFlagTarget(inv *clikit.Invocation) (string, string, string, error) {
	wsID, err := resolveWorkspaceFlag(inv)
	if err != nil {
		return "", "", "", err
	}
	execID := strings.TrimSpace(inv.String(flagRun))
	if execID == "" {
		return "", "", "", clikit.Usagef("--run must not be empty")
	}
	if strings.Contains(execID, ":") {
		return "", "", "", clikit.Usagef("pass either <wks_...>:<exec_...> or (--env|--workspace) with --run, not both")
	}
	chars, err := optionalSingleCharsArg(inv.Args)
	if err != nil {
		return "", "", "", err
	}
	return wsID, execID, chars, nil
}

func resolveWriteCompositeRunFlag(inv *clikit.Invocation) (string, string, string, error) {
	if !strings.Contains(inv.String(flagRun), ":") {
		return "", "", "", clikit.Usagef("either --env or --workspace is required, or pass <wks_...>:<exec_...>")
	}
	wsID, execID, err := parseCompositeRunRef(inv.String(flagRun))
	if err != nil {
		return "", "", "", err
	}
	chars, err := optionalSingleCharsArg(inv.Args)
	if err != nil {
		return "", "", "", err
	}
	return wsID, execID, chars, nil
}

func resolveWritePositionalComposite(inv *clikit.Invocation) (string, string, string, error) {
	if len(inv.Args) == 0 {
		return "", "", "", clikit.Usagef("pass <wks_...>:<exec_...> or (--env|--workspace) with --run")
	}
	wsID, execID, err := parseCompositeRunRef(inv.Args[0])
	if err != nil {
		return "", "", "", err
	}
	chars := ""
	if len(inv.Args) == 2 {
		chars = inv.Args[1]
	}
	return wsID, execID, chars, nil
}

func optionalSingleCharsArg(args []string) (string, error) {
	if len(args) > 1 {
		return "", clikit.Usagef("expected at most 1 argument(s), got %d", len(args))
	}
	if len(args) == 1 {
		return args[0], nil
	}
	return "", nil
}

func resolveWorkspaceFlag(inv *clikit.Invocation) (string, error) {
	hasEnv := inv.FlagSet(flagEnv)
	hasWorkspace := inv.FlagSet(flagWorkspace)
	if hasEnv && hasWorkspace {
		return "", clikit.Usagef("pass either --env or --workspace, not both")
	}
	var raw string
	switch {
	case hasEnv:
		raw = strings.TrimSpace(inv.String(flagEnv))
	case hasWorkspace:
		raw = strings.TrimSpace(inv.String(flagWorkspace))
	default:
		return "", clikit.Usagef("either --env or --workspace is required")
	}
	if raw == "" {
		return "", clikit.Usagef("workspace ID must not be empty")
	}
	return raw, nil
}
