package script

import (
	"context"
	"os"
	"slices"
	"strings"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

func resolveExecutorFlag(inv *clikit.Invocation) (string, error) {
	var selected string
	for _, flag := range []string{"executor", "interpreter", "shell"} {
		if !inv.FlagSet(flag) {
			continue
		}
		val := strings.TrimSpace(inv.String(flag))
		if val == "" {
			continue
		}
		if selected != "" && selected != val {
			return "", clikit.Usagef("conflicting --executor/--interpreter/--shell values: %q vs %q", selected, val)
		}
		selected = val
	}
	return selected, nil
}

func listCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "list",
		Short: "List detected builtin script executors and registered custom scripts for a workspace",
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
		},
		Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true, RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			workspaceID, err := resolveWorkspaceFlag(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := workspacev1connect.NewWorkspaceServiceClient(rpc.Conn()).ListWorkspaceScripts(ctx, &workspacev1.ListWorkspaceScriptsRequest{
				WorkspaceId: workspaceID,
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: scriptCatalogTable(res.GetBuiltinExecutors(), res.GetItems()),
			})
		},
	}
}

func addCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "add",
		Short: "Register a derived custom script (receives user script in MEMOH_CMD)",
		Args:  []clikit.ArgSpec{{Name: flagName, Required: true, Description: descScriptName}},
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
			{Name: flagBase, Type: clikit.FlagString, Required: true, Description: "Available builtin executor name (e.g. bash, python, node)"},
			{Name: flagScript, Type: clikit.FlagString, Description: "Inline wrapper script text (reads MEMOH_CMD)"},
			{Name: flagFile, Type: clikit.FlagString, Description: "Read wrapper script text from a local file"},
			{Name: flagDescription, Type: clikit.FlagString, Description: "Optional human-readable description"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			workspaceID, err := resolveWorkspaceFlag(inv)
			if err != nil {
				return err
			}
			body, err := readCustomScriptBody(inv, true)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := workspacev1connect.NewWorkspaceServiceClient(rpc.Conn()).UpsertWorkspaceScript(ctx, &workspacev1.UpsertWorkspaceScriptRequest{
				WorkspaceId:  workspaceID,
				Name:         strings.TrimSpace(inv.Args[0]),
				BaseExecutor: strings.TrimSpace(inv.String(flagBase)),
				Script:       body,
				Description:  inv.String(flagDescription),
				CreateOnly:   true,
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: workspaceScriptFields(res.GetScript()),
			})
		},
	}
}

func updateCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "update",
		Short: "Update an existing custom script for a workspace",
		Args:  []clikit.ArgSpec{{Name: flagName, Required: true, Description: descScriptName}},
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
			{Name: flagBase, Type: clikit.FlagString, Description: "Updated builtin base executor name"},
			{Name: flagScript, Type: clikit.FlagString, Description: "Updated inline wrapper script text"},
			{Name: flagFile, Type: clikit.FlagString, Description: "Read updated wrapper script text from a local file"},
			{Name: flagDescription, Type: clikit.FlagString, Description: "Updated description"},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			workspaceID, err := resolveWorkspaceFlag(inv)
			if err != nil {
				return err
			}
			if !inv.FlagSet(flagBase) && !inv.FlagSet(flagScript) && !inv.FlagSet(flagFile) && !inv.FlagSet(flagDescription) {
				return clikit.Usagef("pass at least one of --base, --script, --file, or --description")
			}
			body, err := readCustomScriptBody(inv, false)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := workspacev1connect.NewWorkspaceServiceClient(rpc.Conn()).UpsertWorkspaceScript(ctx, &workspacev1.UpsertWorkspaceScriptRequest{
				WorkspaceId:  workspaceID,
				Name:         strings.TrimSpace(inv.Args[0]),
				BaseExecutor: strings.TrimSpace(inv.String(flagBase)),
				Script:       body,
				Description:  inv.String(flagDescription),
				UpdateOnly:   true,
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: workspaceScriptFields(res.GetScript()),
			})
		},
	}
}

func removeCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "remove",
		Short: "Remove a custom script from a workspace",
		Args:  []clikit.ArgSpec{{Name: flagName, Required: true, Description: descScriptName}},
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			wsID, err := resolveWorkspaceFlag(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			name := strings.TrimSpace(inv.Args[0])
			res, err := workspacev1connect.NewWorkspaceServiceClient(rpc.Conn()).DeleteWorkspaceScript(ctx, &workspacev1.DeleteWorkspaceScriptRequest{
				WorkspaceId: wsID,
				Name:        name,
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: clikit.Fields{
					{Key: "workspace_id", Value: wsID},
					{Key: "removed", Value: name},
				},
			})
		},
	}
}

func refreshCommand(rt *runtime.Runtime) *clikit.Command {
	return &clikit.Command{
		Name:  "refresh",
		Short: "Re-probe builtin script executors on an online workspace daemon",
		Flags: []clikit.FlagSpec{
			{Name: flagEnv, Type: clikit.FlagString, Description: descWorkspaceID},
			{Name: flagWorkspace, Type: clikit.FlagString, Description: descWorkspaceAli},
		},
		Annotations: clikit.Annotations{RequiresAuth: true},
		Run: func(ctx context.Context, inv *clikit.Invocation) error {
			workspaceID, err := resolveWorkspaceFlag(inv)
			if err != nil {
				return err
			}
			rpc, err := rt.RPC(ctx, inv, true)
			if err != nil {
				return err
			}
			res, err := workspacev1connect.NewWorkspaceServiceClient(rpc.Conn()).RefreshWorkspaceExecutors(ctx, &workspacev1.RefreshWorkspaceExecutorsRequest{
				WorkspaceId: workspaceID,
			})
			if err != nil {
				return err
			}
			return inv.Print(clikit.Result{
				Data: res,
				View: scriptCatalogTable(res.GetBuiltinExecutors(), res.GetItems()),
			})
		},
	}
}

func readCustomScriptBody(inv *clikit.Invocation, required bool) (string, error) {
	hasScript := inv.FlagSet(flagScript)
	hasFile := inv.FlagSet(flagFile)
	if hasScript && hasFile {
		return "", clikit.Usagef("pass either --script or --file, not both")
	}
	if !hasScript && !hasFile {
		if required {
			return "", clikit.Usagef("pass either --script or --file")
		}
		return "", nil
	}
	if hasScript {
		body := inv.String(flagScript)
		if strings.TrimSpace(body) == "" {
			return "", clikit.Usagef("--script must not be empty")
		}
		return body, nil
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

func workspaceScriptFields(s *workspacev1.WorkspaceScript) clikit.Fields {
	return clikit.Fields{
		{Key: flagName, Value: s.GetName()},
		{Key: "kind", Value: "custom"},
		{Key: flagBase, Value: s.GetBaseExecutor()},
		{Key: flagDescription, Value: s.GetDescription()},
	}
}

func scriptCatalogTable(builtins []string, customs []*workspacev1.WorkspaceScript) clikit.Table {
	rows := make([][]string, 0, len(builtins)+len(customs))
	for _, b := range builtins {
		rows = append(rows, []string{b, "builtin", "-", "available", ""})
	}
	for _, c := range customs {
		status := "unavailable"
		if slices.Contains(builtins, c.GetBaseExecutor()) {
			status = "available"
		}
		rows = append(rows, []string{c.GetName(), "custom", c.GetBaseExecutor(), status, c.GetDescription()})
	}
	return clikit.Table{
		Columns: []string{"NAME", "KIND", "BASE", "STATUS", "DESCRIPTION"},
		Rows:    rows,
	}
}
