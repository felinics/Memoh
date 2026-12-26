//go:build linux || darwin

package e2e_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http/httptest"
	"net/url"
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
	// Registers the driver that reads the daemon's local records.
	_ "modernc.org/sqlite"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

const (
	memohdTimeout = 30 * time.Second
	// memohdExitNoPerm is the exit status for a refused credential.
	memohdExitNoPerm = 77
	// memohdExitConfig is the exit status for a state directory in use.
	memohdExitConfig = 78
)

// memohdFixture is a server with one Workspace and its credential.
type memohdFixture struct {
	browser     harness.Browser
	app         *harness.OSSApp
	pg          *pgx.Conn
	owner       workspacev1connect.WorkspaceServiceClient
	processes   workspacev1connect.ProcessServiceClient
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

func TestMemohdRunsACommandForTheServer(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)

	terminal := f.runToEnd(t, daemon, "echo", "hi")
	if terminal.GetResult() != workspacev1.ProcessResult_PROCESS_RESULT_EXIT || terminal.ExitCode == nil || terminal.GetExitCode() != 0 {
		t.Fatalf("terminal = %+v, want exit code 0", terminal)
	}
	if terminal.StdoutOffset == nil || terminal.GetStdoutOffset() != 3 || terminal.StderrOffset == nil || terminal.GetStderrOffset() != 0 {
		t.Fatalf("final offsets = %v/%v, want 3/0", terminal.StdoutOffset, terminal.StderrOffset)
	}
	output, err := f.processes.ReadOutput(f.asOwner(), &workspacev1.ReadOutputRequest{
		WorkspaceId: f.workspaceID, ProcessRef: terminal.GetRef(), Channel: workspacev1.OutputChannel_OUTPUT_CHANNEL_STDOUT, MaxBytes: 1024,
	})
	if got := harness.Must(t, output, err); string(got.GetData()) != "hi\n" || got.GetNextByteOffset() != 3 {
		t.Fatalf("output = %q up to %d, want %q up to 3", got.GetData(), got.GetNextByteOffset(), "hi\n")
	}

	var results int
	if err := f.pg.QueryRow(t.Context(), `SELECT count(*) FROM ws_terminals WHERE result IS NOT NULL`).Scan(&results); err != nil || results != 1 {
		t.Fatalf("stored results = (%d, %v), want 1", results, err)
	}
	waitFor(t, "the acknowledged event to be deleted", func() bool { return f.pendingEvents(t) == 0 })

	f.requireNoSpawnTask(t)

	if code := daemon.stop(t); code != 0 {
		t.Fatalf("exit status after SIGTERM = %d, want 0\n%s", code, daemon.stderr)
	}
	if strings.Contains(daemon.stderr.String(), f.credential.GetToken()) {
		t.Fatal("memohd logged its credential")
	}
}

func TestMemohdReadOutputReturnsRetainedBytesBeforeReportingLoss(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.startAt(t, f.app.Public.URL, "--max-output-bytes=4")
	process := f.runToEnd(t, daemon, "sh", "-c", "printf abcdef; exit 17")
	if !process.GetOutputMayBeIncomplete() || process.GetStdoutOffset() != 4 || process.GetExitCode() != 17 {
		t.Fatalf("unexpected limited output: %v", process)
	}
	req := &workspacev1.ReadOutputRequest{WorkspaceId: f.workspaceID, ProcessRef: process.GetRef(), Channel: workspacev1.OutputChannel_OUTPUT_CHANNEL_STDOUT, ByteOffset: 2, MaxBytes: 8}
	out, err := f.processes.ReadOutput(f.asOwner(), req)
	if err != nil || string(out.GetData()) != "cd" || out.GetNextByteOffset() != 4 || out.GetEof() {
		t.Fatalf("retained tail: %v, %v", out, err)
	}
	req.ByteOffset = out.GetNextByteOffset()
	_, err = f.processes.ReadOutput(f.asOwner(), req)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, workspacepub.CodeOutputLost)
}

func TestMemohdRestartsWithTheSameState(t *testing.T) {
	f := newMemohdFixture(t)
	first := f.start(t)
	f.runToEnd(t, first, "echo", "hi")
	if code := first.stop(t); code != 0 {
		t.Fatalf("exit status = %d, want 0\n%s", code, first.stderr)
	}
	second := f.start(t)
	terminal := f.runToEnd(t, second, "/bin/sh", "-c", "exit 3")
	if terminal.GetExitCode() != 3 {
		t.Fatalf("terminal = %+v, want exit code 3", terminal)
	}
}

func TestMemohdKillsACommandOnRequest(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)
	pid, ref := f.startLoop(t, daemon)

	killed, err := f.processes.KillProcess(f.asOwner(), &workspacev1.KillProcessRequest{WorkspaceId: f.workspaceID, ProcessRef: ref})
	if !harness.Must(t, killed, err).GetProcess().GetKillRequested() {
		t.Fatalf("terminal = %+v, want a stored kill request", killed.GetProcess())
	}
	waitFor(t, "the command to end", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
	terminal := f.waitForProcess(t, ref)
	if terminal.GetResult() != workspacev1.ProcessResult_PROCESS_RESULT_KILL || terminal.StdoutOffset == nil {
		t.Fatalf("terminal = %+v, want the result kill with final offsets", terminal)
	}
}

func TestMemohdStopsWhenItsCredentialIsRevoked(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)
	pid, _ := f.startLoop(t, daemon)

	revoked, err := f.owner.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: f.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)
	if code := daemon.wait(t); code != memohdExitNoPerm || !strings.Contains(daemon.stderr.String(), "revoked") {
		t.Fatalf("exit status after revocation = %d, want %d and the reason\n%s", code, memohdExitNoPerm, daemon.stderr)
	}
	waitFor(t, "the command to end", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
}

func TestMemohdOnlyRecoversForItsOwnRevokedCredential(t *testing.T) {
	f := newMemohdFixture(t)
	created, err := f.owner.CreateWorkspace(f.asOwner(), &workspacev1.CreateWorkspaceRequest{Ownership: workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT, Name: "other"})
	otherID := harness.Must(t, created, err).GetWorkspace().GetId()
	issued, err := f.owner.IssueWorkspaceCredential(f.asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: otherID})
	other := *f
	other.credential = harness.Must(t, issued, err)
	revoked, err := f.owner.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: other.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)

	// After rotation even the same Workspace's old token must not let a
	// revocation terminate a command started with the new token.
	previous := *f
	before := previous.start(t)
	previous.runToEnd(t, before, "echo", "hi")
	waitFor(t, "the first result to be acknowledged", func() bool { return previous.pendingEvents(t) == 0 })
	if code := before.stop(t); code != 0 {
		t.Fatalf("stop before rotation: status %d", code)
	}
	revoked, err = f.owner.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: previous.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)
	issued, err = f.owner.IssueWorkspaceCredential(f.asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: f.workspaceID})
	f.credential = harness.Must(t, issued, err)

	first := f.start(t)
	pid, _ := f.startLoop(t, first)
	// The command outlives the daemon. Stop it even if a later assertion fails.
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	ended := false
	defer func() {
		if !ended {
			_ = process.Kill()
		}
		_ = process.Release()
	}()
	if code := first.stop(t); code != 0 {
		t.Fatalf("stop memohd: status %d", code)
	}

	// Only the token changes. The Workspace setting and directory still match.
	for name, stale := range map[string]*memohdFixture{"other Workspace": &other, "before rotation": &previous} {
		if code := stale.start(t).wait(t); code != memohdExitNoPerm {
			t.Fatalf("%s: revoked credential status %d", name, code)
		}
		if probeErr := syscall.Kill(pid, 0); probeErr != nil || f.pendingEvents(t) != 0 {
			t.Fatalf("%s: revocation affected the previous command: %v", name, probeErr)
		}
	}

	revoked, err = f.owner.RevokeWorkspaceCredential(f.asOwner(), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: f.credential.GetCredential().GetId()})
	harness.Must(t, revoked, err)
	// The same server on another port reports the very same revocation.
	// Only the origin verified before the command started may trigger recovery.
	otherOrigin := httptest.NewServer(f.app.Public.Config.Handler)
	t.Cleanup(otherOrigin.Close)
	refused := f.startAt(t, otherOrigin.URL)
	if code := refused.wait(t); code != memohdExitNoPerm || !strings.Contains(refused.stderr.String(), "revoked") {
		t.Fatalf("another origin: status %d, want a revocation\n%s", code, refused.stderr)
	}
	if probeErr := syscall.Kill(pid, 0); probeErr != nil || f.pendingEvents(t) != 0 {
		t.Fatalf("another origin's revocation affected the previous command: %v", probeErr)
	}
	if code := f.start(t).wait(t); code != memohdExitNoPerm {
		t.Fatalf("the original revoked credential: status %d", code)
	}
	waitFor(t, "the previous command to end", func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) })
	ended = true
}

func TestMemohdRefusesAStateDirectoryInUse(t *testing.T) {
	f := newMemohdFixture(t)
	first := f.start(t)
	f.runToEnd(t, first, "echo", "hi")
	second := f.start(t)
	if code := second.wait(t); code != memohdExitConfig || !strings.Contains(second.stderr.String(), "in use") {
		t.Fatalf("second daemon: exit status %d, want %d and the reason\n%s", code, memohdExitConfig, second.stderr)
	}
	f.runToEnd(t, first, "echo", "hi")
}

func TestMemohdDoesNotPassItsCredentialToCommands(t *testing.T) {
	f := newMemohdFixture(t)
	daemon := f.start(t)
	terminal := f.runToEnd(t, daemon, "/usr/bin/env")
	output, err := f.processes.ReadOutput(f.asOwner(), &workspacev1.ReadOutputRequest{
		WorkspaceId: f.workspaceID, ProcessRef: terminal.GetRef(), Channel: workspacev1.OutputChannel_OUTPUT_CHANNEL_STDOUT, MaxBytes: 64 << 10,
	})
	if got := string(harness.Must(t, output, err).GetData()); !strings.Contains(got, "HOME=") || strings.Contains(got, f.credential.GetToken()) {
		t.Fatal("the command's environment is empty or contains the credential")
	}
}

func newMemohdFixture(t *testing.T, options ...harness.OSSAppOption) *memohdFixture {
	t.Helper()
	defaults := make([]harness.OSSAppOption, 0, 3+len(options))
	defaults = append(defaults, harness.WithNoviceOSSDefaults(), harness.WithPlainHTTP(), harness.WithWorker())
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
	f := &memohdFixture{
		app:       app,
		pg:        app.Stack.DB.OpenSuperuser(t),
		tenant:    tenant,
		browser:   browser,
		actorID:   user.UUID(),
		processes: workspacev1connect.NewProcessServiceClient(rpckit.NewClient(browser.Client, app.Public.URL)),
		owner:     workspacev1connect.NewWorkspaceServiceClient(rpckit.NewClient(browser.Client, app.Public.URL)),
		asOwner:   func() context.Context { return harness.BrowserTenantContext(t.Context(), browser, tenant) },
		bin:       buildWorkspaceBinary(t, "./daemon/memohd"), stateDir: t.TempDir(),
	}
	created, err := f.owner.CreateWorkspace(f.asOwner(), &workspacev1.CreateWorkspaceRequest{Ownership: workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT, Name: "laptop"})
	f.workspaceID = harness.Must(t, created, err).GetWorkspace().GetId()
	issued, err := f.owner.IssueWorkspaceCredential(f.asOwner(), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: f.workspaceID})
	f.credential = harness.Must(t, issued, err)
	return f
}

func (f *memohdFixture) requireNoSpawnTask(t *testing.T) {
	t.Helper()
	var queued int
	if err := f.pg.QueryRow(t.Context(), `SELECT count(*) FROM river_job WHERE kind='workspace.terminal.spawn'`).Scan(&queued); err != nil || queued != 0 {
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
	cmd := exec.CommandContext(t.Context(), f.bin) //nolint:gosec // G204: the test runs the binary it built.
	cmd.Args = append(cmd.Args, options...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "MEMOHD_TOKEN=" + f.credential.GetToken(),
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

// startLoop runs a command that does not end by itself and returns its PID.
func (f *memohdFixture) startLoop(t *testing.T, daemon *workspaceTestProcess) (int, string) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	started := f.create(t, daemon, "/bin/sh", "-c", `echo $$ > "$0.tmp"; /bin/mv "$0.tmp" "$0"; while :; do /bin/sleep 0.1; done`, pidFile)
	var pid int
	waitFor(t, "the command to start", func() bool {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil
	})
	return pid, started.GetRef()
}

// create creates a terminal, waiting for the daemon to connect.
func (f *memohdFixture) create(t *testing.T, daemon *workspaceTestProcess, argv ...string) *workspacev1.Process {
	t.Helper()
	return f.createWhenOnline(t, daemon, &workspacev1.SpawnProcessRequest{WorkspaceId: f.workspaceID, Argv: argv})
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
			if resp.GetOutcomeUnknown() || created.GetRef() == "" {
				t.Fatalf("unexpected process start: %v", resp)
			}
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

// runToEnd creates a terminal, then polls the stored record for its result.
func (f *memohdFixture) runToEnd(t *testing.T, daemon *workspaceTestProcess, argv ...string) *workspacev1.Process {
	t.Helper()
	created := f.create(t, daemon, argv...)
	return f.waitForProcess(t, created.GetRef())
}

func (f *memohdFixture) processCount(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.pg.QueryRow(t.Context(), `SELECT count(*) FROM ws_terminals`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *memohdFixture) waitForProcess(t *testing.T, ref string) *workspacev1.Process {
	t.Helper()
	var terminal *workspacev1.Process
	waitFor(t, "the terminal to end", func() bool {
		response, err := f.processes.GetProcess(f.asOwner(), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ProcessRef: ref})
		terminal = harness.Must(t, response, err).GetProcess()
		return terminal.Result != nil
	})
	return terminal
}

func (f *memohdFixture) pendingEvents(t *testing.T) int {
	t.Helper()
	path := url.URL{Scheme: "file", Path: filepath.Join(f.stateDir, "memohd.db"), RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", path.String())
	if err != nil {
		t.Fatalf("open the daemon's records: %v", err)
	}
	defer func() { _ = db.Close() }()
	var terminals, events int
	if err := db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM terminals), (SELECT count(*) FROM events)`).Scan(&terminals, &events); err != nil {
		t.Fatalf("read the daemon's records: %v", err)
	}
	if terminals == 0 {
		t.Fatal("the daemon has no record of the terminal")
	}
	return events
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
	req := &workspacev1.SpawnProcessRequest{WorkspaceId: f.workspaceID, Argv: []string{"sh", "-c", "printf xyz; exec sleep 15"}, TimeoutNanos: -1}
	_, err := f.processes.SpawnProcess(f.asOwner(), req)
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, workspacepub.CodeInvalidInput)
	if n := f.processCount(t); n != 0 {
		t.Fatalf("invalid start created %d records", n)
	}
	req.TimeoutNanos = int64(500 * time.Millisecond)
	started := f.createWhenOnline(t, d, req)
	var got *workspacev1.Process
	waitFor(t, "timeout event", func() bool {
		resp, readErr := f.processes.GetProcess(f.asOwner(), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ProcessRef: started.GetRef()})
		got = harness.Must(t, resp, readErr).GetProcess()
		return got.Result != nil
	})
	if got.GetResult() != workspacev1.ProcessResult_PROCESS_RESULT_TIMEOUT || got.ExitCode != nil || got.GetStdoutOffset() != 3 || got.GetKillRequested() {
		t.Fatalf("timed out: %v", got)
	}
	waitFor(t, "timeout acknowledgement", func() bool { return f.pendingEvents(t) == 0 })
	f.requireNoSpawnTask(t)
}
