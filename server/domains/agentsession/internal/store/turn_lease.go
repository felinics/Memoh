package store

import (
	"context"
	"strconv"
	"time"
	"uuid"

	"github.com/redis/rueidis"
)

const (
	// DispatchReady indicates the lease is valid, no cancellation or close seal is active,
	// the queue version matches the caller's mirror, and no pending controls await consumption.
	DispatchReady DispatchCheckStatus = iota + 1
	// DispatchControlsChanged indicates new controls arrived or the queue version advanced.
	DispatchControlsChanged
	// DispatchCancelling indicates an accepted cancellation intent is present on the session.
	DispatchCancelling
	// DispatchLeaseLost indicates the lease expired, changed owner, or the turn is sealed for close.
	DispatchLeaseLost
)

// A grant starts unbound or inherits the retained owner on takeover. Ack
// binds it exactly once. Renewal cannot adopt a different delivery.
const leaseBinding = sessionKeys + `
local function leaseValue(token)
  local id, scope, delivery = unpack(redis.call("HMGET", state, "current", "current_scope", "current_delivery"))
  if not id then return token end
  if not scope or not delivery or delivery == "" then return nil end
  return table.concat({token, scope, id, delivery}, string.char(0))
end
`

const requireLease = leaseBinding + `
if redis.call("GET", lease) ~= leaseValue(ARGV[1]) then return -2 end
local leaseMillis = redis.call("PTTL", lease)
if leaseMillis <= 0 then return -2 end
`

const requireRunning = requireLease + `
if redis.call("HEXISTS", state, "cancel") == 1 then return -3 end
`

// A receipt can succeed even when the following refresh fails. Only the
// original delivery still in the queue can be interrupted by this stop.
const bindCancelCommand = `
local function bindCancelCommand(commandID, raw)
  local cancelled = redis.call("HEXISTS", state, "cancel") == 1
  if not cancelled or commandID == "" or raw == "" then return cancelled end
  for _, item in ipairs(redis.call("LRANGE", controls, 0, -1)) do
    if item == raw then
      redis.call("HSETNX", state, "cancel_command", commandID)
      refreshTTL(state)
      break
    end -- exact delivery only
  end
  return cancelled
end
`

var acquire = rueidis.NewLuaScript(leaseBinding + `
local member = ARGV[2]
if redis.call("PTTL", lease) > 0 then return 0 end
if not hasPendingWork(state, controls) then return 0 end
local value = leaseValue(ARGV[1])
if not value then return -1 end
redis.call("SET", lease, value, "PX", ` + leaseTTLMillis + `)
redis.call("HSET", state, "phase", "running")
redis.call("HDEL", state, "wd_claim")
refreshTTL(state)
refreshTTL(controls)
local attempts = tonumber(redis.call("HGET", state, "wd_attempts") or "0")
local floorDelay = backoffMillis(attempts, ` + defaultBackoffBaseMillis + `, ` + defaultBackoffMaxMillis + `)
syncRecovery(state, lease, controls, recovery, member, floorDelay)
notify(state)
return 1
`)

var (
	// KEYS[4] is the shared bucket recovery ZSET and is intentionally excluded from refreshTTL.
	renew = rueidis.NewLuaScript(requireLease + refreshDeliveryKeys + `
local member = ARGV[2]
redis.call("PEXPIRE", lease, ` + leaseTTLMillis + `)
redis.call("HDEL", state, "wd_claim")
refreshTTL(state)
refreshTTL(controls)
refreshExtraKeys(ARGV)
local attempts = tonumber(redis.call("HGET", state, "wd_attempts") or "0")
local floorDelay = backoffMillis(attempts, ` + defaultBackoffBaseMillis + `, ` + defaultBackoffMaxMillis + `)
syncRecovery(state, lease, controls, recovery, member, floorDelay)
return 1
`)
	verify         = rueidis.NewLuaScript(requireLease + `return leaseMillis`)
	verifyRunning  = rueidis.NewLuaScript(requireRunning + `return 1`)
	verifyDispatch = rueidis.NewLuaScript(requireLease + `
if redis.call("HEXISTS", state, "cancel") == 1 then
  return -3
end
if redis.call("HEXISTS", state, "closing") == 1 then
  return -2
end
local version = redis.call("HGET", state, "version") or "0"
if version ~= ARGV[2] or redis.call("LLEN", controls) > 0 then
  return 2
end
return 1
`)
	notify       = rueidis.NewLuaScript(requireLease + `notify(state) return 1`)
	sealForClose = rueidis.NewLuaScript(requireLease + bindCancelCommand + `
local cancelled = bindCancelCommand(ARGV[2], ARGV[3])
local fresh = 0
if not cancelled and ARGV[4] ~= "true" then
  fresh = redis.call("HSETNX", state, "closing", "1")
  redis.call("HDEL", state, "wd_claim")
  refreshTTL(state)
end
` + snapshotFields + `
view[#view + 1] = tostring(fresh)
return view
`)
	unsealClose = rueidis.NewLuaScript(requireLease + `
redis.call("HDEL", state, "closing", "wd_claim")
refreshTTL(state)
return 1
`)
	setTurnClock = rueidis.NewLuaScript(requireLease + `
local revClock, originClock, turnClock = unpack(ARGV, 2)
redis.call("HSET", state, "active_revert_clock", revClock, "turn_clock", turnClock)
local origNum = tonumber(originClock) or 0
if origNum > 0 then
  redis.call("HSET", state, "origin_turn_clock", originClock)
else
  redis.call("HSETNX", state, "origin_turn_clock", turnClock)
end
refreshTTL(state)
return 1
`)
)

var setPhase = rueidis.NewLuaScript(requireLease + `
if redis.call("HGET", state, "phase") ~= ARGV[2] then
  redis.call("HSET", state, "phase", ARGV[2])
  refreshTTL(state)
  notify(state)
end
return 1
`)

// Only a confirmed idle session can leave the index. Recheck the queue under
// the same lease in case another producer admitted work during the PG read.
var finishIdle = rueidis.NewLuaScript(requireLease + `
if hasPendingWork(state, controls) then return -1 end
` + clearActiveState + `
redis.call("DEL", lease)
redis.call("ZREM", recovery, ARGV[2])
redis.call("EXPIRE", state, ` + retentionSeconds + `)
notify(state)
return 1
`)

// A failed turn must not create fresh River jobs forever for the same input.
// Admission and consumption advance version; a stop changes only cancel.
// An empty queue cannot carry a River wakeup, but the turn may still be open.
var relinquish = rueidis.NewLuaScript(leaseBinding + bindCancelCommand + `
local member = ARGV[3]
if redis.call("GET", lease) ~= leaseValue(ARGV[1]) or redis.call("PTTL", lease) <= 0 then return 0 end
bindCancelCommand(ARGV[4], ARGV[5])
redis.call("DEL", lease)
redis.call("HDEL", state, "phase", "wd_claim")
refreshTTL(state)
refreshTTL(controls)
local floorDelay = 0
if ARGV[2] ~= "true" then
  local attempts = tonumber(redis.call("HGET", state, "wd_attempts") or "0")
  floorDelay = backoffMillis(attempts, ` + defaultBackoffBaseMillis + `, ` + defaultBackoffMaxMillis + `)
end
redis.call("ZADD", recovery, nowMillis() + floorDelay, member)
notify(state)
if not hasPendingWork(state, controls) then return 0 end
if ARGV[2] == "true" then return 1 end
local version, retried = unpack(redis.call("HMGET", state, "version", "retried"))
local target = (version or "0") .. ":" .. redis.call("HEXISTS", state, "cancel")
if retried == target then return 0 end
redis.call("HSET", state, "retried", target)
refreshTTL(state)
return 1
`)

// CancelCommand identifies the dispatched summary and its exact Redis entry.
type CancelCommand struct {
	CommandID string
	Raw       string
}

func (s *TurnStore) Acquire(ctx context.Context, key TurnKey) (TurnLease, bool, error) {
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		return TurnLease{}, false, mapTurnErr(err)
	}
	l := TurnLease{TurnKey: key, Token: uuid.NewV4().String()}
	ok, err := status(s.run(ctx, key, acquire, "", l.Token, member))
	if !ok {
		return TurnLease{}, false, err
	}
	return l, true, nil
}

// Renew extends the lease and backstop TTLs for state, controls, and any active
// or queued message receipts (and the active customer turn stream when provided).
// It never refreshes TTL on the shared bucket recovery ZSET.
func (s *TurnStore) Renew(ctx context.Context, l TurnLease, activeIDs ...string) error {
	return s.renewLease(ctx, l, renewSuffixes(activeIDs), nil)
}

// RenewSnapshot extends both client and system receipts. Only the client
// owner has a stream. A stale mirror cannot extend a replacement delivery.
func (s *TurnStore) RenewSnapshot(ctx context.Context, l TurnLease, view TurnSnapshot) error {
	owner := TurnControl{Scope: view.Scope, MessageID: view.MessageID}
	suffixes := owner.suffixes()
	deliveries := make([]string, len(suffixes), len(suffixes)+len(view.Pending))
	for _, c := range view.Pending {
		if c.Corrupted || c.MessageID == "" {
			continue
		}
		entry, delivery := decodeControl(c.Raw, c.Index, c.Version)
		if entry != c {
			continue
		}
		suffixes = append(suffixes, c.suffixes()[0])
		deliveries = append(deliveries, delivery)
	}
	return s.renewLease(ctx, l, suffixes, deliveries)
}

func (s *TurnStore) renewLease(ctx context.Context, l TurnLease, suffixes, deliveries []string) error {
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return mapTurnErr(err)
	}
	args := append([]string{l.Token, member}, deliveries...)
	_, err = status(s.runSuffixes(ctx, l.TurnKey, renew, suffixes, args...))
	return err
}

// FinishIdle releases an empty lease after a tenant read confirmed no open turn.
func (s *TurnStore) FinishIdle(ctx context.Context, l TurnLease) error {
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return mapTurnErr(err)
	}
	_, err = status(s.run(ctx, l.TurnKey, finishIdle, "", l.Token, member))
	return err
}

// Relinquish keeps the session indexed and reports whether to wake a successor.
// Shutdown transfers work without consuming its one recovery handoff.
func (s *TurnStore) Relinquish(ctx context.Context, l TurnLease, shutdown bool, compact ...CancelCommand) (bool, error) {
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return false, mapTurnErr(err)
	}
	var command CancelCommand
	if len(compact) > 0 {
		command = compact[0]
	}
	return status(s.run(ctx, l.TurnKey, relinquish, "", l.Token, strconv.FormatBool(shutdown), member, command.CommandID, command.Raw))
}

// Verify also permits the current owner to settle a cancelled turn.
func (s *TurnStore) Verify(ctx context.Context, l TurnLease) error {
	_, err := s.VerifyUntil(ctx, l)
	return err
}

// VerifyUntil anchors the remaining lease to the start of the Redis round trip.
// Round down one tick so transport delay and millisecond rounding cannot extend it.
func (s *TurnStore) VerifyUntil(ctx context.Context, l TurnLease) (time.Time, error) {
	start := time.Now()
	ms, err := s.run(ctx, l.TurnKey, verify, "", l.Token).AsInt64()
	if err != nil {
		return time.Time{}, mapTurnErr(err)
	}
	if ms <= 0 {
		return time.Time{}, ErrTurnLeaseLost
	}
	return start.Add(time.Duration(ms-1) * time.Millisecond), nil
}

// VerifyRunning additionally rejects normal execution after a stop request.
func (s *TurnStore) VerifyRunning(ctx context.Context, l TurnLease) error {
	_, err := status(s.run(ctx, l.TurnKey, verifyRunning, "", l.Token))
	return err
}

// VerifyDispatch performs an atomic read-only pre-dispatch check verifying lease ownership,
// absence of cancel or closing flags, mirror version match, and an empty control queue.
func (s *TurnStore) VerifyDispatch(ctx context.Context, l TurnLease, expectedVersion int64) (DispatchCheckStatus, error) {
	n, err := s.run(ctx, l.TurnKey, verifyDispatch, "", l.Token, strconv.FormatInt(expectedVersion, 10)).AsInt64()
	if err != nil {
		return 0, mapTurnErr(err)
	}
	switch n {
	case 1:
		return DispatchReady, nil
	case 2:
		return DispatchControlsChanged, nil
	case -3:
		return DispatchCancelling, nil
	case -2:
		return DispatchLeaseLost, nil
	default:
		return 0, mapTurnErr(errReply)
	}
}

// SealForClose binds an interrupted summary to an accepted stop in the same
// operation that reads the closing snapshot. A handoff without a stop stays open.
func (s *TurnStore) SealForClose(ctx context.Context, l TurnLease, compact CancelCommand, handoff bool) (TurnSnapshot, error) {
	view, _, err := s.snapshot(ctx, l.TurnKey, sealForClose, nil, l.Token, compact.CommandID, compact.Raw, strconv.FormatBool(handoff))
	return view, err
}

// SealStandaloneWrite reports whether this call installed the seal. A stop
// or an inherited seal returns false; a predecessor may already have committed.
func (s *TurnStore) SealStandaloneWrite(ctx context.Context, l TurnLease) (TurnSnapshot, bool, error) {
	return s.snapshot(ctx, l.TurnKey, sealForClose, nil, l.Token, "", "", "false")
}

// UnsealClose reopens admission after claiming an open turn in PostgreSQL
// or after a freshly sealed standalone write is known not to have committed.
func (s *TurnStore) UnsealClose(ctx context.Context, l TurnLease) error {
	_, err := status(s.run(ctx, l.TurnKey, unsealClose, "", l.Token))
	return err
}

// SetTurnClock updates the active execution's revert, optional authoritative origin,
// and current turn clocks in Redis after BeginTurn.
func (s *TurnStore) SetTurnClock(ctx context.Context, l TurnLease, target InternalTurnTarget) error {
	if target.RevertClock < 0 || target.TurnClock < 0 || target.OriginTurnClock < 0 {
		return ErrTurnConflict
	}
	if target.OriginTurnClock > 0 && target.OriginTurnClock > target.TurnClock {
		return ErrTurnConflict
	}
	_, err := status(s.run(
		ctx,
		l.TurnKey,
		setTurnClock,
		"",
		l.Token,
		strconv.FormatInt(target.RevertClock, 10),
		strconv.FormatInt(target.OriginTurnClock, 10),
		strconv.FormatInt(target.TurnClock, 10),
	))
	return err
}

func (s *TurnStore) SetPhase(ctx context.Context, l TurnLease, phase string) error {
	_, err := status(s.run(ctx, l.TurnKey, setPhase, "", l.Token, phase))
	return err
}

// Notify invalidates a committed history head without changing the queue version.
func (s *TurnStore) Notify(ctx context.Context, l TurnLease) error {
	_, err := status(s.run(ctx, l.TurnKey, notify, "", l.Token))
	return err
}

func renewSuffixes(activeIDs []string) []string {
	if len(activeIDs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(activeIDs))
	suffixes := make([]string, 0, len(activeIDs)+1)
	for i, id := range activeIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		suffixes = append(suffixes, ":receipt:"+id)
		if i == 0 {
			suffixes = append(suffixes, ":stream:"+id)
		}
	}
	return suffixes
}
