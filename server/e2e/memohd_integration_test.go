//go:build linux || darwin

package e2e_test

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

const (
	memohdTimeout = 30 * time.Second
	// memohdExitNoPerm is the exit status for a refused credential.
	memohdExitNoPerm = 77
	// memohdExitConfig is the exit status for a state directory in use or legacy state.
	memohdExitConfig = 78
)

// memohdFixture is a server with one Workspace and its credential.
type memohdFixture struct {
	browser     harness.Browser
	app         *harness.OSSApp
	pg          *pgx.Conn
	workspaces  workspacev1connect.WorkspaceServiceClient
	credentials workspacev1connect.MachineCredentialServiceClient
	processes   workspacev1connect.ProcessControlServiceClient
	executions  workspacev1connect.ExecutionServiceClient
	asOwner     func() context.Context
	tenant      string
	actorID     uuid.UUID
	workspaceID string
	credential  *workspacev1.IssueWorkspaceCredentialResponse
	bin         string
	stateDir    string
}

// workspaceTestProcess tracks a locally built server or daemon.
type workspaceTestProcess struct {
	cmd    *exec.Cmd
	stderr *lockedBuffer
	done   chan struct{}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func normalizePTY(data []byte) string {
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

func TestMemohdRunsACommandForTheServer(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)

	terminal := f.runToEnd(t, daemon, "echo hi")
	requireProcessExit(t, terminal, 0)
	if terminal.GetCanInput() {
		t.Fatal("finished terminal reported can_input=true")
	}
	outcome := terminal.GetOutcome()
	if outcome.StdoutOffset == nil || outcome.GetOutputMayBeIncomplete() {
		t.Fatalf("outcome = %v, want complete output with final length", outcome)
	}
	out := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, terminal.GetExecutionId(), 0)
	if out.sawGap || !out.eof || out.nextOffset != outcome.GetStdoutOffset() || normalizePTY(out.data) != "hi\n" {
		t.Fatalf("output = %q (next=%d gap=%t eof=%t), want %q up to %d", out.data, out.nextOffset, out.sawGap, out.eof, "hi\n", outcome.GetStdoutOffset())
	}
	// Reading again at offset 0 returns the same retained slice while within retention TTL.
	replay := readOutputSlice(f.asOwner(), t, f.processes, f.workspaceID, terminal.GetExecutionId(), 0, 1024)
	if replay.GetByteOffset() != 0 || !bytes.Equal(replay.GetData(), out.data) || !replay.GetEof() {
		t.Fatalf("repeated read changed retained slice: %v", replay)
	}
	if f.processCount(t) != 1 {
		t.Fatalf("recent executions = %d, want 1", f.processCount(t))
	}
	f.requireNoSpawnTask(t)

	if code := daemon.stop(t); code != 0 {
		t.Fatalf("exit status after SIGTERM = %d, want 0\n%s", code, daemon.stderr)
	}
	if strings.Contains(daemon.stderr.String(), f.credential.GetToken()) {
		t.Fatal("memohd logged its credential")
	}
}

func TestMemohdReadOutputReportsGapAfterRingWrap(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)
	// Exceed the daemon's 1 MiB active circular buffer before reading.
	process := f.runToEnd(t, daemon, `stty raw -echo; printf prefix; dd if=/dev/zero bs=65536 count=20 2>/dev/null; printf tail; exit 17`)
	requireProcessExit(t, process, 17)
	outcome := process.GetOutcome()
	if outcome.StdoutOffset == nil || outcome.GetStdoutOffset() <= 1<<20 {
		t.Fatalf("expected > 1 MiB output length, got %v", outcome)
	}
	first := readOutputSlice(f.asOwner(), t, f.processes, f.workspaceID, process.GetExecutionId(), 0, 64)
	if first.GetByteOffset() <= 0 || len(first.GetData()) == 0 || first.GetEof() {
		t.Fatalf("expected explicit gap past offset 0, got byte_offset=%d len=%d eof=%t", first.GetByteOffset(), len(first.GetData()), first.GetEof())
	}
	// Repeating the evicted read must report the same gap instead of pretending output is contiguous.
	again := readOutputSlice(f.asOwner(), t, f.processes, f.workspaceID, process.GetExecutionId(), 0, 64)
	if again.GetByteOffset() != first.GetByteOffset() || !bytes.Equal(again.GetData(), first.GetData()) {
		t.Fatalf("repeated evicted read diverged: first=%d again=%d", first.GetByteOffset(), again.GetByteOffset())
	}
	tail := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, process.GetExecutionId(), first.GetByteOffset())
	if tail.sawGap || !tail.eof || tail.nextOffset != outcome.GetStdoutOffset() || !bytes.HasSuffix(tail.data, []byte("tail")) {
		t.Fatalf("tail drain mismatch: next=%d want=%d gap=%t eof=%t", tail.nextOffset, outcome.GetStdoutOffset(), tail.sawGap, tail.eof)
	}
	atEOF := readOutputSlice(f.asOwner(), t, f.processes, f.workspaceID, process.GetExecutionId(), tail.nextOffset, 64)
	if atEOF.GetByteOffset() != tail.nextOffset || len(atEOF.GetData()) != 0 || !atEOF.GetEof() {
		t.Fatalf("EOF read mismatch: %v", atEOF)
	}
}

func TestMemohdRestartsWithTheSameStateAndRefusesLegacyLedger(t *testing.T) {
	f := newMemohdFixture(t)
	// Legacy SQLite ledger and non-empty output directories must fail closed without altering files.
	for name, setup := range map[string]func(string) string{
		"memohd.db": func(dir string) string {
			p := filepath.Join(dir, "memohd.db")
			if err := os.WriteFile(p, []byte("legacy-ledger-sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		},
		"output": func(dir string) string {
			outDir := filepath.Join(dir, "output")
			if err := os.MkdirAll(outDir, 0o700); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(outDir, "chunk")
			if err := os.WriteFile(p, []byte("legacy-output-sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		},
	} {
		t.Run("refuses_"+name, func(t *testing.T) {
			legacyDir := t.TempDir()
			sentinel := setup(legacyDir)
			before, err := os.ReadFile(sentinel)
			if err != nil {
				t.Fatal(err)
			}
			legacy := *f
			legacy.stateDir = legacyDir
			proc := legacy.start(t)
			if code := proc.wait(t); code != memohdExitConfig || !strings.Contains(proc.stderr.String(), "back up") {
				t.Fatalf("legacy state dir exit = %d, want %d with backup hint\n%s", code, memohdExitConfig, proc.stderr)
			}
			after, err := os.ReadFile(sentinel)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("legacy sentinel modified or deleted: %v", err)
			}
		})
	}

	first := f.start(t)
	f.runToEnd(t, first, "echo hi")
	pid, activeID := f.startLoop(t, first)
	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = proc.Kill()
		_ = proc.Release()
	}()
	if code := first.stop(t); code != 0 {
		t.Fatalf("exit status = %d, want 0\n%s", code, first.stderr)
	}
	second := f.start(t)
	terminal := f.runToEnd(t, second, "exit 3")
	requireProcessExit(t, terminal, 3)
	// A restarted daemon never recovers or accepts writes for an earlier boot's execution.
	sent, err := f.processes.SendInput(f.asOwner(), &workspacev1.SendInputRequest{
		WorkspaceId: f.workspaceID, ExecutionId: activeID, Data: []byte("stale\n"),
	})
	if err == nil && sent.GetOutcome() == workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatal("stale execution accepted input after daemon restart")
	}
}

func TestMemohdKillsACommandOnRequest(t *testing.T) {
	f := newMemohdFixture(t)
	key, err := f.browser.CreateTenantAPIKey(f.asOwner(), &iamv1.CreateTenantAPIKeyRequest{
		Name: "process control", Scopes: []string{string(workspacepub.PermUse)},
	})
	execute := harness.MachineContext(t.Context(), harness.Must(t, key, err).GetRawKey(), f.tenant)
	daemon := f.start(t)
	pid, _ := f.startLoop(t, daemon)

	// The starter lost the response ID. The scoped key must recover the same attempt.
	running := recoverExecution(f.asOwner(), t, f.executions, f.workspaceID, iampub.FormatUserID(f.actorID), workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING)
	executionID := running.GetExecutionId()
	rpc := rpckit.NewClient(f.app.Public.Client(), f.app.Public.URL)
	summaries := workspacev1connect.NewExecutionServiceClient(rpc)
	summary := recoverExecution(execute, t, summaries, f.workspaceID, iampub.FormatUserID(f.actorID), workspacev1.ExecutionPhase_EXECUTION_PHASE_RUNNING)
	if summary.GetExecutionId() != executionID {
		t.Fatal("key observed a different execution")
	}
	narrow, err := f.browser.CreateTenantAPIKey(f.asOwner(), &iamv1.CreateTenantAPIKeyRequest{
		Name: "tenant only", Scopes: []string{string(iampub.PermTenantRead)},
	})
	restricted := harness.MachineContext(t.Context(), harness.Must(t, narrow, err).GetRawKey(), f.tenant)
	_, err = summaries.ListExecutions(restricted, &workspacev1.ListExecutionsRequest{WorkspaceId: f.workspaceID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = summaries.GetExecution(restricted, &workspacev1.GetExecutionRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	control := workspacev1connect.NewProcessControlServiceClient(rpc)
	_, err = control.KillProcess(restricted, &workspacev1.KillProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	ownerBefore := f.ownerProcess(t, executionID)
	if !ownerBefore.GetCanInput() || ownerBefore.GetOutcome() != nil {
		t.Fatalf("expected active writable owner process, got %+v", ownerBefore)
	}
	before, err := control.GetProcess(execute, &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	if got := harness.Must(t, before, err).GetProcess(); got.GetExecutionId() != executionID || got.GetCanInput() || got.GetOutcome() != nil {
		t.Fatal("unexpected process view for non-initiator key before kill")
	}
	killed, err := control.KillProcess(execute, &workspacev1.KillProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	if got := harness.Must(t, killed, err).GetProcess(); got.GetExecutionId() != executionID {
		t.Fatalf("terminal = %+v, want matching execution ID", killed.GetProcess())
	}
	waitFor(t, "the command to end", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
	terminal := f.waitForProcess(t, executionID)
	if outcome := terminal.GetOutcome(); terminal.GetCanInput() || outcome.GetKind() != workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_KILLED || outcome.StdoutOffset == nil {
		t.Fatalf("terminal = %+v, want killed result with final offset and can_input=false", terminal)
	}
	// Repeating KillProcess after exit must not create a second execution.
	_, _ = control.KillProcess(execute, &workspacev1.KillProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	if f.processCount(t) != 1 {
		t.Fatal("recovering or stopping an execution ID started another process")
	}
}

func TestMemohdStopsWhenItsCredentialIsRevoked(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)
	pid, executionID := f.startLoop(t, daemon)

	revoked, err := f.credentials.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: f.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)
	if code := daemon.wait(t); code != memohdExitNoPerm || !strings.Contains(daemon.stderr.String(), "revoked") {
		t.Fatalf("exit status after revocation = %d, want %d and the reason\n%s", code, memohdExitNoPerm, daemon.stderr)
	}
	waitFor(t, "the command to end", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
	// Local termination is not a confirmed exit on the server.
	record := f.ownerProcess(t, executionID)
	if record.GetExecutionId() != executionID || record.GetAccessRevokedAt() == nil || record.GetCanInput() || record.GetOutcome() != nil {
		t.Fatal("expected revoked access without input permission or exit report", record)
	}
	_, err = f.processes.ReadOutput(f.asOwner(), &workspacev1.ReadOutputRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID, MaxBytes: 1})
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, workspacepub.CodeAccessRevoked)
}

func TestMemohdStopsItsProcessAndRefusesOtherCredentialsWithoutRebinding(t *testing.T) {
	f := newMemohdFixture(t)
	created, err := f.workspaces.RegisterMachine(f.asOwner(), &workspacev1.RegisterMachineRequest{Name: "other"})
	otherID := harness.Must(t, created, err).GetWorkspace().GetId()
	issued, err := f.credentials.IssueWorkspaceCredential(f.asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: otherID})
	other := *f
	other.credential = harness.Must(t, issued, err)
	revoked, err := f.credentials.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: other.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)

	previous := *f
	before := previous.start(t)
	previous.runToEnd(t, before, "echo hi")
	if code := before.stop(t); code != 0 {
		t.Fatalf("stop before rotation: status %d", code)
	}
	revoked, err = f.credentials.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: previous.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)
	issued, err = f.credentials.IssueWorkspaceCredential(f.asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: f.workspaceID})
	f.credential = harness.Must(t, issued, err)

	first := f.start(t)
	pid, _ := f.startLoop(t, first)
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = process.Release() }()
	if code := first.stop(t); code != 0 {
		t.Fatalf("stop memohd: status %d", code)
	}
	waitFor(t, "daemon shutdown to terminate the original PTY", func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})

	identityPath := filepath.Join(f.stateDir, "identity.json")
	identityBefore, err := os.ReadFile(identityPath)
	if err != nil {
		t.Fatal(err)
	}
	for name, stale := range map[string]*memohdFixture{"other Workspace": &other, "before rotation": &previous} {
		if code := stale.start(t).wait(t); code != memohdExitNoPerm {
			t.Fatalf("%s: revoked credential status %d", name, code)
		}
		if data, readErr := os.ReadFile(identityPath); readErr != nil || !bytes.Equal(identityBefore, data) {
			t.Fatalf("%s: rejected credential changed the directory binding: %v", name, readErr)
		}
	}

	revoked, err = f.credentials.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: f.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)
	otherOrigin := httptest.NewServer(f.app.Public.Config.Handler)
	t.Cleanup(otherOrigin.Close)
	for name, origin := range map[string]string{"another origin": otherOrigin.URL, "original origin": f.app.Public.URL} {
		refused := f.startAt(t, origin)
		if code := refused.wait(t); code != memohdExitNoPerm || !strings.Contains(refused.stderr.String(), "revoked") {
			t.Fatalf("%s: status %d, want revocation\n%s", name, code, refused.stderr)
		}
	}
	identityAfter, err := os.ReadFile(identityPath)
	if err != nil || !bytes.Equal(identityBefore, identityAfter) {
		t.Fatalf("revoked start modified or removed identity.json: %v", err)
	}
}

func TestMemohdRefusesAStateDirectoryInUse(t *testing.T) {
	f := newMemohdFixture(t)
	first := f.start(t)
	f.runToEnd(t, first, "echo hi")
	second := f.start(t)
	if code := second.wait(t); code != memohdExitConfig || !strings.Contains(second.stderr.String(), "in use") {
		t.Fatalf("second daemon: exit status %d, want %d and the reason\n%s", code, memohdExitConfig, second.stderr)
	}
	f.runToEnd(t, first, "echo hi")
}

func TestMemohdDoesNotPassItsCredentialToCommands(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)
	// The socket and execution ID locate the terminal. Neither grants access to a personal profile.
	terminal := f.runToEnd(t, daemon, `set -eu
test -S "$MEMOHD_TOOL_SOCKET"
test "$MEMOH_NO_PROFILE" = 1
printf 'ID=%s\n' "$MEMOHD_EXECUTION_ID"
unset MEMOHD_TOOL_SOCKET MEMOHD_EXECUTION_ID MEMOH_NO_PROFILE
exec /usr/bin/env`)
	requireProcessExit(t, terminal, 0)
	out := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, terminal.GetExecutionId(), 0)
	env := normalizePTY(out.data)
	if out.sawGap || !out.eof || terminal.GetOutcome().GetOutputMayBeIncomplete() ||
		!strings.Contains(env, "ID="+terminal.GetExecutionId()+"\n") ||
		!strings.Contains(env, "HOME=") || strings.Contains(env, f.credential.GetToken()) || strings.Contains(env, "wt_") {
		t.Fatal("the command's environment is incomplete, missed execution ID, or contains the credential")
	}
	for line := range strings.Lines(env) {
		if strings.HasPrefix(line, "MEMOHD_") || strings.HasPrefix(line, "MEMOH_") {
			t.Fatal("the command inherited a daemon setting")
		}
	}
}

func newMemohdFixture(t *testing.T, options ...harness.OSSAppOption) *memohdFixture {
	t.Helper()
	defaults := make([]harness.OSSAppOption, 0, 4+len(options))
	defaults = append(defaults, harness.WithNoviceOSSDefaults(), harness.WithRedis(), harness.WithPlainHTTP(), harness.WithWorker())
	app := harness.StartOSSApp(t, append(defaults, options...)...)
	app.Flags.ReplaceSnapshot(nil, []flags.ReleaseRule{{
		Key: "workspace.enabled", Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints,
	}}, nil)
	browser := app.NewBrowser(t)
	registered := registerPasswordUser(t, browser, "memohd-owner@example.com", selfHostInitialPassword, "Memohd Owner", "")
	tenant := registered.GetActiveTenantId()
	user, err := iampub.ParseUserID(registered.GetUser().GetId())
	if err != nil {
		t.Fatal(err)
	}
	rpc := rpckit.NewClient(browser.Client, app.Public.URL)
	f := &memohdFixture{
		app:         app,
		pg:          app.Stack.DB.OpenSuperuser(t),
		tenant:      tenant,
		browser:     browser,
		actorID:     user.UUID(),
		workspaces:  workspacev1connect.NewWorkspaceServiceClient(rpc),
		credentials: workspacev1connect.NewMachineCredentialServiceClient(rpc),
		processes:   workspacev1connect.NewProcessControlServiceClient(rpc),
		executions:  workspacev1connect.NewExecutionServiceClient(rpc),
		asOwner:     func() context.Context { return harness.BrowserTenantContext(t.Context(), browser, tenant) },
		bin:         buildWorkspaceBinary(t, "./cli/memoh"), stateDir: t.TempDir(),
	}
	created, err := f.workspaces.RegisterMachine(f.asOwner(), &workspacev1.RegisterMachineRequest{Name: "laptop"})
	f.workspaceID = harness.Must(t, created, err).GetWorkspace().GetId()
	issued, err := f.credentials.IssueWorkspaceCredential(f.asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: f.workspaceID})
	f.credential = harness.Must(t, issued, err)
	return f
}

func (f *memohdFixture) requireNoSpawnTask(t *testing.T) {
	t.Helper()
	var queued int
	if err := f.pg.QueryRow(t.Context(), `SELECT count(*) FROM river_job WHERE kind='workspace.execution.spawn'`).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("unexpected queued commands: %d %v", queued, err)
	}
}

func buildWorkspaceBinary(t *testing.T, pkg string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), filepath.Base(pkg))
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, pkg) //nolint:gosec // G204: the test builds the binary into its own directory.
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, out)
	}
	return bin
}

// start runs memohd; the test's cleanup terminates it.
func (f *memohdFixture) start(t *testing.T) *workspaceTestProcess {
	t.Helper()
	return f.startAt(t, f.app.Public.URL)
}

func (f *memohdFixture) startAt(t *testing.T, server string, options ...string) *workspaceTestProcess {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), f.bin, "daemon", "run") //nolint:gosec // G204: the test runs the binary it built.
	cmd.Args = append(cmd.Args, options...)
	cmd.Stdin = strings.NewReader(f.credential.GetToken())
	cmd.Env = []string{
		"PATH=/usr/bin:/bin", "HOME=" + t.TempDir(),
		"MEMOHD_SERVER=" + server, "MEMOHD_WORKSPACE=" + f.workspaceID, "MEMOHD_STATE_DIR=" + f.stateDir,
	}
	return startWorkspaceBinary(t, cmd)
}

func startWorkspaceBinary(t *testing.T, cmd *exec.Cmd) *workspaceTestProcess {
	t.Helper()
	p := &workspaceTestProcess{cmd: cmd, stderr: &lockedBuffer{}, done: make(chan struct{})}
	p.cmd.Stderr = p.stderr
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start workspace binary: %v", err)
	}
	go func() {
		_ = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.done
	})
	return p
}

// startLoop runs a script that does not end by itself and returns its PID and execution ID.
func (f *memohdFixture) startLoop(t *testing.T, daemon *workspaceTestProcess) (int, string) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := `echo $$ > ` + shellQuote(pidFile+".tmp") + `; /bin/mv ` + shellQuote(pidFile+".tmp") + ` ` + shellQuote(pidFile) + `; while :; do /bin/sleep 0.1; done`
	started := f.create(t, daemon, script)
	var pid int
	waitFor(t, "the command to start", func() bool {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil
	})
	return pid, started.GetExecutionId()
}

// create starts a script once the daemon connects.
func (f *memohdFixture) create(t *testing.T, daemon *workspaceTestProcess, script string) *workspacev1.Process {
	t.Helper()
	return f.createWhenOnline(t, daemon, &workspacev1.SpawnProcessRequest{WorkspaceId: f.workspaceID, Script: script})
}

// The test starts the daemon concurrently. Only a definite pre-creation
// rejection with no record can mean that the listener is not ready yet.
func (f *memohdFixture) createWhenOnline(t *testing.T, daemon *workspaceTestProcess, req *workspacev1.SpawnProcessRequest) *workspacev1.Process {
	t.Helper()
	before := f.processCount(t)
	var created *workspacev1.Process
	waitFor(t, "daemon connection", func() bool {
		select {
		case <-daemon.done:
			t.Fatalf("memohd exited with status %d\n%s", daemon.cmd.ProcessState.ExitCode(), daemon.stderr)
		default:
		}
		resp, err := f.processes.SpawnProcess(f.asOwner(), req)
		if err == nil {
			created = resp.GetProcess()
			if resp.GetOutcome() != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK || created.GetWorkspaceId() != req.GetWorkspaceId() {
				t.Fatalf("unexpected process start: %v", resp)
			}
			requireExecutionID(t, created.GetExecutionId())
			return true
		}
		rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, workspacepub.CodeWorkspaceOffline)
		detail, ok := rpckit.ExtractErrorDetail(err)
		if !ok || detail.GetRetryable() {
			t.Fatal("offline command must not request automatic retries")
		}
		if after := f.processCount(t); after != before {
			t.Fatalf("offline attempt created a record: %d -> %d", before, after)
		}
		return false
	})
	return created
}

// runToEnd starts a script and polls its stored result.
func (f *memohdFixture) runToEnd(t *testing.T, daemon *workspaceTestProcess, script string) *workspacev1.Process {
	t.Helper()
	created := f.create(t, daemon, script)
	return f.waitForProcess(t, created.GetExecutionId())
}

func requireExecutionID(t *testing.T, raw string) workspacepub.ExecutionID {
	t.Helper()
	id, err := workspacepub.ParseExecutionID(raw)
	if err != nil || id.String() != raw {
		t.Fatal("expected a nonzero execution TypeID")
	}
	return id
}

func (f *memohdFixture) workspaceIDs(t *testing.T) (iampub.TenantID, workspacepub.WorkspaceID) {
	t.Helper()
	tenant, err := iampub.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatalf("fixture tenant: %v", err)
	}
	id, err := workspacepub.ParseWorkspaceID(f.workspaceID)
	if err != nil {
		t.Fatalf("fixture workspace: %v", err)
	}
	return tenant, id
}

func executionCount(ctx context.Context, t *testing.T, client workspacev1connect.ExecutionServiceClient, workspaceID string) int {
	t.Helper()
	total := 0
	token := ""
	for {
		resp, err := client.ListExecutions(ctx, &workspacev1.ListExecutionsRequest{
			WorkspaceId: workspaceID,
			PageSize:    50,
			PageToken:   token,
		})
		page := harness.Must(t, resp, err)
		total += len(page.GetItems())
		token = page.GetNextPageToken()
		if token == "" {
			return total
		}
	}
}

func (f *memohdFixture) processCount(t *testing.T) int {
	t.Helper()
	return executionCount(f.asOwner(), t, f.executions, f.workspaceID)
}

func (f *memohdFixture) ownerProcess(t *testing.T, executionID string) *workspacev1.Process {
	t.Helper()
	response, err := f.processes.GetProcess(f.asOwner(), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	process := harness.Must(t, response, err).GetProcess()
	if process.GetExecutionId() != executionID || process.GetWorkspaceId() != f.workspaceID {
		t.Fatalf("lookup returned a different process: %v", process)
	}
	return process
}

func (f *memohdFixture) waitForProcess(t *testing.T, executionID string) *workspacev1.Process {
	t.Helper()
	var terminal *workspacev1.Process
	waitFor(t, "the process to end", func() bool {
		terminal = f.ownerProcess(t, executionID)
		if terminal.GetOutcome() == nil {
			if terminal.GetAccessRevokedAt() != nil {
				t.Fatal("access revoked before outcome was confirmed", terminal)
			}
			return false
		}
		if terminal.GetOutcome().GetKind() == workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_UNSPECIFIED {
			t.Fatal("process reported an outcome without a kind", terminal)
		}
		return true
	})
	return terminal
}

func requireProcessExit(t *testing.T, process *workspacev1.Process, code int32) {
	t.Helper()
	outcome := process.GetOutcome()
	if outcome.GetKind() != workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_EXITED || outcome.ExitCode == nil || outcome.GetExitCode() != code {
		t.Fatalf("process = %v, want exit code %d", process, code)
	}
}

// stop asks the binary to exit and returns its exit status.
func (p *workspaceTestProcess) stop(t *testing.T) int {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signal workspace binary: %v", err)
	}
	return p.wait(t)
}

func (p *workspaceTestProcess) wait(t *testing.T) int {
	t.Helper()
	select {
	case <-p.done:
		return p.cmd.ProcessState.ExitCode()
	case <-time.After(memohdTimeout):
		t.Fatalf("workspace binary did not exit\n%s", p.stderr)
		return -1
	}
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(memohdTimeout)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMemohdCustomerExecutionTimeout(t *testing.T) {
	f := newMemohdFixture(t)
	d := f.start(t)
	req := &workspacev1.SpawnProcessRequest{WorkspaceId: f.workspaceID, Script: "printf xyz; exec sleep 15", TimeoutNanos: -1}
	_, err := f.processes.SpawnProcess(f.asOwner(), req)
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, workspacepub.CodeInvalidInput)
	if n := f.processCount(t); n != 0 {
		t.Fatalf("invalid start created %d records", n)
	}
	req.TimeoutNanos = int64(500 * time.Millisecond)
	started := f.createWhenOnline(t, d, req)
	got := f.waitForProcess(t, started.GetExecutionId())
	outcome := got.GetOutcome()
	if got.GetCanInput() || outcome.GetKind() != workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_TIMEOUT || outcome.ExitCode != nil || outcome.GetStdoutOffset() != 3 {
		t.Fatalf("timed out: %v", got)
	}
	out := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, started.GetExecutionId(), 0)
	if out.sawGap || !out.eof || string(out.data) != "xyz" {
		t.Fatalf("timeout output = %q (gap=%t eof=%t), want %q", out.data, out.sawGap, out.eof, "xyz")
	}
	f.requireNoSpawnTask(t)
}
