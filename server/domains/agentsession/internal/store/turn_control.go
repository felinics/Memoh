package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"strconv"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const target = `
local current = redis.call("HGET", state, "current")
local target = current or redis.call("LINDEX", controls, 0)
`

const settleControl = `
if redis.call("HEXISTS", receipt, "expected") == 0 then
  local exp = (not current and redis.call("LINDEX", controls, 1)) or "0"
  redis.call("HSET", receipt, "expected", exp)
end
redis.call("HSET", state, "version", ARGV[3])
`

const storeResult = `
local ttl = ARGV[7]
redis.call("HSET", receipt, "clock", ARGV[4], "code", ARGV[5], "notice", ARGV[6])
redis.call("EXPIRE", receipt, ttl)
`

const removeAdditional = requireLease + `
local current = redis.call("HGET", state, "current")
if not current or redis.call("LINDEX", controls, 0) ~= ARGV[2] then return -1 end
` + settleControl + `
redis.call("LPOP", controls, 3)
`

const priorAdmission = sessionKeys + `
local expected, digest, id = unpack(ARGV)
local previous, original, clock, alias = unpack(redis.call("HMGET", receipt, "expected", "digest", "clock", "alias"))
local conflict = previous and (original ~= digest or previous ~= expected)
local consumed = previous and (clock or alias or redis.call("HGET", state, "current") == id)
`

const inspectBody = `
local current, cancel, phase, version = unpack(redis.call("HMGET", state, "current", "cancel", "phase", "version"))
local pending = redis.call("LRANGE", controls, 0, -1)
if #pending % 3 ~= 0 then return {} end
if cancel == "" or (cancel and not current and #pending == 0) then return {} end
local running = redis.call("PTTL", lease) > 0
if not running and (current or #pending > 0) then phase = false end
local view = {current or "", cancel or "", running and "1" or "", phase or "", version or ""}
for _, value in ipairs(pending) do view[#view + 1] = value end
return view
`

var inspect = rueidis.NewLuaScript(sessionKeys + inspectBody)

var ackAndInspect = rueidis.NewLuaScript(sessionKeys + `
if redis.call("GET", lease) ~= ARGV[1] or redis.call("PTTL", lease) <= 0 then
  return {"-2"}
end
` + target + `
if target ~= ARGV[2] then return {"-1"} end
if redis.call("HEXISTS", receipt, "expected") == 0 then
  local exp = (not current and redis.call("LINDEX", controls, 1)) or "0"
  redis.call("HSET", receipt, "expected", exp)
end
if current then
  refreshTTL(state)
  refreshTTL(controls)
  refreshTTL(receipt)
else
  redis.call("HSET", state, "current", target, "version", ARGV[3])
  redis.call("LPOP", controls, 3)
  refreshTTL(state)
  refreshTTL(controls)
  refreshTTL(receipt)
  notify(state, controls)
end
` + inspectBody)

var sealAndInspect = rueidis.NewLuaScript(sessionKeys + `
if redis.call("GET", lease) ~= ARGV[1] or redis.call("PTTL", lease) <= 0 then
  return {"-2"}
end
if redis.call("HEXISTS", state, "cancel") == 0 then
  redis.call("HSET", state, "closing", "1")
  refreshTTL(state)
end
` + inspectBody)

var readTarget = rueidis.NewLuaScript(sessionKeys + target + `
local cancel = redis.call("HGET", state, "cancel")
if cancel == "" then return {} end
return {target or "", cancel or ""}
`)

var admission = rueidis.NewLuaScript(priorAdmission + `
if conflict then return {} end
if previous then return {consumed and "consumed" or "pending"} end
return {"new", redis.call("HGET", state, "current") or ""}
`)

var enqueue = rueidis.NewLuaScript(priorAdmission + `
if conflict then return -1 end
if previous then return consumed and 0 or 1 end
local payload, nextVersion, owner = unpack(ARGV, 4)
-- Independent producers may append to the same acknowledged turn.
if (redis.call("HGET", state, "current") or "") ~= owner then return -1 end
if redis.call("HEXISTS", state, "cancel") == 1 or redis.call("HEXISTS", state, "closing") == 1 then return -1 end
-- BeginTurn can advance the clock before Ack. Until then the head is exclusive.
local pendingLen = redis.call("LLEN", controls)
if owner == "" then
  if pendingLen > 0 then return -1 end
  local lastClock = tonumber(redis.call("HGET", state, "clock") or "0")
  if (tonumber(expected) or 0) < lastClock then return -1 end
elseif expected == "0" then
  return -1
elseif pendingLen >= ` + maxPendingControlElements + ` then
  return -4
end
redis.call("HSET", state, "version", nextVersion)
refreshTTL(state)
redis.call("HSET", receipt, "expected", expected, "digest", digest)
refreshTTL(receipt)
redis.call("RPUSH", controls, id, expected, payload)
refreshTTL(controls)
notify(state, controls)
return 1
`)

// The head can only become current (Ack) or be settled (Finish). The reason
// belongs to that same target, not to the worker holding its lease.
var cancel = rueidis.NewLuaScript(sessionKeys + target + `
if target ~= ARGV[1] and (not current or redis.call("HGET", receipt, "alias") ~= current) then
  return ""
end
local previous = redis.call("HGET", state, "cancel")
if previous then return previous end
if redis.call("HEXISTS", state, "closing") == 1 then return "" end
redis.call("HSET", state, "cancel", ARGV[2])
refreshTTL(state)
refreshTTL(controls)
refreshTTL(receipt)
notify(state, controls)
return ARGV[2]
`)

var ack = rueidis.NewLuaScript(requireLease + target + `
if target ~= ARGV[2] then return -1 end
if redis.call("HEXISTS", receipt, "expected") == 0 then
  local exp = (not current and redis.call("LINDEX", controls, 1)) or "0"
  redis.call("HSET", receipt, "expected", exp)
end
if current then
  refreshTTL(state)
  refreshTTL(controls)
  refreshTTL(receipt)
  return 1
end
redis.call("HSET", state, "current", target, "version", ARGV[3])
redis.call("LPOP", controls, 3)
refreshTTL(state)
refreshTTL(controls)
refreshTTL(receipt)
notify(state, controls)
return 1
`)

var consume = rueidis.NewLuaScript(removeAdditional + storeResult + `
refreshTTL(state)
refreshTTL(controls)
notify(state, controls)
return 1
`)

var join = rueidis.NewLuaScript(removeAdditional + `
redis.call("HSET", receipt, "alias", current)
redis.call("EXPIRE", receipt, ` + aliasRetentionSeconds + `)
refreshTTL(state)
refreshTTL(controls)
notify(state, controls)
return 1
`)

var finish = rueidis.NewLuaScript(requireLease + target + `
if target ~= ARGV[2] then return -1 end
` + settleControl + storeResult + `
local clock = tonumber(ARGV[4]) or 0
local prevClock = tonumber(redis.call("HGET", state, "clock") or "0")
if clock > prevClock then redis.call("HSET", state, "clock", tostring(clock)) end
if not current then redis.call("LPOP", controls, 3) end
redis.call("EXPIRE", stream, ttl)
redis.call("HDEL", state, "current", "cancel", "phase", "closing")
redis.call("DEL", lease)
local more = redis.call("LLEN", controls) > 0
if not more then
  if not current and clock == 0 and ARGV[5] ~= "" then redis.call("HSET", state, "phase", "failed") end
  redis.call("EXPIRE", state, ttl)
else
  refreshTTL(state)
  refreshTTL(controls)
end
notify(state, not current and controls)
return more and 1 or 0
`)

func (c TurnControl) identity() (string, string) {
	digest := sha256.Sum256([]byte(cmp.Or(c.Intent, c.Payload)))
	return strconv.FormatInt(c.ExpectedTurnClock, 10), string(digest[:])
}

func (s *TurnStore) Inspect(ctx context.Context, key TurnKey) (TurnSnapshot, error) {
	fields, err := s.run(ctx, key, inspect, "").AsStrSlice()
	if err != nil {
		return TurnSnapshot{}, mapTurnErr(err)
	}
	return decodeTurnSnapshot(fields)
}

func decodeTurnSnapshot(fields []string) (TurnSnapshot, error) {
	if len(fields) == 1 {
		switch fields[0] {
		case "-1":
			return TurnSnapshot{}, ErrTurnConflict
		case "-2":
			return TurnSnapshot{}, ErrTurnLeaseLost
		}
	}
	const header, stride = 5, 3
	if len(fields) < header || (len(fields)-header)%stride != 0 {
		return TurnSnapshot{}, mapTurnErr(errReply)
	}
	view := TurnSnapshot{
		MessageID: fields[0],
		Running:   fields[2] == "1",
		Phase:     fields[3],
		Version:   fields[4],
	}
	var err error
	if fields[1] != "" {
		view.Stop, err = decodeStop(fields[1])
		if err != nil {
			return TurnSnapshot{}, mapTurnErr(err)
		}
	}
	for i := header; i < len(fields); i += stride {
		clock, parseErr := strconv.ParseInt(fields[i+1], 10, 64)
		if parseErr != nil {
			return TurnSnapshot{}, mapTurnErr(parseErr)
		}
		view.Pending = append(view.Pending, TurnControl{MessageID: fields[i], ExpectedTurnClock: clock, Payload: fields[i+2]})
	}
	return view, nil
}

// Target reads the current command or unacknowledged head and its stop intent.
func (s *TurnStore) Target(ctx context.Context, key TurnKey) (string, *domain.CompletedFailurePayload, error) {
	fields, err := s.run(ctx, key, readTarget, "").AsStrSlice()
	if err != nil {
		return "", nil, mapTurnErr(err)
	}
	if len(fields) != 2 {
		return "", nil, mapTurnErr(errReply)
	}
	if fields[1] == "" {
		return fields[0], nil, nil
	}
	stop, err := decodeStop(fields[1])
	return fields[0], stop, mapTurnErr(err)
}

// ActiveSessions batches per-session activity checks across Redis Cluster slots via DoMulti.
func (s *TurnStore) ActiveSessions(ctx context.Context, tenant uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	active := make(map[uuid.UUID]bool, len(ids))
	if len(ids) == 0 {
		return active, nil
	}
	if s == nil || s.client == nil {
		return nil, mapTurnErr(redis.ErrClientNotConfigured)
	}
	rc, err := s.client.Raw(ctx)
	if err != nil {
		return nil, mapTurnErr(err)
	}
	cmds := make(rueidis.Commands, 0, 2*len(ids))
	for _, id := range ids {
		state, keyErr := s.stateKey(TurnKey{TenantID: tenant, SessionID: public.SessionIDFromUUID(id)})
		if keyErr != nil {
			return nil, mapTurnErr(keyErr)
		}
		// Query controls before current: Ack moves an active item atomically from
		// controls to current, so LLEN-then-HEXISTS cannot observe a false negative
		// when Ack interleaves between the two pipelined commands.
		cmds = append(cmds,
			rc.B().Llen().Key(state+controlsSuffix).Build(),
			rc.B().Hexists().Key(state).Field("current").Build(),
		)
	}
	replies := rc.DoMulti(ctx, cmds...)
	if len(replies) != len(cmds) {
		return nil, mapTurnErr(errReply)
	}
	for i, id := range ids {
		queueLen, queueErr := replies[2*i].AsInt64()
		if queueErr != nil {
			return nil, mapTurnErr(queueErr)
		}
		hasCurrent, currentErr := replies[2*i+1].AsInt64()
		if currentErr != nil {
			return nil, mapTurnErr(currentErr)
		}
		active[id] = queueLen > 0 || hasCurrent > 0
	}
	return active, nil
}

// CheckAdmission looks up the original intent before reading any mutable
// execution state. A new submission needs no queued message bodies.
func (s *TurnStore) CheckAdmission(ctx context.Context, key TurnKey, c TurnControl) (AdmissionState, error) {
	if c.MessageID == "" || c.ExpectedTurnClock < 0 {
		return AdmissionState{}, ErrTurnConflict
	}
	expected, digest := c.identity()
	fields, err := s.run(ctx, key, admission, c.MessageID, expected, digest, c.MessageID).AsStrSlice()
	if err != nil {
		return AdmissionState{}, mapTurnErr(err)
	}
	switch len(fields) {
	case 0:
		return AdmissionState{}, ErrTurnConflict
	case 1:
		return AdmissionState{Admitted: true, Consumed: fields[0] == "consumed"}, nil
	case 2:
		return AdmissionState{Current: fields[1]}, nil
	default:
		return AdmissionState{}, mapTurnErr(errReply)
	}
}

// AdmitControl reports whether the admitted command still needs a wakeup.
// A concurrent retry may have been consumed since CheckAdmission.
func (s *TurnStore) AdmitControl(ctx context.Context, key TurnKey, owner string, c TurnControl) (bool, error) {
	if c.MessageID == "" || c.ExpectedTurnClock < 0 {
		return false, ErrTurnConflict
	}
	expected, digest := c.identity()
	return status(s.run(ctx, key, enqueue, c.MessageID, expected, digest, c.MessageID, c.Payload, uuid.NewV4().String(), owner))
}

// Cancel resolves joined IDs atomically and preserves the first accepted reason.
func (s *TurnStore) Cancel(ctx context.Context, key TurnKey, messageID string, reason domain.CompletedFailurePayload) error {
	if messageID == "" {
		return ErrTurnConflict
	}
	if err := reason.Validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(reason)
	if err != nil {
		return mapTurnErr(err)
	}
	saved, err := s.run(ctx, key, cancel, messageID, messageID, string(raw)).ToString()
	if err != nil {
		return mapTurnErr(err)
	}
	if saved == "" {
		return ErrTurnConflict
	}
	if saved == string(raw) {
		return nil
	}
	accepted, err := decodeStop(saved)
	if err != nil {
		return mapTurnErr(err)
	}
	if *accepted != reason {
		return ErrTurnConflict
	}
	return nil
}

// Ack removes the committed input but keeps its identity across lease loss.
func (s *TurnStore) Ack(ctx context.Context, l TurnLease, messageID string) error {
	if messageID == "" {
		return ErrTurnConflict
	}
	_, err := status(s.run(ctx, l.TurnKey, ack, messageID, l.Token, messageID, uuid.NewV4().String()))
	return err
}

// AckAndInspect atomically acknowledges messageID and returns the resulting TurnSnapshot in one round-trip.
func (s *TurnStore) AckAndInspect(ctx context.Context, l TurnLease, messageID string) (TurnSnapshot, error) {
	if messageID == "" {
		return TurnSnapshot{}, ErrTurnConflict
	}
	fields, err := s.run(ctx, l.TurnKey, ackAndInspect, messageID, l.Token, messageID, uuid.NewV4().String()).AsStrSlice()
	if err != nil {
		return TurnSnapshot{}, mapTurnErr(err)
	}
	return decodeTurnSnapshot(fields)
}

// SealAndInspect atomically seals the turn against late stops or follow-ups (unless a stop
// intent was already recorded) and returns the resulting TurnSnapshot in one round-trip.
func (s *TurnStore) SealAndInspect(ctx context.Context, l TurnLease) (TurnSnapshot, error) {
	fields, err := s.run(ctx, l.TurnKey, sealAndInspect, "", l.Token).AsStrSlice()
	if err != nil {
		return TurnSnapshot{}, mapTurnErr(err)
	}
	return decodeTurnSnapshot(fields)
}

// Consume settles a separate command without closing the current execution.
func (s *TurnStore) Consume(ctx context.Context, l TurnLease, id string, result TurnResult) error {
	_, err := s.settle(ctx, l, id, result, consume)
	return err
}

// Join binds a committed queue head to the existing stream rather than copying
// its frames. The alias has its own one-day retry window.
func (s *TurnStore) Join(ctx context.Context, l TurnLease, id string) error {
	if id == "" {
		return ErrTurnConflict
	}
	_, err := status(s.run(ctx, l.TurnKey, join, id, l.Token, id, uuid.NewV4().String()))
	return err
}

// Finish can also settle an initialization failure before Ack. Only idle state
// expires quickly; active state carries a finite backstop TTL.
func (s *TurnStore) Finish(ctx context.Context, l TurnLease, messageID string, result TurnResult) (bool, error) {
	return s.settle(ctx, l, messageID, result, finish)
}

func (s *TurnStore) settle(ctx context.Context, l TurnLease, id string, result TurnResult, script *rueidis.Lua) (bool, error) {
	if id == "" {
		return false, ErrTurnConflict
	}
	return status(s.run(ctx, l.TurnKey, script, id, l.Token, id, uuid.NewV4().String(),
		strconv.FormatInt(result.Clock, 10), result.Code, result.Notice, retentionSeconds))
}

func decodeStop(raw string) (*domain.CompletedFailurePayload, error) {
	var reason domain.CompletedFailurePayload
	if err := json.Unmarshal([]byte(raw), &reason, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}
	if err := reason.Validate(); err != nil {
		return nil, err
	}
	return &reason, nil
}
