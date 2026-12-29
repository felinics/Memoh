package jobs

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

const testExecutionID = "exec_01jzj5f4esed2rrhxjb06pnpfm"

type recordingTxEnqueuer struct {
	*jobstest.FakeEnqueuer
	txCalls   int
	manyCalls int
	lastTx    db.WriteTx
}

func (r *recordingTxEnqueuer) InsertTx(ctx context.Context, tx db.WriteTx, args kerneljobs.JobArgs, opts *kerneljobs.InsertOpts) (kerneljobs.InsertResult, error) {
	r.txCalls++
	r.lastTx = tx
	return r.FakeEnqueuer.InsertTx(ctx, tx, args, opts)
}

func (r *recordingTxEnqueuer) InsertMany(ctx context.Context, items []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	r.manyCalls++
	return r.FakeEnqueuer.InsertMany(ctx, items)
}

func (r *recordingTxEnqueuer) InsertManyTx(ctx context.Context, tx db.WriteTx, items []kerneljobs.BatchItem) (kerneljobs.BatchResult, error) {
	r.manyCalls++
	return r.FakeEnqueuer.InsertManyTx(ctx, tx, items)
}

func TestExecutionWaitSignalsKeepInstancesAndDeadlinesSeparate(t *testing.T) {
	ctx := t.Context()
	tenant, session := uuid.NewV7(), public.NewSessionID()
	deadline := time.Now().UTC().Add(time.Hour)
	call := domain.PendingToolCall{
		Kind: domain.PendingCallKindAwaitEvent, CallID: "reused", InstanceID: "first", DispatchID: uuid.NewV7().String(),
		ExecutionID: testExecutionID, WorkspaceID: workspace.NewWorkspaceID().String(), TimeoutAt: &deadline,
		Arguments: []byte(`{"cmd":"not-for-delivery"}`),
	}
	sibling := call
	sibling.InstanceID, sibling.DispatchID = "second", uuid.NewV7().String()
	reg := kerneljobs.NewRegistry()
	reg.DefineQueueIfAbsent(public.WakeupQueueName, 1)
	var deliveries int
	RegisterExecutionWaitWorker(reg, time.Second, nil, func(_ context.Context, req domain.WakeupRequest, args ExecutionWaitJobArgs) error {
		if req.TenantID != tenant || req.SessionID != session || req.Reason != domain.WakeupReasonToolCompleted || !args.Matches(call) || args.Matches(sibling) {
			t.Fatalf("wrong invocation: %+v %+v", req, args)
		}
		deliveries++
		return nil
	})
	if err := reg.Validate(time.Minute); err != nil {
		t.Fatal(err)
	}
	queue := &recordingTxEnqueuer{FakeEnqueuer: jobstest.NewFakeEnqueuer(reg)}
	tx := dbtest.FakeTx()
	if ae := apperrtest.RequireCode(t, ScheduleExecutionWaitTx(ctx, tx, nil, tenant, session, call), public.CodeWakeupEnqueueFailed); ae.Kind != apperr.KindPrecondition {
		t.Fatalf("nil queue error kind: %v", ae.Kind)
	}
	if ae := apperrtest.RequireCode(t, ScheduleExecutionWaitTx(ctx, nil, queue, tenant, session, call), public.CodeWakeupEnqueueFailed); ae.Kind != apperr.KindPrecondition {
		t.Fatalf("nil tx error kind: %v", ae.Kind)
	}
	eventOnly := domain.PendingToolCall{
		Kind: domain.PendingCallKindAwaitEvent, InstanceID: "event",
		Arguments: []byte(`{"events":["terminal:job:exited"],"message":"waiting","timeout":60}`),
		TimeoutAt: &deadline,
	}
	if err := ScheduleExecutionWaitTx(ctx, tx, queue, tenant, session, eventOnly); err == nil || len(queue.Enqueued()) != 0 {
		t.Fatalf("event await was scheduled: %v, %v", queue.Enqueued(), err)
	}
	nilDeadline := call
	nilDeadline.TimeoutAt = nil
	if err := ScheduleExecutionWaitTx(ctx, tx, queue, tenant, session, nilDeadline); err == nil || len(queue.Enqueued()) != 0 {
		t.Fatalf("nil deadline was scheduled: %v, %v", queue.Enqueued(), err)
	}
	zero := time.Time{}
	zeroDeadline := call
	zeroDeadline.TimeoutAt = &zero
	if err := ScheduleExecutionWaitTx(ctx, tx, queue, tenant, session, zeroDeadline); err == nil || len(queue.Enqueued()) != 0 {
		t.Fatalf("zero deadline was scheduled: %v, %v", queue.Enqueued(), err)
	}
	tooLate := sibling
	tooLate.TimeoutAt = new(time.Now().UTC().Add(domain.MaxExecutionWait + time.Minute))
	if err := ScheduleExecutionWaitTx(ctx, tx, queue, tenant, session, tooLate); !errors.Is(err, domain.ErrExecutionWaitTooLong) || len(queue.Enqueued()) != 0 {
		t.Fatalf("scheduled an excessive wait: %v, %v", queue.Enqueued(), err)
	}
	for range 2 {
		for _, item := range []domain.PendingToolCall{call, sibling} {
			if err := ScheduleExecutionWaitTx(ctx, tx, queue, tenant, session, item); err != nil {
				t.Fatal(err)
			}
			if queue.lastTx != tx || queue.manyCalls != 0 {
				t.Fatalf("expected InsertTx on caller tx without batch calls: txCalls=%d manyCalls=%d", queue.txCalls, queue.manyCalls)
			}
		}
	}
	if queue.txCalls != 4 {
		t.Fatalf("expected 4 InsertTx calls across retries, got %d", queue.txCalls)
	}
	items := queue.Enqueued()
	if len(items) != 2 || !items[0].Opts.ScheduledAt.Equal(deadline) || !items[1].Opts.ScheduledAt.Equal(deadline) {
		t.Fatalf("expected one durable deadline per instance: %+v", items)
	}
	if err := ScheduleExecutionWaitTx(ctx, tx, queue, tenant, session, tooLate); !errors.Is(err, domain.ErrExecutionWaitTooLong) || len(queue.Enqueued()) != 2 {
		t.Fatalf("invalid sibling affected existing jobs: %v, %v", queue.Enqueued(), err)
	}
	expired := call
	expired.InstanceID = "expired"
	expiredAt := time.Now().UTC().Add(-time.Second)
	expired.TimeoutAt = &expiredAt
	if err := ScheduleExecutionWaitTx(ctx, tx, queue, tenant, session, expired); err != nil {
		t.Fatalf("expired wait rejected: %v", err)
	}
	if got := queue.Enqueued(); len(got) != 3 || !got[2].Opts.ScheduledAt.Equal(expiredAt) {
		t.Fatalf("expected expired wait queued at its original deadline: %+v", got)
	}
	args, ok := items[0].Args.(ExecutionWaitJobArgs)
	if !ok {
		t.Fatalf("unexpected timer: %T", items[0].Args)
	}
	encoded, err := json.Marshal(args)
	if err != nil || bytes.Contains(encoded, []byte("not-for-delivery")) {
		t.Fatalf("unexpected timer payload: %s, %v", encoded, err)
	}
	if err := reg.Execute(ctx, args, kerneljobs.ExecMeta{}); !kerneljobs.IsSnooze(err) || deliveries != 0 {
		t.Fatalf("early timer was not deferred: %d, %v", deliveries, err)
	}
	args.Deadline = *tooLate.TimeoutAt
	if err := reg.Execute(ctx, args, kerneljobs.ExecMeta{}); !kerneljobs.IsCancel(err) || deliveries != 0 {
		t.Fatalf("excessive timer was not rejected: %d, %v", deliveries, err)
	}
	args.Deadline, args.EventID = time.Time{}, uuid.NewV7().String()
	if result, err := queue.Insert(ctx, args, nil); err != nil || result.Deduplicated {
		t.Fatalf("notice blocked by deadline: %+v, %v", result, err)
	}
	if result, err := queue.Insert(ctx, args, nil); err != nil || !result.Deduplicated {
		t.Fatalf("repeated delivery: %+v, %v", result, err)
	}
	if err := reg.Execute(ctx, args, kerneljobs.ExecMeta{}); err != nil || deliveries != 1 {
		t.Fatalf("notice: %d, %v", deliveries, err)
	}
	args.EventID = uuid.NewV7().String()
	if result, err := queue.Insert(ctx, args, nil); err != nil || result.Deduplicated {
		t.Fatalf("correction was discarded: %+v, %v", result, err)
	}
	args.EventID, args.Deadline = "", time.Now().UTC().Add(-time.Second)
	if args.Matches(call) {
		t.Fatal("deadline from a different wait matched")
	}
	call.TimeoutAt = &args.Deadline
	if err := reg.Execute(ctx, args, kerneljobs.ExecMeta{}); err != nil || deliveries != 2 {
		t.Fatalf("due deadline: %d, %v", deliveries, err)
	}
}

func TestExecutionNoticeChecksEnvelopeBeforeRouting(t *testing.T) {
	tenant, ws, id := uuid.NewV7(), workspace.NewWorkspaceID(), workspace.NewExecutionID()
	payload := func(executionID string) []byte {
		t.Helper()
		data, err := json.Marshal(workspace.ProcessResultAvailableV1{
			TenantID: tenant, WorkspaceID: ws.UUID(), ExecutionID: executionID,
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	evt := events.StoredEvent{
		ID: uuid.NewV7(), TenantID: tenant, Source: workspace.EventSource, Type: workspace.EventProcessResultAvailableV1,
		Scope: events.ScopeTenant, Subject: ws.String(), Payload: payload(id.String()), OccurredAt: time.Now().UTC(),
	}
	reg := events.NewSubscriberRegistry()
	var routed []ExecutionWaitJobArgs
	RegisterExecutionResults(reg, func(_ context.Context, _ db.Tx, args ExecutionWaitJobArgs) error {
		routed = append(routed, args)
		return nil
	})
	subs := reg.SubscribersFor(evt.Type)
	if len(subs) != 1 || subs[0].Mode() != events.HandlerModeTx {
		t.Fatalf("expected one transactional consumer: %+v", subs)
	}
	var tx db.Tx
	for name, edit := range map[string]func(*events.StoredEvent){
		"missing event ID":       func(e *events.StoredEvent) { e.ID = uuid.Nil() },
		"untrusted source":       func(e *events.StoredEvent) { e.Source = "untrusted" },
		"different tenant":       func(e *events.StoredEvent) { e.TenantID = uuid.NewV7() },
		"different subject":      func(e *events.StoredEvent) { e.Subject = workspace.NewWorkspaceID().String() },
		"global scope":           func(e *events.StoredEvent) { e.Scope = events.ScopeGlobal },
		"different type":         func(e *events.StoredEvent) { e.Type = workspace.EventAccessRevokedV1 },
		"invalid execution":      func(e *events.StoredEvent) { e.Payload = payload("invalid") },
		"empty execution":        func(e *events.StoredEvent) { e.Payload = payload("") },
		"bare execution UUID":    func(e *events.StoredEvent) { e.Payload = payload(id.UUID().String()) },
		"workspace as execution": func(e *events.StoredEvent) { e.Payload = payload(ws.String()) },
	} {
		invalid := evt
		edit(&invalid)
		err := subs[0].InvokeTx(t.Context(), tx, invalid)
		if !events.IsTerminal(err) || !errors.Is(err, events.ErrInvalidEvent) || len(routed) != 0 {
			t.Fatalf("%s: expected terminal rejection without routing, got %+v, %v", name, routed, err)
		}
	}
	want := ExecutionWaitJobArgs{TenantID: tenant.String(), WorkspaceID: ws.String(), ExecutionID: id.String(), EventID: evt.ID.String()}
	if err := subs[0].InvokeTx(t.Context(), tx, evt); err != nil || len(routed) != 1 || routed[0] != want {
		t.Fatalf("notice delivered more than an identity: %+v, %v", routed, err)
	}
}
