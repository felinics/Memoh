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
		rpc, err := rt.RPC(ctx, inv, true)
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
			clikit.OptionalArgs("workspace_id", "execution_id"), clikit.Require("workspace_id", "execution_id"), readOnlyAuth),
		readCommand(rt),
		writeCommand(rt),
		clikit.Unary("kill", "Terminate a running process", procClient, workspacev1connect.ProcessControlServiceClient.KillProcess,
			clikit.OptionalArgs("workspace_id", "execution_id"), clikit.Require("workspace_id", "execution_id"), writeAuth),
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
			rpc, err := rt.RPC(ctx, inv, true)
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
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
			{Name: "run", Type: clikit.FlagString, Required: true, Description: "Execution ID (exec_...)"},
			{Name: "offset", Type: clikit.FlagInt64, Description: "Starting byte offset"},
			{Name: "limit", Type: clikit.FlagInt32, Default: strconv.Itoa(defaultReadLimit), Description: "Maximum bytes to read"},
			{Name: flagFollow, Short: "f", Type: clikit.FlagBool, Description: "Stream JSON lines with byte offsets until exit and output drain; excludes --limit"},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			workspaceID, err := resolveWorkspaceFlag(inv)
			if err != nil {
				return err
			}
			if inv.Bool(flagFollow) && inv.FlagSet("limit") {
				return clikit.Usagef("--follow and --limit are mutually exclusive")
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			client := workspacev1connect.NewProcessControlServiceClient(rpc.Conn())
			req := &workspacev1.ReadOutputRequest{
				WorkspaceId: workspaceID,
				ExecutionId: strings.TrimSpace(inv.String("run")),
				ByteOffset:  inv.Int64("offset"),
				MaxBytes:    inv.Int32("limit"),
			}
			if inv.Bool(flagFollow) {
				return follow(ctx, client, req, inv.Stdout)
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
		Args:  []clikit.ArgSpec{{Name: "chars", Description: "Input text (or pass --file)"}},
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
			{Name: "run", Type: clikit.FlagString, Required: true, Description: "Execution ID (exec_...)"},
			{Name: flagFile, Type: clikit.FlagString, Description: "Read input bytes from a local file"},
			{Name: flagEOF, Type: clikit.FlagBool, Description: "Send terminal EOF (Ctrl-D) after optional input; for a PTY only, interpretation depends on terminal mode"},
			{Name: flagCloseStdin, Type: clikit.FlagBool, Description: "Close standard input after optional input so the program reads end of file; not available for a PTY"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			workspaceID, err := resolveWorkspaceFlag(inv)
			if err != nil {
				return err
			}
			data, err := readWriteData(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := workspacev1connect.NewProcessControlServiceClient(rpc.Conn()).SendInput(ctx, &workspacev1.SendInputRequest{
				WorkspaceId: workspaceID,
				ExecutionId: strings.TrimSpace(inv.String("run")),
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
	if inv.Bool(flagEOF) && inv.Bool(flagCloseStdin) {
		return nil, clikit.Usagef("pass either --eof for a PTY or --close-stdin for pipes, not both")
	}
	data, err := writePayload(inv)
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

func writePayload(inv *clikit.Invocation) ([]byte, error) {
	hasArg := len(inv.Args) > 0 && inv.Args[0] != ""
	hasFile := inv.FlagSet(flagFile)
	if !hasArg && !hasFile && (inv.Bool(flagEOF) || inv.Bool(flagCloseStdin)) {
		return nil, nil
	}
	if hasArg == hasFile {
		return nil, clikit.Usagef("pass either input characters or --file")
	}
	if hasArg {
		return []byte(inv.Args[0]), nil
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
