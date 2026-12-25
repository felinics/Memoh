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

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
)

func TestMemohdWorkspaceExecutionContract(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)
	// Wait for a connected daemon before exercising one-shot commands.
	f.runToEnd(t, daemon, "true")
	tenant, err := iampub.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	id, err := workspace.ParseWorkspaceID(f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	actor := authctxtest.Customer(f.actorID, tenant.UUID(), workspace.PermRead, workspace.PermWrite, workspace.PermExecute, workspace.PermTeam)
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), actor), 30*time.Second)
	defer cancel()
	ws, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("bounded capture preserves exit and history", func(t *testing.T) {
		for _, combined := range []bool{false, true} {
			cmd := ws.Command("sh", "-c", "printf prefix; head -c 180000 /dev/zero; printf end; exit 9")
			cmd.MaxCaptureBytes = 6
			run := cmd.Output
			if combined {
				run = cmd.CombinedOutput
			}
			data, runErr := run(ctx)
			exit, ok := errors.AsType[*workspace.ExitError](runErr)
			if string(data) != "prefix" || !errors.Is(runErr, workspace.ErrOutputTruncated) || errors.Is(runErr, workspace.ErrOutputLost) || !ok || exit.ExitCode != 9 || cmd.State.OutputIncomplete {
				t.Fatalf("capture: %d bytes, state %+v, error %v", len(data), cmd.State, runErr)
			}
			out, err := requireProcessCapability[workspace.OutputReader](t, cmd.Process).ReadOutput(ctx, workspace.StreamStdout, 180006, 3)
			if err != nil || string(out.Data) != "end" || !out.EOF {
				t.Fatalf("tail after truncation: %+v %v", out, err)
			}
		}
	})
	t.Run("target execution timeout", func(t *testing.T) {
		cmd := ws.Command("sh", "-c", "printf ready; exec sleep 15")
		cmd.Timeout = 500 * time.Millisecond
		data, runErr := cmd.CombinedOutput(ctx)
		exit, ok := errors.AsType[*workspace.ExitError](runErr)
		if !ok || exit.TerminationReason != "timeout" || string(data) != "ready" || cmd.State.Success() {
			t.Fatalf("timeout output %q, state %+v, error %v", data, cmd.State, runErr)
		}
		quick := ws.Command("sh", "-c", "exit 0")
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
			cmd := project.ws.Command("sh", "-c", `test -z "${MEMOHD_TOKEN+x}" && printf '%s:' "$MARKER" && cat ../AGENTS.md`)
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
		cmd := alpha.Command("cat", "AGENTS.md")
		cmd.Dir = filepath.Join(root, "beta")
		out, runErr := cmd.Output(ctx)
		if runErr != nil || string(out) != "beta" {
			t.Fatalf("absolute override: %q %v", out, runErr)
		}
	})
	t.Run("pipe input modes and history", func(t *testing.T) {
		empty, runErr := ws.Command("cat").Output(ctx)
		if runErr != nil || len(empty) != 0 {
			t.Fatalf("default EOF: %q %v", empty, runErr)
		}
		cmd := ws.Command("cat")
		cmd.Stdin = strings.NewReader("from reader\x00")
		copied, runErr := cmd.Output(ctx)
		if runErr != nil || string(copied) != "from reader\x00" {
			t.Fatalf("copied input %q: %v", copied, runErr)
		}
		p, startErr := ws.Command("sh", "-c", `cat; printf done >&2; exit 5`).Spawn(ctx)
		if startErr != nil {
			t.Fatal(startErr)
		}
		ref := p.Ref()
		if sendErr := p.SendInput(ctx, []byte("before-")); sendErr != nil {
			t.Fatal(sendErr)
		}
		p.Detach()
		next, attachErr := ws.Attach(ctx, ref, nil)
		if attachErr != nil {
			t.Fatal(attachErr)
		}
		defer next.Detach()
		if sendErr := next.SendInput(ctx, []byte("after")); sendErr != nil {
			t.Fatal(sendErr)
		}
		if closeErr := next.CloseStdin(ctx); closeErr != nil {
			t.Fatal(closeErr)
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
			stream workspace.Stream
			offset int64
			want   string
		}{{workspace.StreamStdout, 7, "after"}, {workspace.StreamStderr, 0, "done"}, {workspace.StreamStdout, 0, "before-after"}} {
			chunk, readErr := history.ReadOutput(ctx, tc.stream, tc.offset, 64)
			if readErr != nil || string(chunk.Data) != tc.want || !chunk.EOF || next.Offsets()[tc.stream] != 0 {
				t.Fatalf("history: %+v %v", chunk, readErr)
			}
		}
	})
	t.Run("nonzero exit and both pipes", func(t *testing.T) {
		out, runErr := ws.Command("sh", "-c", "printf abc; printf xyz >&2; exit 17").CombinedOutput(ctx)
		exit, ok := errors.AsType[*workspace.ExitError](runErr)
		if !ok || exit.ExitCode != 17 || len(out) != 6 || !strings.Contains(string(out), "abc") || !strings.Contains(string(out), "xyz") {
			t.Fatalf("combined output %q, exit %v", out, runErr)
		}
	})
	t.Run("resume after canceled wait", func(t *testing.T) {
		p, startErr := ws.Command("sh", "-c", "printf first; sleep 0.3; printf second; exit 9").Spawn(ctx)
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
		ref, from := p.Ref(), p.Offsets()
		p.Detach()
		next, attachErr := ws.Attach(ctx, ref, from)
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
	t.Run("interactive input and resize", func(t *testing.T) {
		cmd := ws.Command("sh", "-c", `stty -echo; printf 'ready'; read -r reply; printf '%s ' "$reply"; stty size`)
		cmd.Terminal = workspace.TerminalSize{Rows: 24, Columns: 80}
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
		if resizeErr := p.Resize(ctx, workspace.TerminalSize{Rows: 35, Columns: 100}); resizeErr != nil {
			t.Fatal(resizeErr)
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
		if waitErr != nil || !state.Success() || strings.TrimSpace(got.String()) != "readyhello 35 100" {
			t.Fatalf("interactive output=%q state=%+v err=%v", got.String(), state, waitErr)
		}
	})
}

func TestMemohdFileAccessIsOptInAndBoundToTheOriginalMachine(t *testing.T) {
	f := newMemohdFixture(t)
	tenant, err := iampub.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	id, err := workspace.ParseWorkspaceID(f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := authctx.WithContext(t.Context(), authctxtest.Customer(f.actorID, tenant.UUID(), workspace.DefaultOwnerPermissions()...))
	ws, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	observe := func() *workspacev1.Environment {
		t.Helper()
		info, getErr := f.owner.GetWorkspace(f.asOwner(), &workspacev1.GetWorkspaceRequest{WorkspaceId: f.workspaceID})
		if getErr != nil || info.GetWorkspace().GetKind() != workspacev1.WorkspaceKind_WORKSPACE_KIND_USER_MACHINE || info.GetWorkspace().GetOwnership() != workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT || info.GetWorkspace().GetLifecycle() != workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED {
			t.Fatal(info, getErr)
		}
		return info.GetWorkspace().GetEnvironment()
	}
	if env := observe(); env.GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE || env.GetFiles() || env.GetProcess() {
		t.Fatal(env)
	}
	initial := t.TempDir()
	plain := f.startAt(t, f.app.Public.URL, "--workdir", initial)
	waitFor(t, "machine availability without a probe", func() bool {
		return observe().GetAvailability() == workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE
	})
	listed, listErr := f.owner.ListWorkspaces(f.asOwner(), &workspacev1.ListWorkspacesRequest{})
	items := harness.Must(t, listed, listErr).GetItems()
	if len(items) != 1 || items[0].GetId() != f.workspaceID || items[0].GetEnvironment().GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE || !items[0].GetEnvironment().GetProcess() || items[0].GetEnvironment().GetFiles() {
		t.Fatal("the list did not reflect the connected machine's capabilities")
	}
	if env := observe(); env.GetOs() != runtime.GOOS || env.GetArch() != runtime.GOARCH || env.GetFiles() || !env.GetProcess() || !env.GetPty() || f.processCount(t) != 0 {
		t.Fatal(env)
	}
	if err = ws.Command("touch", "working").Run(ctx); err != nil {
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
	offline, listErr := f.owner.ListWorkspaces(f.asOwner(), &workspacev1.ListWorkspacesRequest{})
	remaining := harness.Must(t, offline, listErr).GetItems()
	if len(remaining) != 1 || remaining[0].GetId() != f.workspaceID || remaining[0].GetKind() != workspacev1.WorkspaceKind_WORKSPACE_KIND_USER_MACHINE || remaining[0].GetOwnership() != workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT || remaining[0].GetLifecycle() != workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED {
		t.Fatal("disconnect changed the team registration")
	}
	if env := remaining[0].GetEnvironment(); env.GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_OFFLINE || env.GetProcess() || env.GetPty() || env.GetFiles() || env.GetOs() != "" || env.GetArch() != "" {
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
	if env, envErr := requireProcessCapability[workspace.EnvironmentReader](t, ws).Environment(ctx); envErr != nil || !env.Files || !env.Process || !env.PTY || env.OS != runtime.GOOS {
		t.Fatal(env, envErr)
	}
	files := ws.Files()
	if err = files.WriteFile(ctx, "marker", []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, runErr := ws.Command("cat", "marker").Output(ctx); runErr != nil || string(output) != "one" {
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
	if err = ws.Command("touch", "drift").Run(ctx); !errors.Is(err, workspace.ErrStartFailed) {
		t.Fatalf("expected explicit rejection of replaced workdir: %v", err)
	}
	waitFor(t, "directory rejection to reach the original record", func() bool {
		var n int
		if queryErr := f.pg.QueryRow(ctx, `SELECT count(*) FROM ws_terminals WHERE result='start_failed'`).Scan(&n); queryErr != nil {
			t.Fatal(queryErr)
		}
		return n == 1
	})
	if _, err = os.Stat(filepath.Join(outside, "drift")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("started in another directory", err)
	}
	child, err := ws.WithDir(ctx, ".")
	if err != nil {
		t.Fatal(err)
	}
	prepared := child.Command("touch", "unverified")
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
		if _, err = old.Command("touch", "unverified").Spawn(ctx); !errors.Is(err, workspace.ErrWorkspaceRestarted) {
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
	live, startErr := fresh.Command("cat").Spawn(ctx)
	if startErr != nil {
		t.Fatal(startErr)
	}
	defer live.Detach()
	if _, err = ws.Attach(ctx, live.Ref(), nil); !errors.Is(err, workspace.ErrWorkspaceRestarted) {
		t.Fatalf("old handle attached to replacement: %v", err)
	}
	if err = live.CloseStdin(ctx); err != nil {
		t.Fatal(err)
	}
	if st, e := live.Wait(ctx); e != nil || !st.Success() {
		t.Fatal(st, e)
	}
	if st, e := requireProcessCapability[workspace.ProcessResultReader](t, ws).ProcessResult(ctx, live.Ref()); e != nil || !st.Success() {
		t.Fatal(st, e)
	}
	if _, err = fresh.Files().ReadFile(ctx, "marker"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("replacement project changed: %v", err)
	}
}

func TestMemohdProcessReferenceAcrossRPCAndWorkspaceAPI(t *testing.T) {
	f := newMemohdFixture(t)
	dir := t.TempDir()
	d := f.startAt(t, f.app.Public.URL, "--workdir", dir)
	started := f.createWhenOnline(t, d, &workspacev1.SpawnProcessRequest{WorkspaceId: f.workspaceID, Argv: []string{"sh", "-c", `printf %s "$PREFIX"; cat; exit 13`}, Env: map[string]string{"PREFIX": "out:"}, Mode: &workspacev1.SpawnProcessRequest_Pipe{Pipe: &workspacev1.PipeMode{Stdin: true}}})
	ref := workspace.ProcessRef(started.GetRef())
	tenant, err := iampub.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	id, err := workspace.ParseWorkspaceID(f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), authctxtest.Customer(f.actorID, tenant.UUID(), workspace.PermRead, workspace.PermWrite, workspace.PermExecute, workspace.PermTeam)), 10*time.Second)
	defer cancel()
	ws, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	results := requireProcessCapability[workspace.ProcessResultReader](t, ws)
	if state, lookupErr := results.ProcessResult(ctx, ref); lookupErr != nil || state != nil {
		t.Fatalf("pending result: %+v %v", state, lookupErr)
	}
	p, err := ws.Attach(ctx, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Detach()
	input, err := f.processes.SendInput(f.asOwner(), &workspacev1.SendInputRequest{WorkspaceId: f.workspaceID, ProcessRef: string(ref), Data: []byte("input")})
	if err != nil || input.GetOutcome() != workspacev1.InputOutcome_INPUT_OUTCOME_OK {
		t.Fatal(input, err)
	}
	closed, err := f.processes.CloseStdin(f.asOwner(), &workspacev1.CloseStdinRequest{WorkspaceId: f.workspaceID, ProcessRef: string(ref)})
	if err != nil || closed.GetOutcome() != workspacev1.InputOutcome_INPUT_OUTCOME_OK {
		t.Fatal(closed, err)
	}
	got := f.waitForProcess(t, string(ref))
	if got.GetExitCode() != 13 || got.GetRef() != string(ref) || got.GetPtySize() != nil {
		t.Fatal(got)
	}
	out, err := f.processes.ReadOutput(f.asOwner(), &workspacev1.ReadOutputRequest{WorkspaceId: f.workspaceID, ProcessRef: string(ref), Channel: workspacev1.OutputChannel_OUTPUT_CHANNEL_STDOUT, MaxBytes: 128})
	if err != nil || string(out.GetData()) != "out:input" || !out.GetEof() {
		t.Fatalf("actual output: %v %v", out, err)
	}
	if code := d.stop(t); code != 0 {
		t.Fatal(code)
	}
	for range 2 {
		state, lookupErr := results.ProcessResult(ctx, ref)
		if lookupErr != nil || state.ExitCode != 13 || p.Offsets()[workspace.StreamStdout] != 0 {
			t.Fatal(state, lookupErr)
		}
	}
	if n := f.processCount(t); n != 1 {
		t.Fatalf("found %d processes", n)
	}
	if output, readErr := requireProcessCapability[workspace.OutputReader](t, p).ReadOutput(ctx, workspace.StreamStdout, 0, 128); readErr == nil {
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
				if err := json.Unmarshal(event.Payload, &hint); err != nil {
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
	// EOF releases both tails only after the first reader has detached.
	started := f.createWhenOnline(t, d, &workspacev1.SpawnProcessRequest{
		WorkspaceId: f.workspaceID,
		Argv:        []string{"sh", "-c", `printf x >> starts; printf first; printf err >&2; cat >/dev/null; printf second; printf tail >&2; exit 17`},
		Mode:        &workspacev1.SpawnProcessRequest_Pipe{Pipe: &workspacev1.PipeMode{Stdin: true}},
	})
	ref := workspace.ProcessRef(started.GetRef())
	tenant, err := iampub.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	id, err := workspace.ParseWorkspaceID(f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	actor := authctxtest.Customer(f.actorID, tenant.UUID(), workspace.PermRead, workspace.PermWrite, workspace.PermExecute, workspace.PermTeam)
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), actor), memohdTimeout)
	defer cancel()
	api := f.app.Assembly.Workspace.API()
	ws, err := api.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ws.Attach(ctx, ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	prefix := make(map[workspace.Stream]string)
	for chunk, readErr := range p.Output(ctx) {
		if readErr != nil {
			t.Fatal(readErr)
		}
		prefix[chunk.Stream] += string(chunk.Data)
		if prefix[workspace.StreamStdout] == "first" && prefix[workspace.StreamStderr] == "err" {
			break
		}
	}
	from := p.Offsets()
	if from[workspace.StreamStdout] != 5 || from[workspace.StreamStderr] != 3 {
		t.Fatalf("read positions before detaching: %v", from)
	}
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	_, err = p.Wait(short)
	stop()
	p.Detach()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait with open stdin: %v", err)
	}
	closed, err := f.processes.CloseStdin(f.asOwner(), &workspacev1.CloseStdinRequest{WorkspaceId: f.workspaceID, ProcessRef: string(ref)})
	if err != nil || closed.GetOutcome() != workspacev1.InputOutcome_INPUT_OUTCOME_OK {
		t.Fatal(closed, err)
	}
	var hint workspace.ProcessResultAvailableV1
	if hints != nil {
		select {
		case hint = <-hints:
		case <-ctx.Done():
			t.Fatal("missing result notification")
		}
	}
	// Deliver the same early hint twice to independent readers. Neither reader
	// may need a subscription, a previously opened handle, or a live iterator.
	var reopened workspace.Workspace
	for range 2 {
		target, saved := id, ref
		if hints != nil {
			if hint.Ref != ref || hint.WorkspaceID != id.UUID() || hint.TenantID != tenant.UUID() {
				t.Fatal("result notification did not identify the original process")
			}
			target, saved = workspace.WorkspaceIDFromUUID(hint.WorkspaceID), hint.Ref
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
	next, err := reopened.Attach(ctx, ref, from)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Detach()
	tail := make(map[workspace.Stream]string)
	for chunk, readErr := range next.Output(ctx) {
		if readErr != nil {
			t.Fatal(readErr)
		}
		tail[chunk.Stream] += string(chunk.Data)
	}
	state, err := next.Wait(ctx)
	if err != nil || state == nil || state.ExitCode != 17 || tail[workspace.StreamStdout] != "second" || tail[workspace.StreamStderr] != "tail" {
		t.Fatalf("resumed output: %q, result: %+v, %v", tail, state, err)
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
