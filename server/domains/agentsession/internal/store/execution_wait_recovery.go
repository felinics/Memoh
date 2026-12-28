package store

import (
	"context"
	"encoding/json/v2"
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
if ARGV[2] ~= "" then
  if not vacant() or redis.call("HEXISTS", receipt, "alias") == 1 or redis.call("HEXISTS", receipt, "clock") == 1 then
    redis.call("DEL", lease)
    redis.call("HDEL", state, "phase", "wd_claim")
    syncRecovery(state, lease, controls, recovery, ARGV[3], 0)
    notify(state)
    return -1
  end
  local delivery = redis.call("HGET", receipt, "delivery")
  if not delivery or delivery == "" then
    delivery = ARGV[4]
    redis.call("HSET", receipt, "delivery", delivery)
  end
  redis.call("HSET", state, "current", ARGV[2], "current_scope", "client", "current_delivery", delivery)
  redis.call("HINCRBY", state, "version", 1)
  redis.call("HDEL", state, "current_stream_mismatched", "wd_attempts", "wd_claim", "closing")
  refreshTTL(state)
  refreshTTL(receipt)
  refreshTTL(stream)
end
redis.call("HDEL", state, "phase", "wd_claim")
redis.call("DEL", lease)
syncRecovery(state, lease, controls, recovery, ARGV[3], 0)
notify(state)
return 1
`)

// ExecutionWaitAnchor records the acknowledged input, not the last follow-up
// or any argument supplied by the model. Only customer message IDs qualify.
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
	case domain.UserMessagePayload, domain.AskUserAnsweredPayload:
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

// ReleaseExecutionWait only restores current. The runner must acquire a new
// lease and claim the database fence before it may inspect any execution.
func (s *TurnStore) ReleaseExecutionWait(ctx context.Context, l TurnLease, messageID string) error {
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return mapTurnErr(err)
	}
	_, err = status(s.run(ctx, l.TurnKey, releaseExecutionWait, messageID, l.Token, messageID, member, uuid.NewV4().String()))
	return err
}
