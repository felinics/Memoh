//go:build linux || darwin

package e2e_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

func (f *memohdFixture) openExecutionWorkspace(t *testing.T, timeout time.Duration) (context.Context, workspace.Workspace) {
	t.Helper()
	tenant, id := f.workspaceIDs(t)
	caller := authctxtest.WithCustomer(t.Context(), f.actorID, tenant.UUID(), workspace.PermUse)
	ctx, cancel := context.WithTimeout(caller, timeout)
	t.Cleanup(cancel)
	ws, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, ws
}

func TestMemohdWorkspaceExecutionContract(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)
	// Wait for a connected daemon before exercising one-shot commands.
	f.runToEnd(t, daemon, "true")
	ctx, ws := f.openExecutionWorkspace(t, 30*time.Second)
	t.Run("bounded capture preserves exit and history", func(t *testing.T) {
		cmd := ws.Command("printf prefix; head -c 180000 /dev/zero; printf end; exit 9")
		cmd.MaxCaptureBytes = 6
		data, runErr := cmd.Output(ctx)
		exit, ok := errors.AsType[*workspace.ExitError](runErr)
		if string(data) != "prefix" || !errors.Is(runErr, workspace.ErrOutputTruncated) || errors.Is(runErr, workspace.ErrOutputLost) || !ok || exit.ExitCode != 9 || cmd.State.OutputIncomplete {
			t.Fatalf("capture: %d bytes, state %+v, error %v", len(data), cmd.State, runErr)
		}
		out, err := requireProcessCapability[workspace.OutputReader](t, cmd.Process).ReadOutput(ctx, 180006, 3)
		if err != nil || out.Offset != 180006 || string(out.Data) != "end" || !out.EOF {
			t.Fatalf("tail after truncation: %+v %v", out, err)
		}
	})
	t.Run("target execution timeout", func(t *testing.T) {
		cmd := ws.Command("printf ready; exec sleep 15")
		cmd.Timeout = 500 * time.Millisecond
		data, runErr := cmd.Output(ctx)
		exit, ok := errors.AsType[*workspace.ExitError](runErr)
		if !ok || exit.TerminationReason != "timeout" || string(data) != "ready" || cmd.State.Success() {
			t.Fatalf("timeout output %q, state %+v, error %v", data, cmd.State, runErr)
		}
		quick := ws.Command("exit 0")
		quick.Timeout = time.Second
		if runErr = quick.Run(ctx); runErr != nil || !quick.State.Success() {
			t.Fatalf("normal exit: %+v %v", quick.State, runErr)
		}
	})
	t.Run("independent project directories", func(t *testing.T) {
		root := t.TempDir()
		for _, name := range []string{"alpha", "beta"} {
			dir := filepath.Join(root, name)
			if mkErr := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); mkErr != nil {
				t.Fatal(mkErr)
			}
			if fileErr := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte(name), 0o600); fileErr != nil {
				t.Fatal(fileErr)
			}
		}
		before, pwdErr := ws.Command("pwd").Output(ctx)
		if pwdErr != nil {
			t.Fatal(pwdErr)
		}
		parent, dirErr := ws.WithDir(ctx, root)
		if dirErr != nil {
			t.Fatal(dirErr)
		}
		alpha, dirErr := parent.WithDir(ctx, "alpha")
		if dirErr != nil {
			t.Fatal(dirErr)
		}
		beta, dirErr := parent.WithDir(ctx, filepath.Join(root, "beta"))
		if dirErr != nil {
			t.Fatal(dirErr)
		}
		if _, dirErr = parent.WithDir(ctx, "bad\x00directory"); !errors.Is(dirErr, fs.ErrInvalid) {
			t.Fatalf("bad binding: %v", dirErr)
		}
		for _, project := range []struct {
			ws   workspace.Workspace
			want string
		}{{alpha, "alpha"}, {beta, "beta"}, {alpha, "alpha"}} {
			cmd := project.ws.Command(`test -z "${MEMOHD_TOKEN+x}" && printf '%s:' "$MARKER" && cat ../AGENTS.md`)
			cmd.Dir = "sub"
			cmd.Env = map[string]string{"MARKER": "bound"}
			out, runErr := cmd.Output(ctx)
			if runErr != nil || string(out) != "bound:"+project.want {
				t.Fatalf("project %s got %q: %v", project.want, out, runErr)
			}
		}
		after, pwdErr := ws.Command("pwd").Output(ctx)
		if pwdErr != nil || string(before) != string(after) {
			t.Fatalf("original directory changed: %q -> %q: %v", before, after, pwdErr)
		}
		cmd := alpha.Command("cat AGENTS.md")
		cmd.Dir = filepath.Join(root, "beta")
		out, runErr := cmd.Output(ctx)
		if runErr != nil || string(out) != "beta" {
			t.Fatalf("absolute override: %q %v", out, runErr)
		}
	})
	t.Run("pty input modes and history", func(t *testing.T) {
		cmd := ws.Command(`stty -echo; IFS= read -r line; printf '%s' "$line"`)
		cmd.TTY = true
		cmd.Stdin = strings.NewReader("from reader\n")
		copied, runErr := cmd.Output(ctx)
		if runErr != nil || string(copied) != "from reader" {
			t.Fatalf("copied input %q: %v", copied, runErr)
		}
		cmd = ws.Command(`stty -echo -opost; printf 'R'; IFS= read -r a; IFS= read -r b; printf '%s-%s' "$a" "$b"; printf done >&2; exit 5`)
		cmd.TTY = true
		p, startErr := cmd.Spawn(ctx)
		if startErr != nil {
			t.Fatal(startErr)
		}
		id := p.ExecutionID()
		for out, readErr := range p.Output(ctx) {
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(out.Data) > 0 {
				break
			}
		}
		if sendErr := p.SendInput(ctx, []byte("before\n")); sendErr != nil {
			t.Fatal(sendErr)
		}
		p.Detach()
		next, attachErr := ws.Attach(ctx, id, 1)
		if attachErr != nil {
			t.Fatal(attachErr)
		}
		defer next.Detach()
		if sendErr := next.SendInput(ctx, []byte("after\n")); sendErr != nil {
			t.Fatal(sendErr)
		}
		state, waitErr := next.Wait(ctx)
		if waitErr != nil || state.ExitCode != 5 {
			t.Fatalf("exit: %v %v", state, waitErr)
		}
		history, ok := next.(workspace.OutputReader)
		if !ok {
			t.Fatal("missing history")
		}
		for _, tc := range []struct {
			offset int64
			want   string
		}{{8, "afterdone"}, {1, "before-afterdone"}} {
			chunk, readErr := history.ReadOutput(ctx, tc.offset, 64)
			if readErr != nil || chunk.Offset != tc.offset || string(chunk.Data) != tc.want || !chunk.EOF || next.Offset() != 1 {
				t.Fatalf("history: %+v %v", chunk, readErr)
			}
		}
	})
	t.Run("pipes separate streams and end input by default", func(t *testing.T) {
		cmd := ws.Command(`if test -t 0 || test -t 1 || test -t 2; then exit 90; fi; cat; printf err >&2`)
		var stdout, stderr strings.Builder
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader("until EOF"), &stdout, &stderr
		if runErr := cmd.Run(ctx); runErr != nil || stdout.String() != "until EOF" || stderr.String() != "err" {
			t.Fatalf("stdout %q, stderr %q, %v", stdout.String(), stderr.String(), runErr)
		}
	})
	t.Run("nonzero exit and merged PTY output", func(t *testing.T) {
		cmd := ws.Command("stty -opost; printf abc; printf xyz >&2; exit 17")
		cmd.TTY = true
		out, runErr := cmd.Output(ctx)
		exit, ok := errors.AsType[*workspace.ExitError](runErr)
		if !ok || exit.ExitCode != 17 || len(out) != 6 || !strings.Contains(string(out), "abc") || !strings.Contains(string(out), "xyz") {
			t.Fatalf("merged output %q, exit %v", out, runErr)
		}
	})
	t.Run("resume after canceled wait", func(t *testing.T) {
		p, startErr := ws.Command("printf first; sleep 0.3; printf second; exit 9").Spawn(ctx)
		if startErr != nil {
			t.Fatal(startErr)
		}
		stopped, stop := context.WithCancel(ctx)
		stop()
		if _, waitErr := p.Wait(stopped); !errors.Is(waitErr, context.Canceled) {
			t.Fatalf("canceled wait: %v", waitErr)
		}
		var got strings.Builder
		for out, outputErr := range p.Output(ctx) {
			if outputErr != nil {
				t.Fatal(outputErr)
			}
			got.Write(out.Data)
			break
		}
		id, from := p.ExecutionID(), p.Offset()
		p.Detach()
		next, attachErr := ws.Attach(ctx, id, from)
		if attachErr != nil {
			t.Fatal(attachErr)
		}
		defer next.Detach()
		for out, outputErr := range next.Output(ctx) {
			if outputErr != nil {
				t.Fatal(outputErr)
			}
			got.Write(out.Data)
		}
		state, waitErr := next.Wait(ctx)
		if waitErr != nil || state.ExitCode != 9 || got.String() != "firstsecond" {
			t.Fatalf("resumed output=%q state=%+v err=%v", got.String(), state, waitErr)
		}
	})
	t.Run("fixed 24x80 interactive input", func(t *testing.T) {
		cmd := ws.Command(`stty -echo -opost; printf 'ready'; IFS= read -r reply; printf '%s ' "$reply"; stty size`)
		cmd.TTY = true
		p, startErr := cmd.Spawn(ctx)
		if startErr != nil {
			t.Fatal(startErr)
		}
		defer p.Detach()
		var got strings.Builder
		for out, outputErr := range p.Output(ctx) {
			if outputErr != nil {
				t.Fatal(outputErr)
			}
			got.Write(out.Data)
			if got.String() == "ready" {
				break
			}
		}
		if sendErr := p.SendInput(ctx, []byte("hello\n")); sendErr != nil {
			t.Fatal(sendErr)
		}
		for out, outputErr := range p.Output(ctx) {
			if outputErr != nil {
				t.Fatal(outputErr)
			}
			got.Write(out.Data)
		}
		state, waitErr := p.Wait(ctx)
		if waitErr != nil || !state.Success() || strings.TrimSpace(got.String()) != "readyhello 24 80" {
			t.Fatalf("interactive output=%q state=%+v err=%v", got.String(), state, waitErr)
		}
	})
}

func TestMemohdFileAccessIsOptInAndBoundToTheOriginalMachine(t *testing.T) {
	f := newMemohdFixture(t)
	tenant, id := f.workspaceIDs(t)
	ctx := authctxtest.WithCustomer(t.Context(), f.actorID, tenant.UUID(), workspace.PermUse)
	ws, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	observe := func() *workspacev1.Environment {
		t.Helper()
		info, getErr := f.workspaces.GetWorkspace(f.asOwner(), &workspacev1.GetWorkspaceRequest{WorkspaceId: f.workspaceID})
		if getErr != nil || info.GetWorkspace().GetLifecycle() != workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED {
			t.Fatal(info, getErr)
		}
		return info.GetWorkspace().GetEnvironment()
	}
	offlineEnv := &workspacev1.Environment{Availability: workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE}
	if env := observe(); !proto.Equal(env, offlineEnv) {
		t.Fatal(env)
	}
	initial := t.TempDir()
	plain := f.startAt(t, f.app.Public.URL, "--workdir", initial)
	waitFor(t, "machine availability without a probe", func() bool {
		return observe().GetAvailability() == workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE
	})
	listed, listErr := f.workspaces.ListWorkspaces(f.asOwner(), &workspacev1.ListWorkspacesRequest{})
	items := harness.Must(t, listed, listErr).GetItems()
	if len(items) != 1 || items[0].GetId() != f.workspaceID || len(items[0].GetEnvironment().GetInterpreters()) == 0 {
		t.Fatal("the list did not reflect the connected machine's capabilities")
	}
	onlineEnv := &workspacev1.Environment{
		Availability: workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE, Os: runtime.GOOS, Arch: runtime.GOARCH, Process: true, Pty: true,
		ProcessInspection: true, OutputHistory: true, Interpreters: items[0].GetEnvironment().GetInterpreters(),
	}
	if !proto.Equal(items[0].GetEnvironment(), onlineEnv) {
		t.Fatal("the list did not reflect the connected machine's capabilities")
	}
	if env := observe(); !proto.Equal(env, onlineEnv) || f.processCount(t) != 0 {
		t.Fatal(env)
	}
	if err = ws.Command("touch working").Run(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(initial, "working")); err != nil {
		t.Fatal(err)
	}
	if _, err = ws.Files().ReadDir(ctx, "."); !errors.Is(err, workspace.ErrUnsupported) {
		t.Fatalf("default access: %v", err)
	}
	if code := plain.stop(t); code != 0 {
		t.Fatal(code)
	}
	waitFor(t, "disconnected machine without stale capabilities", func() bool {
		return observe().GetAvailability() == workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE
	})
	offline, listErr := f.workspaces.ListWorkspaces(f.asOwner(), &workspacev1.ListWorkspacesRequest{})
	remaining := harness.Must(t, offline, listErr).GetItems()
	if len(remaining) != 1 || remaining[0].GetId() != f.workspaceID || remaining[0].GetLifecycle() != workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED {
		t.Fatal("disconnect changed the registration")
	}
	if env := remaining[0].GetEnvironment(); !proto.Equal(env, offlineEnv) {
		t.Fatal("list retained capabilities of the disconnected machine", env)
	}
	project := t.TempDir()
	sub := filepath.Join(project, "sub")
	if err = os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	first := f.startAt(t, f.app.Public.URL, "--file-root", project, "--workdir", sub)
	waitFor(t, "machine offering files", func() bool { return observe().GetFiles() })
	if _, err = ws.Files().ReadDir(ctx, "."); !errors.Is(err, workspace.ErrWorkspaceRestarted) {
		t.Fatalf("process to file binding lost: %v", err)
	}
	ws, err = f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if env, envErr := requireProcessCapability[workspace.EnvironmentReader](t, ws).Environment(ctx); envErr != nil || !env.Files || !env.Process || !env.PTY || env.OS != runtime.GOOS || !env.ProcessInspection || !env.OutputHistory {
		t.Fatal(env, envErr)
	}
	files := ws.Files()
	if err = files.WriteFile(ctx, "marker", []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, runErr := ws.Command("cat marker").Output(ctx); runErr != nil || string(output) != "one" {
		t.Fatal(string(output), runErr)
	}
	if _, err = os.Stat(filepath.Join(sub, "marker")); err != nil {
		t.Fatal(err)
	}
	if err = files.WriteFile(ctx, "../sibling", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(project, "sibling")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err = os.Rename(sub, sub+".old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, sub); err != nil {
		t.Fatal(err)
	}
	if err = files.WriteFile(ctx, "drift", nil, 0o600); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("replaced file directory: %v", err)
	}
	if err = ws.Command("touch drift").Run(ctx); !errors.Is(err, workspace.ErrStartFailed) {
		t.Fatalf("expected explicit rejection of replaced workdir: %v", err)
	}
	waitFor(t, "directory rejection to reach the original record", func() bool {
		page, listErr := f.executions.ListExecutions(f.asOwner(), &workspacev1.ListExecutionsRequest{WorkspaceId: f.workspaceID})
		if listErr != nil {
			t.Fatal(listErr)
		}
		for _, item := range page.GetItems() {
			if item.GetTerminationReason() == workspacev1.ExecutionTerminationReason_EXECUTION_TERMINATION_REASON_START_FAILED {
				return true
			}
		}
		return false
	})
	if _, err = os.Stat(filepath.Join(outside, "drift")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("started in another directory", err)
	}
	child, err := ws.WithDir(ctx, ".")
	if err != nil {
		t.Fatal(err)
	}
	prepared := child.Command("touch unverified")
	idle, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if code := first.stop(t); code != 0 {
		t.Fatal(code)
	}
	other := t.TempDir()
	second := f.startAt(t, f.app.Public.URL, "--file-root", other)
	f.runToEnd(t, second, "true")
	if err = files.WriteFile(ctx, "marker", []byte("late"), 0o600); !errors.Is(err, workspace.ErrWorkspaceRestarted) {
		t.Fatalf("old handle: %v", err)
	}
	before := f.processCount(t)
	for _, old := range []workspace.Workspace{ws, child, idle} {
		if _, err = old.Files().ReadFile(ctx, "marker"); !errors.Is(err, workspace.ErrWorkspaceRestarted) {
			t.Fatalf("derived files changed runs: %v", err)
		}
		if _, err = requireProcessCapability[workspace.EnvironmentReader](t, old).Environment(ctx); !errors.Is(err, workspace.ErrWorkspaceRestarted) {
			t.Fatal(err)
		}
		if _, err = old.Command("touch unverified").Spawn(ctx); !errors.Is(err, workspace.ErrWorkspaceRestarted) {
			t.Fatalf("cross-run spawn: %v", err)
		}
	}
	if err = prepared.Run(ctx); !errors.Is(err, workspace.ErrWorkspaceRestarted) {
		t.Fatalf("prepared command followed replacement: %v", err)
	}
	if f.processCount(t) != before {
		t.Fatal("stale workspace registered another process")
	}
	if _, err = os.Stat(filepath.Join(other, "unverified")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replacement ran a stale command: %v", err)
	}
	fresh, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	live, startErr := fresh.Command("IFS= read -r _; exit 0").Spawn(ctx)
	if startErr != nil {
		t.Fatal(startErr)
	}
	defer live.Detach()
	if _, err = ws.Attach(ctx, live.ExecutionID(), 0); !errors.Is(err, workspace.ErrWorkspaceRestarted) {
		t.Fatalf("old handle attached to replacement: %v", err)
	}
	if err = live.SendInput(ctx, []byte("done\n")); err != nil {
		t.Fatal(err)
	}
	if st, e := live.Wait(ctx); e != nil || !st.Success() {
		t.Fatal(st, e)
	}
	if st, e := requireProcessCapability[workspace.ProcessResultReader](t, ws).ProcessResult(ctx, live.ExecutionID()); e != nil || !st.Success() {
		t.Fatal(st, e)
	}
	if _, err = fresh.Files().ReadFile(ctx, "marker"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replacement project changed: %v", err)
	}
}

// These fixtures have one attempt by this actor in the requested phase.
// Do not use a saved ID or assume the newest record belongs to the caller.
func recoverExecution(ctx context.Context, t *testing.T, client workspacev1connect.ExecutionServiceClient, workspaceID, actor string, phase workspacev1.ExecutionPhase) *workspacev1.Execution {
	t.Helper()
	page, err := client.ListExecutions(ctx, &workspacev1.ListExecutionsRequest{WorkspaceId: workspaceID})
	if err != nil || page.GetNextPageToken() != "" {
		t.Fatalf("expected one page of execution history: %v", err)
	}
	var found *workspacev1.Execution
	for _, item := range page.GetItems() {
		requireExecutionID(t, item.GetExecutionId())
		if item.GetWorkspaceId() != workspaceID {
			t.Fatal("execution history crossed workspace boundaries")
		}
		if item.GetInitiatorId() == actor && item.GetPhase() == phase {
			if found != nil {
				t.Fatal("ambiguous execution history")
			}
			found = item
		}
	}
	if found == nil {
		t.Fatalf("missing %v execution for the original actor", phase)
	}
	detail, err := client.GetExecution(ctx, &workspacev1.GetExecutionRequest{WorkspaceId: workspaceID, ExecutionId: found.GetExecutionId()})
	if err != nil || !proto.Equal(detail.GetExecution(), found) {
		t.Fatalf("execution detail differs from history: %v", err)
	}
	return found
}

func TestMemohdExecutionIDAcrossRPCAndWorkspaceAPI(t *testing.T) {
	f := newMemohdFixture(t)
	dir := t.TempDir()
	d := f.startAt(t, f.app.Public.URL, "--workdir", dir)
	started := f.createWhenOnline(t, d, &workspacev1.SpawnProcessRequest{
		WorkspaceId: f.workspaceID,
		Tty:         true,
		Script:      `stty -echo -opost; printf x >> starts; printf '%s' "$PREFIX"; IFS= read -r line; printf '%s' "$line"; exit 13`,
		Env:         map[string]string{"PREFIX": "out:"},
	})
	actor := iampub.FormatUserID(f.actorID)
	running := recoverExecution(f.asOwner(), t, f.executions, f.workspaceID, actor, workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING)
	id := requireExecutionID(t, running.GetExecutionId())
	want := &workspacev1.Execution{
		WorkspaceId: f.workspaceID, ExecutionId: started.GetExecutionId(), InitiatorId: &actor,
		CreatedAt: started.GetCreatedAt(), Phase: workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING,
	}
	if want.GetCreatedAt() == nil || !proto.Equal(running, want) {
		t.Fatal("unexpected fields or identity in running execution summary")
	}
	_, err := f.processes.GetProcess(f.asOwner(), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: id.UUID().String()})
	harness.AssertCode(t, err, connect.CodeInvalidArgument, workspace.CodeInvalidInput)
	ctx, ws := f.openExecutionWorkspace(t, 10*time.Second)
	results := requireProcessCapability[workspace.ProcessResultReader](t, ws)
	if state, lookupErr := results.ProcessResult(ctx, id); lookupErr != nil || state != nil {
		t.Fatalf("pending result: %+v %v", state, lookupErr)
	}
	p, err := ws.Attach(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Detach()
	executionID := p.ExecutionID().String()
	if p.ExecutionID() != id || !proto.Equal(f.ownerProcess(t, executionID), started) {
		t.Fatal("recovered execution did not identify the original terminal")
	}
	ready := awaitOutputContains(f.asOwner(), t, f.processes, f.workspaceID, executionID, 0, "out:")
	if ready.eof || ready.sawGap {
		t.Fatalf("unexpected ready state before input: %+v", ready)
	}
	input, err := f.processes.SendInput(f.asOwner(), &workspacev1.SendInputRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID, Data: []byte("input\n")})
	if err != nil || input.GetOutcome() != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatal(input, err)
	}
	got := f.waitForProcess(t, executionID)
	requireProcessExit(t, got, 13)
	if got.GetExecutionId() != executionID || got.GetCanInput() {
		t.Fatal(got)
	}
	out := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, executionID, 0)
	if out.sawGap || !out.eof || string(out.data) != "out:input" || out.nextOffset != 9 {
		t.Fatalf("actual output: %+v", out)
	}
	if code := d.stop(t); code != 0 {
		t.Fatal(code)
	}
	for range 2 {
		if offline := f.ownerProcess(t, executionID); !proto.Equal(offline, got) {
			t.Fatalf("offline inspection changed the recorded process: %v", offline)
		}
		state, lookupErr := results.ProcessResult(ctx, id)
		if lookupErr != nil || state == nil || state.ExitCode != 13 || p.Offset() != 0 {
			t.Fatal(state, lookupErr)
		}
	}
	finished := recoverExecution(f.asOwner(), t, f.executions, f.workspaceID, actor, workspacev1.ExecutionPhase_EXECUTION_PHASE_FINISHED)
	want.Phase, want.FinishedAt = workspacev1.ExecutionPhase_EXECUTION_PHASE_FINISHED, finished.GetFinishedAt()
	want.ExitKind, want.ExitCode = workspacev1.ExecutionExitKind_EXECUTION_EXIT_KIND_EXIT, new(int32(13))
	if want.GetFinishedAt() == nil || !proto.Equal(finished, want) {
		t.Fatal("offline summary changed identity, exposed extra data or lost the result")
	}
	if starts, readErr := os.ReadFile(filepath.Join(dir, "starts")); readErr != nil || string(starts) != "x" || f.processCount(t) != 1 {
		t.Fatalf("expected a single start, markers: %q, %v", starts, readErr)
	}
	if output, readErr := requireProcessCapability[workspace.OutputReader](t, p).ReadOutput(ctx, 0, 128); readErr == nil {
		if string(output.Data) != "out:input" || !output.EOF {
			t.Fatalf("wrong cached output: %+v", output)
		}
	} else if !errors.Is(readErr, workspace.ErrWorkspaceOffline) {
		t.Fatal(readErr)
	}
}

func TestMemohdResumesFromSavedOffsets(t *testing.T) {
	t.Run("without a subscriber", func(t *testing.T) {
		checkProcessResume(t, newMemohdFixture(t), nil)
	})
	t.Run("early notification handled twice", func(t *testing.T) {
		hints := make(chan workspace.ProcessResultAvailableV1, 1)
		checkProcessResume(t, newMemohdFixture(t, captureProcessResult(hints)), hints)
	})
}

func captureProcessResult(hints chan<- workspace.ProcessResultAvailableV1) harness.OSSAppOption {
	return harness.WithEventSubscribers(func(reg *events.SubscriberRegistry) {
		reg.Register(events.Subscriber{
			Name:       "test.workspace_result_observer",
			EventTypes: []string{workspace.EventProcessResultAvailableV1},
			Handler: events.TxHandler(func(_ context.Context, _ db.Tx, event events.StoredEvent) error {
				var hint workspace.ProcessResultAvailableV1
				if err := json.Unmarshal(event.Payload, &hint, json.RejectUnknownMembers(true)); err != nil {
					return err
				}
				select {
				case hints <- hint:
				default:
				}
				return nil
			}),
		})
	})
}

func checkProcessResume(t *testing.T, f *memohdFixture, hints <-chan workspace.ProcessResultAvailableV1) {
	t.Helper()
	dir := t.TempDir()
	d := f.startAt(t, f.app.Public.URL, "--workdir", dir)
	started := f.createWhenOnline(t, d, &workspacev1.SpawnProcessRequest{
		WorkspaceId: f.workspaceID,
		Tty:         true,
		Script:      `stty -echo -opost; printf x >> starts; printf first; IFS= read -r _; printf second; printf tail >&2; exit 17`,
	})
	executionID := requireExecutionID(t, started.GetExecutionId())
	ctx, ws := f.openExecutionWorkspace(t, memohdTimeout)
	p, err := ws.Attach(ctx, executionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var prefix strings.Builder
	for chunk, readErr := range p.Output(ctx) {
		if readErr != nil {
			t.Fatal(readErr)
		}
		prefix.Write(chunk.Data)
		if prefix.String() == "first" {
			// The live iterator still owns its cursor while input holds the process open.
			for range 2 {
				record := f.ownerProcess(t, executionID.String())
				if !proto.Equal(record, started) || record.GetOutcome() != nil {
					t.Fatalf("pending process changed during inspection: %v", record)
				}
				part := readOutputSlice(f.asOwner(), t, f.processes, f.workspaceID, executionID.String(), 1, 2)
				if part.GetByteOffset() != 1 || string(part.GetData()) != "ir" || part.GetNextByteOffset() != 3 || part.GetEof() {
					t.Fatalf("repeated history read: %v", part)
				}
			}
			break
		}
	}
	from := p.Offset()
	if from != 5 {
		t.Fatalf("read position before detaching: %d", from)
	}
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	_, err = p.Wait(short)
	stop()
	p.Detach()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait while awaiting input: %v", err)
	}
	sent, err := f.processes.SendInput(f.asOwner(), &workspacev1.SendInputRequest{
		WorkspaceId: f.workspaceID, ExecutionId: executionID.String(), Data: []byte("go\n"),
	})
	if err != nil || sent.GetOutcome() != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatal(sent, err)
	}
	var hint workspace.ProcessResultAvailableV1
	if hints != nil {
		select {
		case hint = <-hints:
		case <-ctx.Done():
			t.Fatal("missing result notification")
		}
	}
	tenant, id := f.workspaceIDs(t)
	api := f.app.Assembly.Workspace.API()
	var reopened workspace.Workspace
	for range 2 {
		target, saved := id, executionID
		if hints != nil {
			target = workspace.WorkspaceIDFromUUID(hint.WorkspaceID)
			saved = requireExecutionID(t, hint.ExecutionID)
			if saved != executionID || target != id || hint.TenantID != tenant.UUID() {
				t.Fatal("result notification did not identify the original process")
			}
		}
		reopened, err = api.Open(ctx, target)
		if err != nil {
			t.Fatal(err)
		}
		results := requireProcessCapability[workspace.ProcessResultReader](t, reopened)
		if hints == nil {
			waitFor(t, "saved result without a notification", func() bool {
				state, lookupErr := results.ProcessResult(ctx, saved)
				if lookupErr != nil {
					t.Fatal(lookupErr)
				}
				return state != nil
			})
		}
		state, lookupErr := results.ProcessResult(ctx, saved)
		if lookupErr != nil || state == nil || state.ExitCode != 17 || state.OutputIncomplete {
			t.Fatalf("saved result: %+v, %v", state, lookupErr)
		}
	}
	next, err := reopened.Attach(ctx, executionID, from)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Detach()
	var tail strings.Builder
	for chunk, readErr := range next.Output(ctx) {
		if readErr != nil {
			t.Fatal(readErr)
		}
		tail.Write(chunk.Data)
	}
	state, err := next.Wait(ctx)
	if err != nil || state == nil || state.ExitCode != 17 || tail.String() != "secondtail" {
		t.Fatalf("resumed output: %q, result: %+v, %v", tail.String(), state, err)
	}
	if starts, readErr := os.ReadFile(filepath.Join(dir, "starts")); readErr != nil || string(starts) != "x" || f.processCount(t) != 1 {
		t.Fatalf("expected one execution, markers: %q, %v", starts, readErr)
	}
}

func requireProcessCapability[T any](t *testing.T, handle any) T {
	t.Helper()
	capability, ok := handle.(T)
	if !ok {
		t.Fatalf("%T does not offer %T", handle, (*T)(nil))
	}
	return capability
}
