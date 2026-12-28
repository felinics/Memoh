package jobs

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

// ExecutionWaitJobArgs is a request to inspect a committed wait, never a tool
// result. Separate keys let an immediate notice pass a scheduled deadline
// and a correction pass a still-running notice for the same execution.
type ExecutionWaitJobArgs struct {
	TenantID    string    `json:"tenant_id"`
	SessionID   string    `json:"session_id"`
	InstanceID  string    `json:"instance_id"`
	WorkspaceID string    `json:"workspace_id"`
	ExecutionID string    `json:"execution_id"`
	EventID     string    `json:"event_id,omitzero"`
	Deadline    time.Time `json:"deadline,omitzero"`
}

// Kind keeps deferred inspections distinct from immediate session wakeups.
func (ExecutionWaitJobArgs) Kind() string { return "agentcore.execution.wait" }

// LogScope supplies the tenant without exposing the invocation.
func (a ExecutionWaitJobArgs) LogScope() (string, string) { return a.TenantID, "" }

// InsertPolicy shares the isolated queue but deduplicates the entire identity.
func (ExecutionWaitJobArgs) InsertPolicy() kerneljobs.InsertOpts {
	return WakeupJobArgs{}.InsertPolicy()
}

// Matches excludes settled, rebound and superseded waits.
func (a ExecutionWaitJobArgs) Matches(c domain.PendingToolCall) bool {
	return c.InstanceID == a.InstanceID && c.MatchesExecution(a.WorkspaceID, a.ExecutionID) &&
		c.TimeoutAt != nil && (a.Deadline.IsZero() || c.TimeoutAt.Equal(a.Deadline))
}

// AfterWake acknowledges notices on handoff. A deadline may be the last
// signal, so keep the same job until a fresh snapshot clears the wait.
func (a ExecutionWaitJobArgs) AfterWake(err error) error {
	if err != nil || a.Deadline.IsZero() {
		return err
	}
	return kerneljobs.Snooze(a.recheckDelay())
}

// Snoozing preserves the attempt count. Back off by time overdue instead.
func (a ExecutionWaitJobArgs) recheckDelay() time.Duration {
	return min(time.Minute, max(5*time.Second, time.Since(a.Deadline)))
}

func (a ExecutionWaitJobArgs) request() (domain.WakeupRequest, error) {
	_, err := workspace.ParseWorkspaceID(a.WorkspaceID)
	if err != nil || !executionIDValid(a.ExecutionID) || strings.TrimSpace(a.InstanceID) == "" ||
		(a.EventID == "") == a.Deadline.IsZero() {
		return domain.WakeupRequest{}, errors.New("agentsession: invalid execution wait signal")
	}
	if !a.Deadline.IsZero() && time.Until(a.Deadline) > domain.MaxExecutionWait {
		return domain.WakeupRequest{}, domain.ErrExecutionWaitTooLong
	}
	return parseWakeupJobArgs(WakeupJobArgs{TenantID: a.TenantID, SessionID: a.SessionID, Reason: domain.WakeupReasonToolCompleted})
}

func executionIDValid(id string) bool {
	_, err := workspace.ParseExecutionID(id)
	return err == nil
}

// ScheduleExecutionWaits inserts timers before the owner gives up its lease.
func ScheduleExecutionWaits(ctx context.Context, queue kerneljobs.Enqueuer, tenant uuid.UUID, session public.SessionID, calls []domain.PendingToolCall) error {
	batch := make([]kerneljobs.BatchItem, 0, len(calls))
	for _, call := range calls {
		if !call.IsAwaitCall() || call.TimeoutAt == nil {
			return errors.New("agentsession: cannot schedule an unbound wait")
		}
		args := ExecutionWaitJobArgs{
			TenantID: tenant.String(), SessionID: session.String(), InstanceID: call.InstanceID,
			WorkspaceID: call.WorkspaceID, ExecutionID: call.ExecutionID, Deadline: call.TimeoutAt.UTC(),
		}
		if _, err := args.request(); err != nil {
			return err
		}
		batch = append(batch, kerneljobs.BatchItem{Args: args, Opts: &kerneljobs.InsertOpts{ScheduledAt: args.Deadline}})
	}
	_, err := queue.InsertMany(ctx, batch)
	return err
}

// RegisterExecutionWaitWorker belongs only to the isolated session queue.
func RegisterExecutionWaitWorker(reg *kerneljobs.Registry, timeout time.Duration, logger *slog.Logger, check func(context.Context, domain.WakeupRequest, ExecutionWaitJobArgs) error) {
	if logger == nil {
		logger = slog.Default()
	}
	kerneljobs.RegisterTask(reg, kerneljobs.TaskSpec[ExecutionWaitJobArgs]{
		Timeout:  timeout,
		Recovery: kerneljobs.Recovery{Kind: kerneljobs.RecoveryOnDiscard},
		Handle: func(ctx context.Context, job kerneljobs.Job[ExecutionWaitJobArgs]) error {
			req, err := job.Args.request()
			if err != nil {
				return kerneljobs.Cancel(err)
			}
			if remaining := time.Until(job.Args.Deadline); remaining > 0 {
				return kerneljobs.Snooze(remaining)
			}
			err = check(ctx, req, job.Args)
			if err == nil || job.Args.Deadline.IsZero() || kerneljobs.IsCancel(err) || kerneljobs.IsSnooze(err) {
				return err
			}
			delay := job.Args.recheckDelay()
			logger.WarnContext(ctx, "execution deadline check failed; retrying", slog.Int64("job_id", job.ID), slog.Duration("delay", delay))
			return kerneljobs.Snooze(delay)
		},
		OnDiscard: func(ctx context.Context, job kerneljobs.Job[ExecutionWaitJobArgs], _ error) error {
			logger.WarnContext(ctx, "discarded execution wait signal", slog.Int64("job_id", job.ID))
			return nil
		},
	})
}

// RegisterExecutionResults admits only the trusted workspace identity. Neither
// the process reference nor any reported outcome can enter the wakeup queue.
func RegisterExecutionResults(reg *events.SubscriberRegistry, enqueue func(context.Context, db.Tx, ExecutionWaitJobArgs) error) {
	if reg == nil {
		return
	}
	reg.Register(events.Subscriber{
		Name:       "agentsession.execution.result",
		EventTypes: []string{workspace.EventProcessResultAvailableV1},
		Handler: events.TxHandler(func(ctx context.Context, tx db.Tx, evt events.StoredEvent) error {
			var notice workspace.ProcessResultAvailableV1
			if evt.Validate() != nil || evt.Source != workspace.EventSource || evt.Scope != events.ScopeTenant ||
				evt.Type != workspace.EventProcessResultAvailableV1 || json.Unmarshal(evt.Payload, &notice) != nil ||
				notice.TenantID != evt.TenantID || notice.WorkspaceID == uuid.Nil() || !executionIDValid(notice.ExecutionID) {
				return events.Terminal(events.ErrInvalidEvent)
			}
			ws := workspace.WorkspaceIDFromUUID(notice.WorkspaceID).String()
			if evt.Subject != ws {
				return events.Terminal(events.ErrInvalidEvent)
			}
			return enqueue(ctx, tx, ExecutionWaitJobArgs{
				TenantID: evt.TenantID.String(), WorkspaceID: ws, ExecutionID: notice.ExecutionID, EventID: evt.ID.String(),
			})
		}),
	})
}
