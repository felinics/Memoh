package integration_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	wsjobs "github.com/felinics/memoh/v2/server/domains/workspace/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
)

type retryPublisher struct {
	wsjobs.NotificationPublisher
	first  sync.Once
	failed chan error
	resume chan struct{}
	stop   <-chan struct{}
}

// Redis marks a terminal lost before the publisher accesses the outbox.
// Hold the first result until the test has restored the outbox.
func (p *retryPublisher) PublishAndAck(ctx context.Context, n process.TerminalNotification) error {
	err := p.NotificationPublisher.PublishAndAck(ctx, n)
	p.first.Do(func() {
		p.failed <- err
		select {
		case <-p.resume:
		case <-p.stop:
		}
	})
	return err
}

func TestTerminalWatchdogLossSingleNotificationAndLateCorrection(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	exec := p.launchExecution(t, p.tenantID, p.ID, domain.NewExecutionID())
	p.events.Err = errors.New("temporary publish error")

	forceTerminalDue(t, p.redis, p.tenantID, p.ID, exec.ID)
	wdCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	publisher := &retryPublisher{
		NotificationPublisher: p.svc.processService,
		failed:                make(chan error, 1), resume: make(chan struct{}), stop: wdCtx.Done(),
	}
	go func() {
		done <- wsjobs.RunWatchdog(wdCtx, p.termAdapter, publisher, nil, 20*time.Millisecond)
	}()
	select {
	case err := <-publisher.failed:
		if !errors.Is(err, p.events.Err) {
			t.Fatalf("expected first notification to fail at the outbox: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("watchdog did not attempt to publish the lost execution")
	}
	linkRequireEventually(t, "watchdog marks execution lost", func() bool {
		rec := p.terminalRecord(t, exec.ID)
		return rec.State == terminals.StateLost && rec.NotifyEventID != uuid.Nil() && !rec.NotifyAcked
	})
	eventID := p.terminalRecord(t, exec.ID).NotifyEventID
	if !p.terminalRecord(t, exec.ID).RetainUntil.IsZero() && p.terminalRecord(t, exec.ID).Result.LostAt.IsZero() {
		t.Fatal("lost execution missing LostAt")
	}
	retainBefore := p.terminalRecord(t, exec.ID).RetainUntil
	if len(p.events.Events) != 0 {
		t.Fatalf("expected 0 published events while outbox fails, got %d", len(p.events.Events))
	}

	p.events.Err = nil
	forcePendingReady(t, p.redis, p.tenantID, p.ID, exec.ID)
	close(publisher.resume)
	linkRequireEventually(t, "watchdog retries and acks stable notification", func() bool {
		return p.terminalRecord(t, exec.ID).NotifyAcked
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("RunWatchdog: %v", err)
	}
	if len(p.events.Events) != 1 || p.events.Events[0].ID != eventID {
		t.Fatalf("events = %+v, want single event %s", p.events.Events, eventID)
	}

	// Late confirmed final event corrects the retained loss without extending retention or publishing again.
	exitCode := int32(7)
	outLen := int64(42)
	corrected, err := p.svc.RecordExit(ctx, process.RecordExitInput{
		TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID,
		ExecutionID: exec.ID, BootSequence: exec.BootSequence, EventID: "late-final-1",
		Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: &exitCode, StdoutOffset: &outLen},
	})
	if err != nil {
		t.Fatalf("late RecordExit: %v", err)
	}
	if corrected.Result == nil || corrected.Result.Result != domain.ResultExit || corrected.Result.ExitCode == nil || *corrected.Result.ExitCode != 7 {
		t.Fatalf("expected corrected exit 7, got %+v", corrected.Result)
	}
	after := p.terminalRecord(t, exec.ID)
	if !after.RetainUntil.Equal(retainBefore) {
		t.Fatalf("retention extended from %s to %s", retainBefore, after.RetainUntil)
	}
	if len(p.events.Events) != 1 {
		t.Fatalf("late correction emitted extra notifications: %d", len(p.events.Events))
	}
}

func TestTerminalSameBootCrossNodeReconnectRenewsLeaseAndBlocksOldEpoch(t *testing.T) {
	t.Parallel()
	firstRedis, secondRedis := linkRedisClients(t)
	srv := newLinkServerWithRevocations(t, firstRedis, nil)
	routesA := srv.redisRoutes(firstRedis, time.Second)
	routesB := srv.redisRoutes(secondRedis, time.Second)
	srv.StartRoutedHolder(t, routesA)

	peer1 := openLinkPeer(t, srv, srv.linkWorkspace)
	peer1.capabilities = []string{"pty", "exec_v1", "files_v3", "cli_v3"}
	peer1.handshake(t, srv.WorkspaceID, "same-boot-inst")
	w1 := peer1.next(t).GetWelcome()
	peer1.welcome = w1
	peer1.hello(t, w1.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)

	exec := linkLaunchExecution(t, srv, srv.WorkspaceID)
	before := srv.Terminals
	rec1, found, err := before.Get(t.Context(), srv.TenantID, srv.WorkspaceID, exec.ID)
	if err != nil || !found || (rec1.State != terminals.StateDispatched && rec1.State != terminals.StateRunning) {
		t.Fatalf("expected dispatched or running record on holder A: found=%t state=%s err=%v", found, rec1.State, err)
	}

	// Simulate reconnect on a second holder sharing PG + Redis with the same instance boot.
	if err = peer1.stream.Close(); err != nil {
		t.Fatalf("close first peer: %v", err)
	}
	srv.StartRoutedHolder(t, routesB)
	peer2 := openLinkPeer(t, srv, srv.linkWorkspace)
	peer2.manual = true
	peer2.capabilities = []string{"pty", "exec_v1", "files_v3", "cli_v3"}
	peer2.handshake(t, srv.WorkspaceID, "same-boot-inst")
	w2 := peer2.next(t).GetWelcome()
	peer2.welcome = w2
	if w2.GetStartSequence() != w1.GetStartSequence() || w2.GetEpoch() <= w1.GetEpoch() {
		t.Fatalf("same-boot reconnect got boot=%d epoch=%d, want boot=%d epoch>%d",
			w2.GetStartSequence(), w2.GetEpoch(), w1.GetStartSequence(), w1.GetEpoch())
	}
	unknown := domain.NewExecutionID()
	peer2.hello(t, w2.GetStartSequence(), exec.ID.String(), unknown.String())
	peer2.barrier(t, exec.ID.String())

	linkRequireEventually(t, "same-boot Hello renews live execution", func() bool {
		rec, ok, getErr := srv.Terminals.Get(t.Context(), srv.TenantID, srv.WorkspaceID, exec.ID)
		return getErr == nil && ok && rec.State == terminals.StateRunning && rec.StartConfirmed && rec.LastEpoch == w2.GetEpoch()
	})
	if _, ok, getErr := srv.Terminals.Get(t.Context(), srv.TenantID, srv.WorkspaceID, unknown); getErr != nil || ok {
		t.Fatalf("unknown live ID created a record: ok=%t err=%v", ok, getErr)
	}

	// Old epoch cannot renew after the newer connection epoch was recorded.
	renewRes, err := srv.Terminals.Renew(t.Context(), terminals.RenewRequest{
		TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, CredentialID: srv.CredentialID,
		BootSequence: w1.GetStartSequence(), ConnectionEpoch: w1.GetEpoch(), LiveIDs: []domain.ExecutionID{exec.ID},
	})
	if err != nil || len(renewRes.Renewed) != 0 || len(renewRes.Missed) != 1 {
		t.Fatalf("old epoch renew = (%+v, %v), want missed", renewRes, err)
	}

	// ReadOutput with explicit gap works on the reconnected same-boot connection.
	key := spi.ProcessKey{WorkspaceID: srv.WorkspaceID, ExecutionID: exec.ID}
	done := make(chan struct{})
	var out public.Output
	var readErr error
	go func() {
		defer close(done)
		out, readErr = srv.API.ReadOutput(srv.Member(t.Context()), key, 0, 128)
	}()
	cmd := peer2.next(t).GetCommand()
	if cmd.GetReadOutput() == nil || cmd.GetReadOutput().GetOffset() != 0 {
		t.Fatalf("expected ReadOutput command, got %+v", cmd)
	}
	peer2.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: &linkv1.CommandReply{
		CommandId: cmd.GetId(),
		Result: &linkv1.CommandReply_Range{Range: &linkv1.OutputRange{
			Data: []byte("tail"), Offset: 10, Eof: true,
			Segments: []*linkv1.OutputSegment{{Stream: linkv1.OutputStream_OUTPUT_STREAM_TERMINAL, Length: 4}},
		}},
	}}})
	<-done
	if readErr != nil || string(out.Data) != "tail" || out.Offset != 10 || out.Lost != 10 || !out.EOF {
		t.Fatalf("ReadOutput gap = (%+v, %v)", out, readErr)
	}

	// Stop is single-shot and revokes tool access immediately.
	stopDone := make(chan struct{})
	var stopErr error
	go func() {
		defer close(stopDone)
		_, stopErr = srv.API.RequestKill(srv.Member(t.Context()), key)
	}()
	killCmd := peer2.next(t).GetCommand()
	if killCmd.GetKill() == nil || killCmd.GetExecutionId() != exec.ID.String() {
		t.Fatalf("expected Kill command, got %+v", killCmd)
	}
	peer2.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: &linkv1.CommandReply{
		CommandId: killCmd.GetId(), Result: &linkv1.CommandReply_Status{Status: linkv1.ReplyStatus_REPLY_STATUS_OK},
	}}})
	<-stopDone
	if stopErr != nil {
		t.Fatalf("RequestKill: %v", stopErr)
	}
	if rec, ok, err := srv.Terminals.Get(t.Context(), srv.TenantID, srv.WorkspaceID, exec.ID); err != nil || !ok || !rec.ToolRevoked {
		t.Fatalf("expected ToolRevoked after Stop: ok=%t revoked=%t err=%v", ok, rec.ToolRevoked, err)
	}
}

func TestTerminalReapPreservesDedupAndRejectsUnclaimedStop(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	id := domain.NewExecutionID()
	exec := domain.Execution{
		ID: id, TenantID: p.tenantID, WorkspaceID: p.ID,
		Initiator: uuid.NewV7(), InitiatorType: "customer", DisplayName: "job",
		CredentialID: p.credentialID, BootSequence: p.daemon.bootSequence,
		CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
	}
	if _, err := p.terminals.Register(ctx, terminals.RegisterRequest{
		Execution: exec, ConnectionEpoch: p.daemon.epoch, AccessRevision: 0,
		ExpiresAt: time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	stopRes, err := p.terminals.Stop(ctx, terminals.StopRequest{
		TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id, StopID: "stop-before-claim",
	})
	if err != nil || stopRes.Outcome != terminals.StopCanceled || stopRes.ShouldSend || stopRes.Notification == nil {
		t.Fatalf("unclaimed Stop = (%+v, %v), want canceled without send", stopRes, err)
	}
	if _, claimErr := p.terminals.Claim(ctx, terminals.ClaimRequest{
		TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id,
		CredentialID: p.credentialID, BootSequence: p.daemon.bootSequence, ConnectionEpoch: p.daemon.epoch,
	}); !errors.Is(claimErr, terminals.ErrTerminal) {
		t.Fatalf("Claim after cancel err = %v, want ErrTerminal", claimErr)
	}
	forceTerminalReapDue(t, p.redis, p.tenantID, p.ID, id)
	sweepRes, err := p.terminals.Sweep(ctx, terminals.Bucket(p.tenantID, p.ID), 16)
	if err != nil || sweepRes.Reaped < 1 {
		t.Fatalf("Sweep reap = (%+v, %v)", sweepRes, err)
	}
	// Deduplication prevents reusing the same ID even after recent list reaping.
	if _, err = p.terminals.Register(ctx, terminals.RegisterRequest{
		Execution: exec, ConnectionEpoch: p.daemon.epoch, AccessRevision: 0,
		ExpiresAt: time.Now().Add(time.Minute),
	}); !errors.Is(err, terminals.ErrCollision) {
		t.Fatalf("Register reused ID after reap err = %v, want ErrCollision", err)
	}
	proofHash := sha256.Sum256([]byte("terminal-proof-secret"))
	entry := process.ToolIndexEntry{TenantID: p.tenantID, WorkspaceID: p.ID, ExecutionID: id}
	if err = p.toolIndex.Put(ctx, proofHash, entry, time.Minute); err != nil {
		t.Fatalf("toolIndex Put: %v", err)
	}
	got, found, err := p.toolIndex.Lookup(ctx, proofHash)
	if err != nil || !found || got != entry {
		t.Fatalf("toolIndex Lookup = (%+v, %t, %v), want %+v", got, found, err, entry)
	}
	if err := p.toolIndex.Delete(ctx, proofHash); err != nil {
		t.Fatalf("toolIndex Delete: %v", err)
	}
	if _, found, err := p.toolIndex.Lookup(ctx, proofHash); err != nil || found {
		t.Fatalf("deleted tool index still present: found=%t err=%v", found, err)
	}
}
