package store

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strconv"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store/sqlcgen"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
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
if redis.call("HGET", state, "current") ~= ARGV[2] or redis.call("HGET", state, "current_scope") ~= "client" then return -1 end
` + noPendingControls + `
if redis.call("HEXISTS", state, "closing") == 1 then return -1 end
local expires = tonumber(ARGV[3]) + ` + safetyTTLSeconds + `
for _, k in ipairs({state, receipt, stream}) do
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
	if !view.Running || view.MessageID == "" || view.Scope != ScopeClient {
		return false, ErrTurnLeaseLost
	}
	if len(view.Pending) > 0 || view.Cancel != nil {
		return false, nil
	}
	if err := s.scheduleWaits(ctx, l.TurnKey, calls); err != nil {
		return false, err
	}
	return status(s.run(ctx, l.TurnKey, parkExecution, view.MessageID, l.Token, view.MessageID, strconv.FormatInt(last.Unix(), 10), member))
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
