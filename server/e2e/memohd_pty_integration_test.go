//go:build linux || darwin

package e2e_test

import (
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestMemohdInteractiveCommandThroughTheCustomerAPI(t *testing.T) {
	f := newMemohdFixture(t, harness.WithConfigMutator(func(cfg *bootstrap.APIConfig) {
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		cfg.IAM.Admission.OpenSignup = true
	}))
	d := f.start(t)
	req := &workspacev1.SpawnProcessRequest{WorkspaceId: f.workspaceID, Mode: &workspacev1.SpawnProcessRequest_PtySize{PtySize: &workspacev1.TerminalSize{Rows: 24, Cols: 80}}, Argv: []string{"sh", "-c", `stty -echo; printf 'ready'; read -r a; read -r b; printf '<%s><%s> ' "$a" "$b"; stty size; exit 7`}}
	started := f.createWhenOnline(t, d, req)
	id := started.GetRef()
	if got := started.GetPtySize(); got.GetRows() != 24 || got.GetCols() != 80 {
		t.Fatalf("initial PTY size: %v", got)
	}
	// A later observation must preserve the originally selected mode and size.
	req.GetPtySize().Rows = 52
	req.Argv = []string{"false"}
	for range 2 {
		observed, observeErr := f.processes.GetProcess(f.asOwner(), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ProcessRef: id})
		if got := harness.Must(t, observed, observeErr).GetProcess(); got.GetPtySize().GetRows() != 24 || got.GetRef() != id || f.processCount(t) != 1 {
			t.Fatalf("process changed: %v", got)
		}
		req.Mode = nil
	}
	f.requireForeignInteractiveAccessDenied(t, id)
	var output strings.Builder
	var seq uint64
	read := func() *workspacev1.ReadPtyViewerResponse {
		res, err := f.processes.ReadPtyViewer(f.asOwner(), &workspacev1.ReadPtyViewerRequest{WorkspaceId: f.workspaceID, ProcessRef: id, AfterSeq: seq})
		frame := harness.Must(t, res, err)
		if frame.GetSnapshotRequired() {
			t.Fatal("unexpected viewer gap")
		}
		if frame.GetSeq() != 0 {
			if frame.GetSeq() != seq+1 {
				t.Fatalf("out of order: %d after %d", frame.GetSeq(), seq)
			}
			seq = frame.GetSeq()
			output.Write(frame.GetOutput())
		}
		return frame
	}
	if size := read().GetSize(); size.GetRows() != 24 || size.GetCols() != 80 {
		t.Fatalf("initial size %v", size)
	}
	waitFor(t, "process to disable echo", func() bool { read(); return strings.Contains(output.String(), "ready") })
	update := func(viewer string, change int64, size *workspacev1.TerminalSize) {
		_, err := f.processes.UpdatePtyViewer(f.asOwner(), &workspacev1.UpdatePtyViewerRequest{WorkspaceId: f.workspaceID, ProcessRef: id, ViewerId: viewer, Session: 1, Seq: change, Size: size, Detach: size == nil})
		if err != nil {
			t.Fatal(err)
		}
	}
	large, small := uuid.NewV7().String(), uuid.NewV7().String()
	update(large, 1, &workspacev1.TerminalSize{Rows: 33, Cols: 99})
	update(small, 1, &workspacev1.TerminalSize{Rows: 19, Cols: 70})
	update(small, 2, nil)
	for _, rows := range []int32{33, 19, 33} {
		if got := read().GetSize().GetRows(); got != rows {
			t.Fatalf("got %d rows, want %d", got, rows)
		}
	}
	_, cursorErr := f.processes.ReadPtyViewer(f.asOwner(), &workspacev1.ReadPtyViewerRequest{WorkspaceId: f.workspaceID, ProcessRef: id, AfterSeq: seq + 999})
	rpckittest.RequireCode(t, cursorErr, connect.CodeInvalidArgument, workspacepub.CodeInvalidInput)
	write := func(data string) {
		res, err := f.processes.SendInput(f.asOwner(), &workspacev1.SendInputRequest{WorkspaceId: f.workspaceID, ProcessRef: id, Data: []byte(data + "\n")})
		if got := harness.Must(t, res, err).GetOutcome(); got != workspacev1.InputOutcome_INPUT_OUTCOME_OK {
			t.Fatalf("write outcome %v", got)
		}
	}
	write("one")
	write("two")
	waitFor(t, "interactive exit", func() bool {
		record, err := f.processes.GetProcess(f.asOwner(), &workspacev1.GetProcessRequest{WorkspaceId: f.workspaceID, ProcessRef: id})
		trm := harness.Must(t, record, err).GetProcess()
		if trm.Result == nil {
			return false
		}
		if trm.GetResult() != workspacev1.ProcessResult_PROCESS_RESULT_EXIT || trm.GetExitCode() != 7 || trm.GetPtySize().GetRows() != 24 {
			t.Fatalf("result: %v", trm)
		}
		return true
	})
	waitFor(t, "PTY output tail", func() bool { return read().GetEof() })
	if got := strings.TrimSpace(output.String()); got != "ready<one><two> 33 99" {
		t.Fatalf("PTY output: %q", got)
	}
	if n := f.processCount(t); n != 1 {
		t.Fatalf("viewer operations started %d processes", n)
	}
}

func (f *memohdFixture) requireForeignInteractiveAccessDenied(t *testing.T, id string) {
	t.Helper()
	browser := f.app.NewBrowser(t)
	tenant := registerPasswordUser(t, browser, "other-pty@example.com", selfHostInitialPassword, "Other Owner", "").GetActiveTenantId()
	client := workspacev1connect.NewProcessServiceClient(rpckit.NewClient(browser.Client, f.app.Public.URL))
	ctx := harness.BrowserTenantContext(t.Context(), browser, tenant)
	_, err := client.ReadPtyViewer(ctx, &workspacev1.ReadPtyViewerRequest{WorkspaceId: f.workspaceID, ProcessRef: id})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	_, err = client.UpdatePtyViewer(ctx, &workspacev1.UpdatePtyViewerRequest{WorkspaceId: f.workspaceID, ProcessRef: id, ViewerId: uuid.NewV7().String(), Session: 1, Seq: 1, Detach: true})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
	_, err = client.SendInput(ctx, &workspacev1.SendInputRequest{WorkspaceId: f.workspaceID, ProcessRef: id, Data: []byte("wrong\n")})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, workspacepub.CodeNotFound)
}
