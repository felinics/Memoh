package store

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strconv"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// Reserve the empty slot before locking PostgreSQL. A normal worker cannot
// acquire it until we publish the verified input or abandon the repair.
const emptyExecutionSlot = `
local function vacant()
  local current = redis.call("HGET", state, "current")
  return (not current or current == "") and redis.call("LLEN", controls) == 0
     and redis.call("HEXISTS", state, "cancel") == 0 and redis.call("HEXISTS", state, "closing") == 0
end
`

var reserveExecutionWait = rueidis.NewLuaScript(sessionKeys + emptyExecutionSlot + `
if not vacant() or redis.call("PTTL", lease) > 0 then return 0 end
redis.call("SET", lease, ARGV[1], "PX", ` + leaseTTLMillis + `)
redis.call("HSET", state, "phase", "running")
redis.call("HDEL", state, "wd_claim")
refreshTTL(state)
syncRecovery(state, lease, controls, recovery, ARGV[2], 0)
notify(state)
return 1`)

var releaseExecutionWait = rueidis.NewLuaScript(requireLease + emptyExecutionSlot + `
local ownerID, member, delivery, scope, revClock, originClock, turnClock, keepRecovery = unpack(ARGV, 2)
if ownerID ~= "" then
  if not vacant() then
    redis.call("DEL", lease)
    redis.call("HDEL", state, "phase", "wd_claim")
    syncRecovery(state, lease, controls, recovery, member, 0)
    notify(state)
    return -1
  end
  if scope == "client" then
    if redis.call("HEXISTS", receipt, "alias") == 1 or redis.call("HEXISTS", receipt, "clock") == 1 then
      redis.call("DEL", lease)
      redis.call("HDEL", state, "phase", "wd_claim")
      syncRecovery(state, lease, controls, recovery, member, 0)
      notify(state)
      return -5
    end
    local existing = redis.call("HGET", receipt, "delivery")
    if not existing or existing == "" then
      existing = delivery
      redis.call("HSET", receipt, "delivery", existing)
    end
    redis.call("HSET", state, "current", ownerID, "current_scope", "client", "current_delivery", existing)
    redis.call("HDEL", state, "active_revert_clock", "origin_turn_clock", "turn_clock")
    refreshTTL(receipt)
    refreshTTL(stream)
  elseif scope == "system" then
    redis.call("HSET", state,
      "current", ownerID,
      "current_scope", "system",
      "current_delivery", delivery,
      "active_revert_clock", revClock,
      "origin_turn_clock", originClock,
      "turn_clock", turnClock
    )
    redis.call("HDEL", state, "stream_start_commit_index")
  else
    return redis.error_reply("turnstore: invalid execution wait scope")
  end
  redis.call("HINCRBY", state, "version", 1)
  redis.call("HDEL", state, "current_stream_mismatched", "wd_attempts", "wd_claim", "closing", "phase")
  refreshTTL(state)
  redis.call("DEL", lease)
  syncRecovery(state, lease, controls, recovery, member, 0)
  notify(state)
  return 1
end
if keepRecovery == "1" then
  ` + indexOpenTurn + `
  redis.call("HDEL", state, "phase", "wd_claim")
  redis.call("DEL", lease)
  notify(state)
  return 0
end
redis.call("HDEL", state, "phase", "wd_claim")
redis.call("DEL", lease)
syncRecovery(state, lease, controls, recovery, member, 0)
notify(state)
return 0
`)

// ExecutionWaitOwner identifies the verified execution owner to republish when
// releasing a reserved empty slot. At most one identity may be set.
type ExecutionWaitOwner struct {
	ClientMessageID string
	SystemTarget    *InternalTurnTarget
}

// ExecutionWaitRecovery describes how to release a reserved empty coordination slot.
type ExecutionWaitRecovery struct {
	Owner        ExecutionWaitOwner
	KeepRecovery bool
}

// IsZero reports whether neither a client message nor a system target is set.
func (o ExecutionWaitOwner) IsZero() bool {
	return o.ClientMessageID == "" && o.SystemTarget == nil
}

func (o ExecutionWaitOwner) validate() error {
	if o.IsZero() {
		return nil
	}
	if o.ClientMessageID != "" && o.SystemTarget != nil {
		return errors.New("turnstore: execution wait owner cannot set both client and system identities")
	}
	if o.ClientMessageID != "" {
		if ExecutionWaitAnchor(o.ClientMessageID) == nil {
			return errors.New("turnstore: execution wait client message ID must be a canonical nonzero UUID")
		}
		return nil
	}
	t := o.SystemTarget
	if t.RevertClock < 0 || t.OriginTurnClock <= 0 || t.TurnClock < t.OriginTurnClock {
		return errors.New("turnstore: invalid execution wait system target clocks")
	}
	return nil
}

// ExecutionWaitAnchor records the acknowledged input, not the last follow-up
// or any argument supplied by the model. Only canonical message IDs qualify.
func ExecutionWaitAnchor(messageID string) []byte {
	id, err := uuid.Parse(messageID)
	if err != nil || id == uuid.Nil() || id.String() != messageID {
		return nil
	}
	return []byte(`{"message_id":"` + id.String() + `"}`)
}

func executionWaitMessageID(meta []byte) string {
	var anchor struct {
		MessageID string `json:"message_id"`
	}
	if json.Unmarshal(meta, &anchor) != nil || ExecutionWaitAnchor(anchor.MessageID) == nil {
		return ""
	}
	return anchor.MessageID
}

// ExecutionWaitMessage checks the anchor against the locked session's own
// input history. A control receipt or a missing source cannot open a stream.
func (s *Store) ExecutionWaitMessage(ctx context.Context, tx db.Tx, session domain.Session, call domain.PendingToolCall) (string, error) {
	messageID := executionWaitMessageID(call.AwaitMeta)
	if messageID == "" {
		return "", nil
	}
	input, found, err := s.FindInput(ctx, tx, session.TenantID, session.ID, messageID)
	if err != nil || !found {
		return "", err
	}
	if input.CommitIndex >= session.HeadCommitIndex {
		return "", nil
	}
	switch input.Payload.(type) {
	case domain.UserMessagePayload, domain.AskUserAnsweredPayload, domain.ImEventPayload:
		return messageID, nil
	default:
		return "", nil
	}
}

// ReserveExecutionWait never creates an input, a receipt or an execution right.
func (s *TurnStore) ReserveExecutionWait(ctx context.Context, key TurnKey) (TurnLease, bool, error) {
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		return TurnLease{}, false, mapTurnErr(err)
	}
	l := TurnLease{TurnKey: key, Token: uuid.NewV4().String()}
	ok, err := status(s.run(ctx, key, reserveExecutionWait, "", l.Token, member))
	return l, ok, err
}

// ReleaseExecutionWait only restores current (or releases the empty slot).
// The runner must acquire a new lease and observe the claimed database fence
// before it may inspect any execution.
func (s *TurnStore) ReleaseExecutionWait(ctx context.Context, l TurnLease, result ExecutionWaitRecovery) (bool, error) {
	if err := result.Owner.validate(); err != nil {
		return false, err
	}
	if result.KeepRecovery && !result.Owner.IsZero() {
		return false, errors.New("turnstore: cannot keep recovery index when publishing an execution wait owner")
	}
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return false, mapTurnErr(err)
	}
	var (
		suffixes                                []string
		ownerID, scope, rev, origin, turn, keep = "", "", "", "", "", "0"
	)
	switch {
	case result.Owner.ClientMessageID != "":
		ownerID = result.Owner.ClientMessageID
		scope = string(ScopeClient)
		suffixes = []string{":receipt:" + ownerID, ":stream:" + ownerID}
	case result.Owner.SystemTarget != nil:
		t := result.Owner.SystemTarget
		ownerID = NewInternalOwnerID()
		scope = string(ScopeSystem)
		rev = strconv.FormatInt(t.RevertClock, 10)
		origin = strconv.FormatInt(t.OriginTurnClock, 10)
		turn = strconv.FormatInt(t.TurnClock, 10)
	case result.KeepRecovery:
		keep = "1"
	}
	return status(s.runSuffixes(ctx, l.TurnKey, releaseExecutionWait, suffixes, l.Token, ownerID, member, uuid.NewV4().String(), scope, rev, origin, turn, keep))
}
