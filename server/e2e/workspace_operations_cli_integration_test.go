//go:build linux || darwin

package e2e_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ws "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/server/e2e/harness"
)

func TestWorkspaceOperationToolCLI(t *testing.T) {
	// The daemon starts with only system directories on PATH. Exercise its
	// bundled entry point and the standalone CLI in the same OS session.
	const script = `set -eu
stty -opost
exec 3<gate
printf x >> starts
read -r go <&3
trap ': > failed' EXIT
test -S "$MEMOHD_TOOL_SOCKET"
test -z "${MEMOHD_TOKEN+x}"
if /usr/bin/env | /usr/bin/grep -q 'mc_wk_'; then exit 91; fi
export MEMOH_TOKEN=environment-canary
memoh tool list
rc=0
memoh tool unknown-canary 2>usage || rc=$?
printf 'usage=%d\n' "$rc" >&2
rc=0
./memoh tool list --token=argument-canary 2>override || rc=$?
printf 'override=%d\n' "$rc" >&2
rc=0
printf 'list\nstdin-canary\n' | memoh tool help --stdin 2>invalid || rc=$?
printf 'invalid=%d\n' "$rc" >&2
./memoh tool list --json
printf 'list\n' | memoh tool help --stdin >piped
memoh tool help list >direct
trap - EXIT
: > ready
read -r revoked <&3
test -S "$MEMOHD_TOOL_SOCKET"
exec memoh tool list 2>denied`
	const merged = "help\nlist\nusage=64\noverride=64\ninvalid=65\n[\"help\",\"list\"]\n"
	model := &workspaceOperationModel{
		t: t, toolCLI: true, answer: "The original command lost tool access.",
		startArgs: fmt.Sprintf(`{"script":%q,"name":"check","yield_time_ms":0}`, script),
		steps: []workspaceOperationStep{
			{name: "start_execution"},
			{name: "await_event", yieldMS: 1, timedOut: true},
			{
				name: "await_event", yieldMS: 300_000, exitCode: new(int32(clikit.ExitNoPerm)), isError: true,
				stdout: workspaceOperationRange{Data: merged, NextOffset: int64(len(merged)), EOF: true},
			},
		},
	}
	project, _ := runWorkspaceOperation(t, model, "", "")
	requireToolDiagnostic(t, readToolFile(t, project, "denied"), *model.execution.Load())
}

func readToolFile(t *testing.T, project, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(project, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func prepareToolCLI(ctx context.Context, t *testing.T, workspaces workspacev1connect.WorkspaceServiceClient, target, project, cli string, model *workspaceOperationModel) func() {
	t.Helper()
	if err := os.Symlink(cli, filepath.Join(project, "memoh")); err != nil {
		t.Fatal(err)
	}
	gate := workspaceOperationGate(t, project)
	return func() {
		// The observer releases this read only after the worker has parked.
		if _, err := gate.WriteString("go\n"); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the CLI calls made while the worker was parked", func() bool {
			if _, err := os.Stat(filepath.Join(project, "failed")); err == nil {
				t.Fatal("shell failed before the access change")
			}
			_, err := os.Stat(filepath.Join(project, "ready"))
			return err == nil
		})
		direct, piped := string(readToolFile(t, project, "direct")), string(readToolFile(t, project, "piped"))
		if !strings.Contains(direct, "memoh tool list") || piped != direct {
			t.Fatal("piped command name did not return the same list help")
		}
		usage := readToolFile(t, project, "usage")
		execution := *model.execution.Load()
		requireToolDiagnostic(t, usage, target, execution)
		requireToolDiagnostic(t, readToolFile(t, project, "invalid"), target, execution)
		if !strings.Contains(string(usage), "memoh tool") || string(usage) != string(readToolFile(t, project, "override")) {
			t.Fatal("credential override did not return the fixed usage diagnostic")
		}
		// Reopen before the last call. The machine remains online, but the
		// original execution must not inherit the new access revision.
		disabled, err := workspaces.DisableWorkspace(ctx, &ws.DisableWorkspaceRequest{WorkspaceId: target})
		if item := harness.Must(t, disabled, err).GetWorkspace(); item.GetLifecycle() != ws.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_DISABLED || item.GetId() != target {
			t.Fatal("disabling the workspace did not revoke execution access")
		}
		enabled, err := workspaces.EnableWorkspace(ctx, &ws.EnableWorkspaceRequest{WorkspaceId: target})
		if item := harness.Must(t, enabled, err).GetWorkspace(); item.GetLifecycle() != ws.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED || item.GetId() != target {
			t.Fatal("the workspace was not re-enabled")
		}
		if _, err := gate.WriteString("revoked\n"); err != nil {
			t.Fatal(err)
		}
	}
}
