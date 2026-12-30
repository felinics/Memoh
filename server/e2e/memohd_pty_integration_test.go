//go:build linux || darwin

package e2e_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func (f *memohdFixture) startPTY(t *testing.T, script string) *workspacev1.Process {
	t.Helper()
	return f.createWhenOnline(t, f.start(t), &workspacev1.SpawnProcessRequest{
		Tty:          true,
		WorkspaceId:  f.workspaceID,
		Script:       script,
		TimeoutNanos: int64(time.Minute),
	})
}

func TestMemohdInteractiveCommandThroughTheCustomerAPI(t *testing.T) {
	f := newMemohdFixture(t, harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		cfg.IAM.Admission.OpenSignup = true
	}))
	started := f.startPTY(t, `stty -echo; printf 'ready'; IFS= read -r a; IFS= read -r b; printf '<%s><%s> ' "$a" "$b"; stty size; exit 7`)
	id := started.GetExecutionId()
	if !started.GetCanInput() || started.GetOutcome() != nil {
		t.Fatalf("expected active writable terminal, got %+v", started)
	}
	ready := awaitOutputContains(f.asOwner(), t, f.processes, f.workspaceID, id, 0, "ready")
	if ready.sawGap || ready.eof {
		t.Fatalf("unexpected gap or EOF before input: %+v", ready)
	}

	// Repeating the same read offset returns identical retained bytes without consuming state.
	for range 2 {
		if got := f.ownerProcess(t, id); !proto.Equal(got, started) || f.processCount(t) != 1 {
			t.Fatalf("process changed: %v", got)
		}
		again := readOutputSlice(f.asOwner(), t, f.processes, f.workspaceID, id, 0, 64)
		if again.GetByteOffset() != 0 || string(again.GetData()) != "ready" || again.GetEof() {
			t.Fatalf("repeated read changed bytes: %v", again)
		}
	}
	f.requireForeignInteractiveAccessDenied(t, id)

	// No automatic newline is appended: sending "one" alone must keep the first read waiting.
	if outcome := sendPTYInput(f.asOwner(), t, f.processes, f.workspaceID, id, "one"); outcome != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatalf("partial input outcome = %v, want OK", outcome)
	}
	stillWaiting := readOutputSlice(f.asOwner(), t, f.processes, f.workspaceID, id, ready.nextOffset, 64)
	if stillWaiting.GetByteOffset() != ready.nextOffset || len(stillWaiting.GetData()) != 0 || stillWaiting.GetEof() {
		t.Fatalf("unexpected replay or premature output before newline: %v", stillWaiting)
	}

	// Serialize both completed lines in order.
	if outcome := sendPTYInput(f.asOwner(), t, f.processes, f.workspaceID, id, "\n"); outcome != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatalf("first newline outcome = %v, want OK", outcome)
	}
	if outcome := sendPTYInput(f.asOwner(), t, f.processes, f.workspaceID, id, "two\n"); outcome != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatalf("second input outcome = %v, want OK", outcome)
	}

	tail := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, id, ready.nextOffset)
	if tail.sawGap || !tail.eof {
		t.Fatalf("unexpected gap or missing EOF on drain: %+v", tail)
	}
	finished := f.waitForProcess(t, id)
	requireProcessExit(t, finished, 7)
	if finished.GetCanInput() {
		t.Fatal("finished terminal reported can_input=true")
	}
	if got := strings.TrimSpace(normalizePTY(ready.data) + normalizePTY(tail.data)); got != "ready<one><two> 24 80" {
		t.Fatalf("PTY output = %q, want %q", got, "ready<one><two> 24 80")
	}
	// Sending input after exit must not report OK.
	afterExit := sendPTYInput(f.asOwner(), t, f.processes, f.workspaceID, id, "late\n")
	if afterExit != workspacev1.OperationOutcome_OPERATION_OUTCOME_FAILED {
		t.Fatalf("input after exit outcome = %v, want FAILED", afterExit)
	}
	if n := f.processCount(t); n != 1 {
		t.Fatalf("read/write operations started %d processes", n)
	}
}

func TestMemohdConcurrentSendInputSerialized(t *testing.T) {
	f := newMemohdFixture(t)
	started := f.startPTY(t, `stty -echo -opost; printf 'ready'; IFS= read -r a; IFS= read -r b; printf '<%s><%s>' "$a" "$b"`)
	id := started.GetExecutionId()
	ready := awaitOutputContains(f.asOwner(), t, f.processes, f.workspaceID, id, 0, "ready")
	if ready.sawGap || ready.eof {
		t.Fatalf("unexpected ready state: %+v", ready)
	}
	outcomes := make(chan workspacev1.OperationOutcome, 2)
	for _, line := range []string{"alpha\n", "beta\n"} {
		go func() {
			outcomes <- sendPTYInput(f.asOwner(), t, f.processes, f.workspaceID, id, line)
		}()
	}
	for range 2 {
		if got := <-outcomes; got != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
			t.Fatalf("concurrent input outcome = %v, want OK", got)
		}
	}
	tail := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, id, ready.nextOffset)
	if tail.sawGap || !tail.eof {
		t.Fatalf("unexpected tail state: %+v", tail)
	}
	got := string(tail.data)
	if got != "<alpha><beta>" && got != "<beta><alpha>" {
		t.Fatalf("concurrent input interleaved or corrupted: %q", got)
	}
	requireProcessExit(t, f.waitForProcess(t, id), 0)
}

func TestMemohdTerminalReportsOutputGap(t *testing.T) {
	f := newMemohdFixture(t)
	started := f.startPTY(t, `stty raw -echo && dd if=/dev/zero bs=65536 count=24 2>/dev/null && printf END`)
	finished := f.waitForProcess(t, started.GetExecutionId())
	requireProcessExit(t, finished, 0)
	first := readOutputSlice(f.asOwner(), t, f.processes, f.workspaceID, finished.GetExecutionId(), 0, 64)
	if first.GetByteOffset() <= 0 || len(first.GetData()) == 0 || first.GetEof() {
		t.Fatalf("expected explicit gap past 0, got byte_offset=%d len=%d eof=%t", first.GetByteOffset(), len(first.GetData()), first.GetEof())
	}
	rest := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, finished.GetExecutionId(), first.GetByteOffset())
	if rest.sawGap || !rest.eof || !bytes.HasSuffix(rest.data, []byte("END")) {
		t.Fatalf("unexpected tail after gap: gap=%t eof=%t len=%d", rest.sawGap, rest.eof, len(rest.data))
	}
}

func TestMemohdTerminalRechecksMemberAccess(t *testing.T) {
	f := newMemohdFixture(t)
	const name = "terminal-member"
	viewer, member := inviteWorkspaceMember(t, f.app, f.browser, f.tenant, name)
	memberRPC := rpckit.NewClient(viewer.Client, f.app.Public.URL)
	memberProcs := workspacev1connect.NewProcessControlServiceClient(memberRPC)
	asMember := func() context.Context { return harness.BrowserTenantContext(t.Context(), viewer, f.tenant) }

	started := f.startPTY(t, `stty -echo && echo ready && while IFS= read -r line; do printf '<%s> ' "$line"; stty size; done`)
	executionID := started.GetExecutionId()
	checkProcess := func() {
		t.Helper()
		if got := f.ownerProcess(t, executionID); !proto.Equal(got, started) || got.GetOutcome() != nil || !got.GetCanInput() {
			t.Fatalf("member action changed the owner process: %v", got)
		}
	}

	ownerReady := awaitOutputContains(f.asOwner(), t, f.processes, f.workspaceID, executionID, 0, "ready\n")
	if ownerReady.eof || ownerReady.sawGap {
		t.Fatalf("unexpected ready state: %+v", ownerReady)
	}
	memberView, err := memberProcs.GetProcess(asMember(), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	if got := harness.Must(t, memberView, err).GetProcess(); got.GetExecutionId() != executionID || got.GetCanInput() || got.GetOutcome() != nil {
		t.Fatalf("member process view = %v, want can_input=false", got)
	}
	memberReady := awaitOutputContains(asMember(), t, memberProcs, f.workspaceID, executionID, 0, "ready\n")
	if normalizePTY(memberReady.data) != normalizePTY(ownerReady.data) {
		t.Fatalf("member saw divergent output: %q vs %q", memberReady.data, ownerReady.data)
	}
	_, err = memberProcs.SendInput(asMember(), &workspacev1.SendInputRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID, Data: []byte("member\n")})
	harness.AssertCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	checkProcess()

	if outcome := sendPTYInput(f.asOwner(), t, f.processes, f.workspaceID, executionID, "shared\n"); outcome != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatalf("owner input outcome = %v", outcome)
	}
	ownerShared := awaitOutputContains(f.asOwner(), t, f.processes, f.workspaceID, executionID, ownerReady.nextOffset, "<shared> 24 80")
	memberShared := awaitOutputContains(asMember(), t, memberProcs, f.workspaceID, executionID, memberReady.nextOffset, "<shared> 24 80")
	if normalizePTY(ownerShared.data) != normalizePTY(memberShared.data) {
		t.Fatalf("divergent shared output: %q vs %q", ownerShared.data, memberShared.data)
	}

	removed, err := f.browser.RemoveTenantMember(f.asOwner(), &iamv1.RemoveTenantMemberRequest{UserId: member.String()})
	harness.Must(t, removed, err)
	_, err = memberProcs.GetProcess(asMember(), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = memberProcs.ReadOutput(asMember(), &workspacev1.ReadOutputRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID, MaxBytes: 64})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = memberProcs.SendInput(asMember(), &workspacev1.SendInputRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID, Data: []byte("denied\n")})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)
	_, err = memberProcs.KillProcess(asMember(), &workspacev1.KillProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)

	if outcome := sendPTYInput(f.asOwner(), t, f.processes, f.workspaceID, executionID, "revoked\n"); outcome != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatalf("owner input after member removal = %v", outcome)
	}
	ownerRevoked := awaitOutputContains(f.asOwner(), t, f.processes, f.workspaceID, executionID, ownerShared.nextOffset, "<revoked> 24 80")
	checkProcess()

	invitation, err := f.browser.CreateTenantInvitation(f.asOwner(), &iamv1.CreateTenantInvitationRequest{Email: name + "@example.com", Role: string(iampub.RoleMember)})
	accepted, err := viewer.AcceptTenantInvitation(harness.BrowserContext(t.Context(), viewer), &iamv1.AcceptTenantInvitationRequest{
		Token: extractInviteToken(t, harness.Must(t, invitation, err).GetManualInvitePath()),
	})
	harness.Must(t, accepted, err)
	got, err := memberProcs.GetProcess(asMember(), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	if proc := harness.Must(t, got, err).GetProcess(); proc.GetExecutionId() != executionID || proc.GetCanInput() || proc.GetOutcome() != nil {
		t.Fatalf("returning member saw unexpected process: %v", proc)
	}
	memberRevoked := awaitOutputContains(asMember(), t, memberProcs, f.workspaceID, executionID, memberShared.nextOffset, "<revoked> 24 80")
	if normalizePTY(memberRevoked.data) != normalizePTY(ownerRevoked.data) {
		t.Fatalf("returning member missed output: %q vs %q", memberRevoked.data, ownerRevoked.data)
	}

	logout, err := viewer.Logout(harness.BrowserContext(t.Context(), viewer), &iamv1.LogoutRequest{})
	harness.Must(t, logout, err)
	_, err = memberProcs.ReadOutput(asMember(), &workspacev1.ReadOutputRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID, MaxBytes: 64})
	// Logout cleared the browser cookie. The next unary read has no login to verify.
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, authctx.CodeUnauthenticated)
	if outcome := sendPTYInput(f.asOwner(), t, f.processes, f.workspaceID, executionID, "logout\n"); outcome != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK {
		t.Fatalf("owner input after member logout = %v", outcome)
	}
	_ = awaitOutputContains(f.asOwner(), t, f.processes, f.workspaceID, executionID, ownerRevoked.nextOffset, "<logout> 24 80")
	checkProcess()

	if n := f.processCount(t); n != 1 {
		t.Fatalf("expected one original process, got %d", n)
	}
	kill, err := f.processes.KillProcess(f.asOwner(), &workspacev1.KillProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: executionID})
	harness.Must(t, kill, err)
	ended := f.waitForProcess(t, executionID)
	if ended.GetCanInput() || ended.GetOutcome().GetKind() != workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_KILLED {
		t.Fatalf("owner could not stop original process: %v", ended)
	}
}

func (f *memohdFixture) requireForeignInteractiveAccessDenied(t *testing.T, id string) {
	t.Helper()
	browser := f.app.NewBrowser(t)
	tenant := registerPasswordUser(t, browser, "other-pty@example.com", selfHostInitialPassword, "Other Owner", "").GetActiveTenantId()
	rpc := rpckit.NewClient(browser.Client, f.app.Public.URL)
	processes := workspacev1connect.NewProcessControlServiceClient(rpc)
	// A session cannot select another user's tenant header.
	_, err := processes.GetProcess(harness.BrowserTenantContext(t.Context(), browser, f.tenant), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: id})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeTenantRequired)

	// In its own tenant, the other tenant's execution is indistinguishable from missing.
	ctx := harness.BrowserTenantContext(t.Context(), browser, tenant)
	_, err = processes.GetProcess(ctx, &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: id})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	_, err = processes.ReadOutput(ctx, &workspacev1.ReadOutputRequest{WorkspaceId: f.workspaceID, ExecutionId: id, MaxBytes: 64})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	_, err = processes.SendInput(ctx, &workspacev1.SendInputRequest{WorkspaceId: f.workspaceID, ExecutionId: id, Data: []byte("wrong\n")})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	_, err = processes.KillProcess(ctx, &workspacev1.KillProcessRequest{WorkspaceId: f.workspaceID, ExecutionId: id})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
}
