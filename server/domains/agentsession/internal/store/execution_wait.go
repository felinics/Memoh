package store

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strconv"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	noPendingControls = `
if redis.call("LLEN", controls) > 0 or redis.call("HEXISTS", state, "cancel") == 1 then return 0 end
`
)

var (
	releaseStaleWake = rueidis.NewLuaScript(requireLease + noPendingControls + `
redis.call("HDEL", state, "phase", "wd_claim")
redis.call("DEL", lease)
if ARGV[3] == "1" then
  redis.call("ZREM", recovery, ARGV[2])
else
  syncRecovery(state, lease, controls, recovery, ARGV[2], 0)
end
notify(state)
return 1
`)

	// Leave the acknowledged input and its receipt in place. A control admitted
	// before the lease is released must be consumed by this owner, not stranded
	// behind a wakeup which might already have seen the lease.
	parkExecution = rueidis.NewLuaScript(requireLease + `
local curScope = redis.call("HGET", state, "current_scope")
if redis.call("HGET", state, "current") ~= ARGV[2] or (curScope ~= "client" and curScope ~= "system") then return -1 end
` + noPendingControls + `
if redis.call("HEXISTS", state, "closing") == 1 then return -1 end
local expires = tonumber(ARGV[3]) + ` + safetyTTLSeconds + `
local keys = curScope == "system" and {state, receipt} or {state, receipt, stream}
for _, k in ipairs(keys) do
  refreshTTL(k)
  redis.call("EXPIREAT", k, expires, "GT")
end
redis.call("HDEL", state, "phase", "wd_claim")
redis.call("DEL", lease)
redis.call("ZREM", recovery, ARGV[4])
notify(state)
return 1
`)
)

// ExecutionWait identifies one current invocation, not a provider call ID.
type ExecutionWait struct {
	SessionID  public.SessionID
	InstanceID string
}

// ExecutionOwner identifies the session and reserved start call that created an execution.
type ExecutionOwner struct {
	SessionID    public.SessionID
	ActorID      uuid.UUID
	CommitIndex  int64
	InstanceID   string
	DispatchID   string
	WorkspaceID  string
	ExecutionID  string
	Name         string
	NotifyOnExit bool
}

// FindExecutionOwner locates the session that reserved executionID in workspaceID.
// Only a valid start reservation with matching workspace and execution IDs is returned.
func (s *Store) FindExecutionOwner(ctx context.Context, r db.Reader, tenant uuid.UUID, workspaceID, executionID string) (ExecutionOwner, bool, error) {
	if tenant == uuid.Nil() || workspaceID == "" || executionID == "" {
		return ExecutionOwner{}, false, nil
	}
	row, err := s.q.FindExecutionOwner(ctx, raw.UnwrapReader(r), sqlcgen.FindExecutionOwnerParams{
		TenantID:      tenant,
		SourceEventID: executionSource(executionID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ExecutionOwner{}, false, nil
	}
	if err != nil {
		return ExecutionOwner{}, false, wrapStoreErr(ctx, err, "failed to find execution owner")
	}
	payload, err := domain.UnmarshalCommitPayload(domain.CommitTypeSnapshotPendingTools, row.Payload)
	if err != nil {
		return ExecutionOwner{}, false, err
	}
	snapshot, ok := payload.(domain.PendingToolsSnapshotPayload)
	if !ok {
		return ExecutionOwner{}, false, nil
	}
	owner, ok := extractExecutionOwner(public.SessionIDFromUUID(row.AgentSessionID), row.CommitIndex, snapshot, workspaceID, executionID, nil)
	return owner, ok, nil
}

// FindExecutionOwnerAnyWorkspace locates the originating session and owning actor for an
// execution ID regardless of workspace ID, used for dynamic await_event authorization.
func (s *Store) FindExecutionOwnerAnyWorkspace(ctx context.Context, r db.Reader, tenant uuid.UUID, executionID string) (ExecutionOwner, bool, error) {
	if tenant == uuid.Nil() || executionID == "" {
		return ExecutionOwner{}, false, nil
	}
	row, err := s.q.FindExecutionOwnerWithActor(ctx, raw.UnwrapReader(r), sqlcgen.FindExecutionOwnerWithActorParams{
		TenantID:      tenant,
		SourceEventID: executionSource(executionID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ExecutionOwner{}, false, nil
	}
	if err != nil {
		return ExecutionOwner{}, false, wrapStoreErr(ctx, err, "failed to find execution owner")
	}
	payload, err := domain.UnmarshalCommitPayload(domain.CommitTypeSnapshotPendingTools, row.Payload)
	if err != nil {
		return ExecutionOwner{}, false, err
	}
	snapshot, ok := payload.(domain.PendingToolsSnapshotPayload)
	if !ok {
		return ExecutionOwner{}, false, nil
	}
	owner, ok := extractExecutionOwner(public.SessionIDFromUUID(row.AgentSessionID), row.CommitIndex, snapshot, "", executionID, nil)
	if !ok {
		return ExecutionOwner{}, false, nil
	}
	if row.ActorID != nil {
		owner.ActorID = *row.ActorID
	}
	return owner, true, nil
}

// FindSessionExecutionOrigin verifies that session owns the original start reservation
// for executionID on the current revert clock and returns its notification policy.
func (s *Store) FindSessionExecutionOrigin(ctx context.Context, r db.Reader, session domain.Session, workspaceID, executionID string) (ExecutionOwner, bool, error) {
	origin, found, err := s.FindInput(ctx, r, session.TenantID, session.ID, executionSource(executionID))
	if err != nil || !found {
		return ExecutionOwner{}, false, err
	}
	if origin.CommitIndex > session.HeadCommitIndex {
		return ExecutionOwner{}, false, nil
	}
	snapshot, ok := origin.Payload.(domain.PendingToolsSnapshotPayload)
	if !ok {
		return ExecutionOwner{}, false, nil
	}
	owner, ok := extractExecutionOwner(session.ID, origin.CommitIndex, snapshot, workspaceID, executionID, &session.RevertClock)
	return owner, ok, nil
}

func extractExecutionOwner(
	sessionID public.SessionID,
	commitIndex int64,
	snapshot domain.PendingToolsSnapshotPayload,
	workspaceID, executionID string,
	expectedRevertClock *int64,
) (ExecutionOwner, bool) {
	if snapshot.DispatchProof == "" || snapshot.StartInstanceID == "" {
		return ExecutionOwner{}, false
	}
	if expectedRevertClock != nil && (snapshot.StartRevertClock == nil || *snapshot.StartRevertClock != *expectedRevertClock) {
		return ExecutionOwner{}, false
	}
	for _, start := range snapshot.Calls {
		if start.InstanceID != snapshot.StartInstanceID {
			continue
		}
		if start.Kind != domain.PendingCallKindStartExecution || start.DispatchID == "" ||
			(workspaceID != "" && start.WorkspaceID != workspaceID) || start.ExecutionID != executionID || start.Validate() != nil {
			return ExecutionOwner{}, false
		}
		meta, ok := domain.ParseSpawnScriptMeta(start.Arguments)
		if !ok {
			return ExecutionOwner{}, false
		}
		return ExecutionOwner{
			SessionID:    sessionID,
			CommitIndex:  commitIndex,
			InstanceID:   start.InstanceID,
			DispatchID:   start.DispatchID,
			WorkspaceID:  start.WorkspaceID,
			ExecutionID:  start.ExecutionID,
			Name:         meta.Name,
			NotifyOnExit: meta.NotifyOnExit,
		}, true
	}
	return ExecutionOwner{}, false
}

// IsExecutionNotifiedOrTerminal reports whether the session has already committed either
// a Work.Event.ExecutionUpdated notice for executionID or a terminal tool settlement for it.
func (s *Store) IsExecutionNotifiedOrTerminal(
	ctx context.Context,
	r db.Reader,
	session domain.Session,
	originCommitIndex int64,
	startInstanceID, executionID string,
) (bool, error) {
	if _, found, err := s.FindInput(ctx, r, session.TenantID, session.ID, domain.ExecutionExitSourceID(executionID)); err != nil || found {
		return found, err
	}
	if originCommitIndex >= session.HeadCommitIndex {
		return false, nil
	}
	const pageSize = 64
	after := originCommitIndex
	for after < session.HeadCommitIndex {
		rows, err := s.q.ListCompletedToolsAfter(ctx, raw.UnwrapReader(r), sqlcgen.ListCompletedToolsAfterParams{
			TenantID:         session.TenantID,
			AgentSessionID:   session.ID.UUID(),
			AfterCommitIndex: after,
			UpToCommitIndex:  session.HeadCommitIndex,
			RowLimit:         pageSize,
		})
		if err != nil {
			return false, wrapStoreErr(ctx, err, "failed to inspect settled execution tools")
		}
		if len(rows) == 0 {
			return false, nil
		}
		for _, row := range rows {
			payload, err := domain.UnmarshalCommitPayload(domain.CommitTypeWorkCompletedTool, row.Payload)
			if err != nil {
				continue
			}
			completed, ok := payload.(domain.CompletedToolPayload)
			if !ok {
				continue
			}
			if completedToolAbsorbsExecutionExit(completed, startInstanceID, executionID) {
				return true, nil
			}
			if row.CommitIndex > after {
				after = row.CommitIndex
			}
		}
		if len(rows) < pageSize {
			return false, nil
		}
	}
	return false, nil
}

func completedToolAbsorbsExecutionExit(completed domain.CompletedToolPayload, startInstanceID, executionID string) bool {
	var report struct {
		ExecutionID string                   `json:"execution_id"`
		Phase       workspace.ExecutionPhase `json:"phase"`
		Status      string                   `json:"status"`
		EventID     string                   `json:"event_id"`
	}
	_ = json.Unmarshal(completed.Result.Output, &report)
	// An explicit dynamic await_event(events=["terminal:<id>:exited"]) that observed the exit
	// already delivered the termination fact to the model, so suppress duplicate owner notice.
	if completed.Call.Name == string(domain.PendingCallKindAwaitEvent) &&
		report.Status == "event_occurred" && report.EventID == "terminal:"+executionID+":exited" {
		return true
	}
	terminal := report.Phase == workspace.ExecutionPhaseFinished || report.Phase == workspace.ExecutionPhaseOutcomeUnknown
	if completed.Call.InstanceID == startInstanceID {
		// If spawn_script itself settled with a terminal phase or failed without
		// leaving a running execution ID behind, no separate background notice is needed.
		if terminal || (completed.Result.IsError && report.ExecutionID == "") {
			return true
		}
		return false
	}
	return report.ExecutionID == executionID && terminal
}

// FindExecutionWaits returns one window of matches and the next session cursor.
// An entire window can be historical, so only a zero cursor ends the search.
func (s *Store) FindExecutionWaits(ctx context.Context, tx db.Tx, tenant uuid.UUID, workspace, execution string, after uuid.UUID) ([]ExecutionWait, uuid.UUID, error) {
	const pageSize = 32
	rows, err := s.q.FindExecutionWaits(ctx, raw.UnwrapTx(tx), sqlcgen.FindExecutionWaitsParams{
		TenantID: tenant, WorkspaceID: workspace, ExecutionID: execution, AfterSessionID: after, RowLimit: pageSize,
	})
	if err != nil {
		return nil, uuid.Nil(), wrapStoreErr(ctx, err, "failed to find execution waits")
	}
	var waits []ExecutionWait
	for _, row := range rows {
		if !row.TurnOpen {
			continue
		}
		var ids []string
		if err := json.Unmarshal(row.Instances, &ids); err != nil {
			return nil, uuid.Nil(), err
		}
		for _, id := range ids {
			waits = append(waits, ExecutionWait{SessionID: public.SessionIDFromUUID(row.AgentSessionID), InstanceID: id})
		}
	}
	if len(rows) == pageSize {
		return waits, rows[len(rows)-1].AgentSessionID, nil
	}
	return waits, uuid.Nil(), nil
}

// SetWaitScheduler installs the isolated worker's durable deadline writer.
func (s *TurnStore) SetWaitScheduler(schedule func(context.Context, TurnKey, []domain.PendingToolCall) error) {
	s.scheduleWaits = schedule
}

// ReleaseStaleWake leaves the original receipt and timers untouched. A
// concurrent control keeps the lease with this worker for ordinary processing.
// Set removeRecovery only when the durable head remains a parked execution wait.
func (s *TurnStore) ReleaseStaleWake(ctx context.Context, l TurnLease, removeRecovery bool) (bool, error) {
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return false, mapTurnErr(err)
	}
	flag := "0"
	if removeRecovery {
		flag = "1"
	}
	return status(s.run(ctx, l.TurnKey, releaseStaleWake, "", l.Token, member, flag))
}

// Park releases the lease and recovery entry without closing the turn. The
// committed pending snapshot is authoritative; a failed or repeated park may
// leave redundant timers, which must be checked against that snapshot on delivery.
func (s *TurnStore) Park(ctx context.Context, l TurnLease, calls []domain.PendingToolCall) (bool, error) {
	if s == nil || s.scheduleWaits == nil || len(calls) == 0 {
		return false, errors.New("agentsession: execution wait is not configured")
	}
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return false, mapTurnErr(err)
	}
	last, err := lastWaitDeadline(calls, time.Now())
	if err != nil || last.IsZero() {
		return false, err
	}
	view, err := s.Inspect(ctx, l.TurnKey)
	if err != nil {
		return false, err
	}
	if !canParkView(view) {
		return false, ErrTurnLeaseLost
	}
	if len(view.Pending) > 0 || view.Cancel != nil {
		return false, nil
	}
	if err := s.scheduleWaits(ctx, l.TurnKey, calls); err != nil {
		return false, err
	}
	if view.Scope == ScopeSystem {
		return status(s.runSuffixes(ctx, l.TurnKey, parkExecution, []string{":system-receipt:" + view.MessageID}, l.Token, view.MessageID, strconv.FormatInt(last.Unix(), 10), member))
	}
	return status(s.run(ctx, l.TurnKey, parkExecution, view.MessageID, l.Token, view.MessageID, strconv.FormatInt(last.Unix(), 10), member))
}

func canParkView(view TurnSnapshot) bool {
	return view.Running && view.MessageID != "" && (view.Scope == ScopeClient || view.Scope == ScopeSystem)
}

// A single elapsed deadline makes the batch runnable instead of parkable.
func lastWaitDeadline(calls []domain.PendingToolCall, now time.Time) (time.Time, error) {
	var last time.Time
	var elapsed bool
	limit := now.Add(domain.MaxExecutionWait)
	for _, call := range calls {
		if !call.IsAwaitCall() || call.InstanceID == "" || call.TimeoutAt == nil || call.TimeoutAt.IsZero() {
			return time.Time{}, ErrTurnConflict
		}
		if call.TimeoutAt.After(limit) {
			return time.Time{}, domain.ErrExecutionWaitTooLong
		}
		if !call.TimeoutAt.After(now) {
			elapsed = true
		}
		if call.TimeoutAt.After(last) {
			last = *call.TimeoutAt
		}
	}
	if elapsed {
		return time.Time{}, nil
	}
	return last, nil
}
