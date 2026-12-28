package jobs

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
)

func dueExecutionWait() ExecutionWaitJobArgs {
	return ExecutionWaitJobArgs{
		TenantID: uuid.NewV7().String(), SessionID: public.NewSessionID().String(),
		InstanceID: "waiting", WorkspaceID: workspace.NewWorkspaceID().String(),
		ExecutionID: testExecutionID, Deadline: time.Now().UTC().Add(-time.Second),
	}
}

func TestExecutionDeadlineSurvivesLastAttempt(t *testing.T) {
	t.Parallel()
	args := dueExecutionWait()
	pending := domain.PendingToolCall{
		Kind: domain.PendingCallKindAwaitEvent, InstanceID: args.InstanceID, DispatchID: uuid.NewV7().String(),
		WorkspaceID: args.WorkspaceID, ExecutionID: args.ExecutionID, TimeoutAt: &args.Deadline,
	}
	reg := kerneljobs.NewRegistry()
	reg.DefineQueue(public.WakeupQueueName, 1)
	checks, wakes := 0, 0
	RegisterExecutionWaitWorker(reg, time.Second, nil, func(_ context.Context, req domain.WakeupRequest, got ExecutionWaitJobArgs) error {
		if got != args || req.TenantID.String() != args.TenantID || req.SessionID.String() != args.SessionID {
			t.Fatalf("deadline changed on retry: %+v, %+v", req, got)
		}
		checks++
		if checks <= 2 {
			return errors.New("wait store unavailable")
		}
		if got.Matches(pending) {
			wakes++
			pending = domain.PendingToolCall{}
		}
		return nil
	})
	queue := jobstest.NewFakeEnqueuer(reg)
	// Each delivery is the last attempt unless the worker snoozes the job.
	if _, err := queue.Insert(t.Context(), args, &kerneljobs.InsertOpts{MaxAttempts: 1}); err != nil {
		t.Fatal(err)
	}
	if steps, err := jobstest.Drain(t.Context(), reg, queue, 3); err != nil || steps != 3 || checks != 3 || wakes != 1 {
		t.Fatalf("deadline recovery: steps=%d checks=%d wakes=%d err=%v", steps, checks, wakes, err)
	}
	if err := reg.Execute(t.Context(), args, kerneljobs.ExecMeta{}); err != nil || checks != 4 || wakes != 1 {
		t.Fatalf("settled deadline: checks=%d wakes=%d err=%v", checks, wakes, err)
	}
}

func TestExecutionDeadlineRechecksAfterHandoff(t *testing.T) {
	t.Parallel()
	args := dueExecutionWait()
	pending := domain.PendingToolCall{
		Kind: domain.PendingCallKindAwaitExecution, CallID: "reused", InstanceID: args.InstanceID, DispatchID: uuid.NewV7().String(),
		WorkspaceID: args.WorkspaceID, ExecutionID: args.ExecutionID, TimeoutAt: new(args.Deadline),
	}
	reg := kerneljobs.NewRegistry()
	reg.DefineQueue(public.WakeupQueueName, 1)
	wakes := 0
	RegisterExecutionWaitWorker(reg, time.Second, nil, func(_ context.Context, _ domain.WakeupRequest, got ExecutionWaitJobArgs) error {
		if got != args {
			t.Fatalf("recheck changed the deadline identity: %+v", got)
		}
		if !got.Matches(pending) {
			return nil
		}
		wakes++
		// The first owner disappears before committing. The second retires
		// the wait and another instance reuses the provider's call ID.
		if wakes == 2 {
			pending.InstanceID = domain.NewToolInstanceID()
		}
		return got.AfterWake(nil)
	})
	queue := jobstest.NewFakeEnqueuer(reg)
	if _, err := queue.Insert(t.Context(), args, &kerneljobs.InsertOpts{MaxAttempts: 1}); err != nil {
		t.Fatal(err)
	}
	if steps, err := jobstest.Drain(t.Context(), reg, queue, 3); err != nil || steps != 3 || wakes != 2 {
		t.Fatalf("deadline handoff: steps=%d wakes=%d err=%v", steps, wakes, err)
	}
	args.Deadline, args.EventID = time.Time{}, uuid.NewV7().String()
	pending.InstanceID = args.InstanceID
	if err := reg.Execute(t.Context(), args, kerneljobs.ExecMeta{}); err != nil || wakes != 3 {
		t.Fatalf("notice was not acknowledged on handoff: wakes=%d err=%v", wakes, err)
	}
}

func TestExecutionDeadlinePreservesQueueDecisions(t *testing.T) {
	t.Parallel()
	args := dueExecutionWait()
	reg := kerneljobs.NewRegistry()
	reg.DefineQueue(public.WakeupQueueName, 1)
	var decision error
	RegisterExecutionWaitWorker(reg, time.Second, nil, func(_ context.Context, _ domain.WakeupRequest, got ExecutionWaitJobArgs) error {
		return got.AfterWake(decision)
	})
	last := kerneljobs.ExecMeta{Attempt: args.InsertPolicy().MaxAttempts, MaxAttempts: args.InsertPolicy().MaxAttempts}
	for _, decision = range []error{kerneljobs.Cancel(errors.New("revoked")), kerneljobs.Snooze(time.Second)} {
		if err := reg.Execute(t.Context(), args, last); !errors.Is(err, decision) {
			t.Fatalf("worker replaced %v with %v", decision, err)
		}
	}
	args.Deadline, args.EventID = time.Time{}, uuid.NewV7().String()
	decision = errors.New("notice check failed")
	if err := reg.Execute(t.Context(), args, last); !errors.Is(err, decision) {
		t.Fatalf("notice bypassed its retry budget: %v", err)
	}
}
