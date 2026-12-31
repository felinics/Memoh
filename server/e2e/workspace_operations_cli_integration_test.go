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

func TestWorkspaceOperationManagedAsk(t *testing.T) {
	api, connector, start := workspaceOperationHosts(t)
	admin := api.NewBrowser(t)
	owner := registerPasswordUser(t, admin, "ask-owner@example.com", selfHostInitialPassword, "Owner", "")
	tenant := owner.GetActiveTenantId()
	member, _ := inviteWorkspaceMember(t, api, admin, tenant, "ask-member")
	bin := buildWorkspaceBinary(t, "./cli/memoh")
	target, project := workspaceOperationMachine(t, api, connector, admin, tenant, bin, "target", false)
	start(false, false)
	harness.CheckManagedAsk(t, admin, member, connector.Public, tenant, target, project)
}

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
test -n "$MEMOHD_EXECUTION_ID"
test "${PATH%%:*}" = "${MEMOHD_TOOL_SOCKET%/*}"
test "$(command -v memoh)" = "${MEMOHD_TOOL_SOCKET%/*}/memoh"
test "$MEMOH_NO_PROFILE" = 1
test -z "${MEMOHD_TOKEN+x}${MEMOH_TOKEN+x}"
if /usr/bin/env | /usr/bin/grep -Eq 'mc_(wk|ng|nta|ntc|ntl)_|wt_[A-Za-z0-9_-]{43}'; then exit 91; fi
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
printf 'ask\n' | memoh tool help --stdin >piped-ask
./memoh tool help ask >direct-ask
memoh ask --help >root-ask
./memoh ask -h >short-ask
./memoh ask list >empty-asks
rc=0
memoh tool ask list 2>nested-ask || rc=$?
test "$rc" -eq 64
rc=0
./memoh tool ask list 2>nested-cli-ask || rc=$?
test "$rc" -eq 64
trap - EXIT
: > ready
read -r revoked <&3
test -S "$MEMOHD_TOOL_SOCKET"
rc=0
memoh ask list 2>denied-ask || rc=$?
test "$rc" -eq 77
rc=0
memoh schedule list 2>denied-schedule || rc=$?
test "$rc" -eq 77
exec memoh tool list 2>denied`
	const merged = "acp\nagent\nask\nevent\nhelp\nlist\nmcp\nprovider\nschedule\nsession\nusage=64\noverride=64\ninvalid=65\n" +
		`["acp","agent","ask","event","help","list","mcp","provider","schedule","session"]` + "\n"
	model := &workspaceOperationModel{
		t: t, toolCLI: true, answer: "The original command lost tool access.",
		startArgs: fmt.Sprintf(`{"script":%q,"name":"check","tty":true,"yield_time_ms":0}`, script),
		steps: []workspaceOperationStep{
			{name: "spawn_script"},
			{name: "await_event", yieldMS: 1, timedOut: true},
			{
				name: "await_event", yieldMS: 300_000, exitCode: new(int32(clikit.ExitNoPerm)), isError: true,
				stdout: workspaceOperationRange{Data: merged, NextOffset: int64(len(merged)), EOF: true},
			},
		},
	}
	project, _ := runWorkspaceOperation(t, model, "", "")
	requireToolDiagnostic(t, readToolFile(t, project, "denied"), *model.execution.Load())
	requireToolDiagnostic(t, readToolFile(t, project, "denied-ask"), *model.execution.Load())
	requireToolDiagnostic(t, readToolFile(t, project, "denied-schedule"), *model.execution.Load())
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
		ask := string(readToolFile(t, project, "direct-ask"))
		if ask != string(readToolFile(t, project, "piped-ask")) ||
			ask != string(readToolFile(t, project, "root-ask")) || ask != string(readToolFile(t, project, "short-ask")) ||
			!strings.Contains(ask, "Usage: memoh ask create [--message-id <UUID>] (--json <AskForm> | --file <PATH>) [--wait]") ||
			!strings.Contains(ask, "memoh ask wait <id>") ||
			!strings.Contains(ask, "memoh ask get (<id> | <child>:<id>)") ||
			!strings.Contains(ask, "memoh ask list [--agent <child>] [--after <id>]") ||
			!strings.Contains(ask, "memoh ask answer <child>:<id>") ||
			!strings.Contains(ask, `{"questions":[{"id":"q1","question":"Continue?"}]}`) {
			t.Fatal("root and discovery help must show the same ask commands and form example")
		}
		if string(readToolFile(t, project, "empty-asks")) != "{\"items\":[],\"revert_clock\":0}\n" {
			t.Fatal("the standalone CLI must return only the empty form page and revision")
		}
		usage := readToolFile(t, project, "usage")
		execution := *model.execution.Load()
		requireToolDiagnostic(t, usage, target, execution)
		requireToolDiagnostic(t, readToolFile(t, project, "invalid"), target, execution)
		if !strings.Contains(string(usage), "memoh tool") {
			t.Fatal("missing managed tool usage")
		}
		for _, name := range []string{"override", "nested-ask", "nested-cli-ask"} {
			if string(readToolFile(t, project, name)) != string(usage) {
				t.Fatalf("%s did not return the fixed usage diagnostic", name)
			}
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
