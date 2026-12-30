package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"strconv"
	"strings"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

// The envelope is one binary-safe list element. Only the routing header is
// delimited; payload bytes are opaque to Redis and may include NULs.
const controlHeader = `
local function parseHeader(entry)
  return string.match(entry, "^([^%z]+)%z([^%z]+)%z([^%z]+)%z(%d+)%z")
end
`

const target = controlHeader + `
local current, scope = unpack(redis.call("HMGET", state, "current", "current_scope"))
local target, delivery, expected = current, redis.call("HGET", state, "current_delivery"), "0"
if not current then
  local head = redis.call("LINDEX", controls, 0) or ""
  scope, target, delivery, expected = parseHeader(head)
end
`

const priorAdmission = sessionKeys + `
local expected, digest, id, scope = unpack(ARGV)
local previous, original, clock, alias = unpack(redis.call("HMGET", receipt, "expected", "digest", "clock", "alias"))
local conflict = previous and (original ~= digest or previous ~= expected)
local current, ownerScope = unpack(redis.call("HMGET", state, "current", "current_scope"))
local consumed = previous and (clock or alias or (current == id and ownerScope == scope))
`

const cancelFields = `"cancel", "cancel_target", "cancel_id", "cancel_scope", "cancel_command"`

const clearActiveState = `
redis.call("HDEL", state,
  "current", "current_scope", "current_delivery", "current_stream_mismatched",
  ` + cancelFields + `,
  "active_revert_clock", "origin_turn_clock", "turn_clock",
  "phase", "closing", "wd_attempts", "wd_claim",
  "stream_start_commit_index"
)
`

const advanceSettlementClock = `
local prevRev = tonumber(redis.call("HGET", state, "revert_clock") or "0")
local prevClock = tonumber(redis.call("HGET", state, "clock") or "0")
if rev > prevRev then
  redis.call("HSET", state, "revert_clock", tostring(rev), "clock", tostring(clock))
elseif rev == prevRev and clock > prevClock then
  redis.call("HSET", state, "clock", tostring(clock))
end
`

// An expired receipt may be recreated. An existing receipt must still be
// pending and identify the same delivery before any effect can be applied.
const receiptDelivery = `
local function checkDelivery(key, delivery)
  local admitted, clock, alias = unpack(redis.call("HMGET", key, "delivery", "clock", "alias"))
  if not admitted and redis.call("EXISTS", key) == 0 then return "missing" end
  if admitted and admitted == delivery and not clock and not alias then return "matched" end
  return "mismatch"
end
`

// A replaced receipt may expire before the next write or lease takeover.
// Only a fenced writer can record the mismatch, and only for the current owner.
const ownerDelivery = streamDelivery + `
local function ownerMismatch(key, streamKey, delivery)
  if redis.call("HGET", state, "current_stream_mismatched") == "1" then return true end
  if matchesDelivery(key, streamKey, delivery) then return false end
  redis.call("HSET", state, "current_stream_mismatched", "1")
  notify(state)
  return true
end
`

// The current receipt precedes its stream in KEYS. Skip both on mismatch,
// without starving queued receipts that share the same lease or claim.
const refreshDeliveryKeys = ownerDelivery + `
local function refreshExtraKeys(renewArgs)
  local id, scope, delivery = unpack(redis.call("HMGET", state, "current", "current_scope", "current_delivery"))
  local ownerReceipt, ownerStream, foreignStream
  if id then
    ownerReceipt = state .. (scope == "system" and ":system-receipt:" or ":receipt:") .. id
    if scope == "client" then ownerStream = state .. ":stream:" .. id end -- no system stream
  end
  for i = 5, #KEYS do
    local key = KEYS[i]
    -- Snapshot heartbeats pair KEYS[5:] with ARGV[3:] after token and member.
    local queued = renewArgs and renewArgs[i - 2]
    local pairedStream = KEYS[i + 1] == ownerStream and KEYS[i + 1]
    if key == ownerReceipt and ownerMismatch(key, pairedStream, delivery) then
      foreignStream = ownerStream
    elseif key ~= foreignStream and (not queued or queued == "" or checkDelivery(key, queued) == "matched") then
      refreshTTL(key)
    end -- keep pending work alive
  end -- per-session keys only
end
`

// An exact entry can be removed without moving its neighbors, even when two
// malformed records have identical bytes. Check every fence before writing.
const exactControl = requireLease + exactEntry

const exactEntry = receiptDelivery + `
local member, version, index, raw, scope, id, delivery, expected, damaged = unpack(ARGV, 2)
if (redis.call("HGET", state, "version") or "0") ~= version or
   tonumber(index) < 0 or redis.call("LINDEX", controls, index) ~= raw then return -1 end
local current, ownerScope = unpack(redis.call("HMGET", state, "current", "current_scope"))
local ownership = "mismatch"
if receipt and delivery ~= "" and not (current == id and ownerScope == scope) then
  ownership = checkDelivery(receipt, delivery)
end
if damaged == "mismatch" and ownership ~= "mismatch" then return -1 end
local function removeEntry()
  redis.call("HINCRBY", state, "version", 1)
  if index == "0" then
    redis.call("LPOP", controls)
  else
    local marker = "ack:" .. index
    while redis.call("LPOS", controls, marker) do marker = marker .. ":" end
    redis.call("LSET", controls, index, marker)
    redis.call("LREM", controls, 1, marker)
  end -- indexed removal
end
`

const afterRemoval = `
redis.call("HDEL", state, "wd_attempts", "wd_claim")
refreshTTL(state)
refreshTTL(controls)
syncRecovery(state, lease, controls, recovery, member, 0)
notify(state, controls)
`

const snapshotFields = `
local current, cancel, phase, version, cancelID, cancelTarget, scope, cancelScope, cancelCommand,
  activeRevert, originTurn, activeTurn = unpack(
  redis.call("HMGET", state, "current", "cancel", "phase", "version", "cancel_id", "cancel_target",
    "current_scope", "cancel_scope", "cancel_command", "active_revert_clock", "origin_turn_clock", "turn_clock")
)
local pending = redis.call("LRANGE", controls, 0, -1)
if cancel == "" then return {} end
local running = redis.call("PTTL", lease) > 0
if not running and (current or #pending > 0 or cancel) then phase = false end
local view = {
  current or "",
  cancel or "",
  running and "1" or "",
  phase or "",
  version or "0",
  cancelID or "",
  cancelTarget or "",
  scope or "client",
  cancelScope or "client",
  cancelCommand or "",
  activeRevert or "",
  originTurn or "",
  activeTurn or "",
}
for _, value in ipairs(pending) do view[#view + 1] = value end
`

const readSnapshot = snapshotFields + `return view`

const rejectedInputPhase = "input_failed"

const consumeEntry = `
local invalid = damaged == "envelope" or ARGV[12] == "` + public.CodeInvalidPayload + `"
if not invalid and ownership == "mismatch" then return -5 end
removeEntry()
-- A damaged ID alone cannot authorize writing a receipt, including a new one.
if ownership == "matched" or (ownership == "missing" and not invalid) then
  redis.call("HSETNX", receipt, "expected", expected)
  if ownership == "missing" and scope == "system" then
    redis.call("HSET", receipt, "delivery", delivery, "digest", ARGV[14])
  end
  redis.call("HSET", receipt, "clock", ARGV[11], "code", ARGV[12], "notice", ARGV[13])
  redis.call("EXPIRE", receipt, ` + retentionSeconds + `)
end
`

// Releasing a delivery does not prove the preceding PG turn is closed.
// Keep its published clocks and a due index entry even with an empty queue.
const indexOpenTurn = `
redis.call("ZADD", recovery, nowMillis(), member)
`

const releaseIndexed = `
redis.call("HDEL", state, "phase", "closing", "wd_attempts", "wd_claim")
redis.call("DEL", lease)
refreshTTL(state)
refreshTTL(controls)
notify(state, controls)
`

var inspect = rueidis.NewLuaScript(sessionKeys + readSnapshot)

// removePendingInput withdraws one unconsumed queued client control matching exact raw bytes.
//
//nolint:dupword // Lua block terminators repeat "end" on adjacent lines.
var removePendingInput = rueidis.NewLuaScript(sessionKeys + controlHeader + `
local targetID, expectedRaw, member = unpack(ARGV)
local current, ownerScope = unpack(redis.call("HMGET", state, "current", "current_scope"))
if current == targetID and (ownerScope or "client") == "client" then
  return 0
end
local pending = redis.call("LRANGE", controls, 0, -1)
for i, entry in ipairs(pending) do
  if entry == expectedRaw then
    local scope, id = parseHeader(entry)
    if scope == "client" and id == targetID then
      redis.call("HINCRBY", state, "version", 1)
      if i == 1 then
        redis.call("LPOP", controls)
      else
        local marker = "withdraw:" .. tostring(i - 1)
        while redis.call("LPOS", controls, marker) do marker = marker .. ":" end
        redis.call("LSET", controls, i - 1, marker)
        redis.call("LREM", controls, 1, marker)
      end
      if receipt then
        redis.call("HSET", receipt, "clock", "0", "code", "rpc.canceled", "notice", "")
        redis.call("EXPIRE", receipt, ` + retentionSeconds + `)
      end
      redis.call("HDEL", state, "wd_attempts", "wd_claim")
      refreshTTL(state)
      refreshTTL(controls)
      syncRecovery(state, lease, controls, recovery, member, 0)
      notify(state, controls)
      return 1
    end
  end
end
return 0
`)

// Receipt keys are learned from the snapshot and declared explicitly for
// Cluster. Never attach a newer receipt's status to an older queue entry.
var verifyDeliveries = rueidis.NewLuaScript(sessionKeys + receiptDelivery + `
if (redis.call("HGET", state, "version") or "0") ~= ARGV[1] then return {} end
local result = {}
for i = 5, #KEYS do
  local index, raw, delivery = unpack(ARGV, 2 + (i - 5) * 3, 4 + (i - 5) * 3)
  if redis.call("LINDEX", controls, index) ~= raw then return {} end
  result[#result + 1] = checkDelivery(KEYS[i], delivery)
end
return result
`)

var admission = rueidis.NewLuaScript(priorAdmission + `
if conflict and not (scope == "client" and ARGV[5] == "true" and original == digest) then return {} end
if previous then return {consumed and "consumed" or "pending"} end
return {"new", current or ""}
`)

var enqueue = rueidis.NewLuaScript(priorAdmission + controlHeader + `
if conflict then return -1 end
local raw, delivery, owner, member, limit, independent = unpack(ARGV, 5)
if consumed then return 0 end
if independent == "true" then
  -- A producer retry must not duplicate a surviving delivery after receipt eviction.
  -- Conversely, a pending receipt alone cannot wake a worker after queue loss.
  if current == id and ownerScope == scope then return 0 end
  for _, entry in ipairs(redis.call("LRANGE", controls, 0, -1)) do
    local queuedScope, queuedID, queuedDelivery, queuedExpected = parseHeader(entry)
    if queuedScope == scope and queuedID == id then
      local originalRaw = table.concat({scope, id, queuedDelivery, expected, ARGV[11]}, string.char(0))
      if queuedExpected ~= expected or entry ~= originalRaw then return -1 end
      if redis.call("EXISTS", receipt) == 1 then
        if not previous or redis.call("HGET", receipt, "delivery") ~= queuedDelivery then return -1 end
      else
        redis.call("HSET", receipt, "expected", expected, "digest", digest, "delivery", queuedDelivery)
      end
      refreshTTL(receipt)
      refreshTTL(state)
      refreshTTL(controls)
      redis.call("ZADD", recovery, "NX", nowMillis(), member)
      return 1
    end -- same system delivery
  end
  if not previous and redis.call("EXISTS", receipt) == 1 then return -1 end
elseif previous then
  redis.call("ZADD", recovery, "NX", nowMillis(), member)
  return 1
end
-- Independent producers may append to the same acknowledged turn.
if redis.call("HEXISTS", state, "cancel") == 1 or redis.call("HEXISTS", state, "closing") == 1 then return -1 end
-- BeginTurn can advance the clock before Ack. Until then the head is exclusive.
local pendingLen = redis.call("LLEN", controls)
if independent ~= "true" and ((current or "") ~= owner or (current == id and ownerScope == scope)) then return -1 end
if independent == "true" then
  if pendingLen >= tonumber(limit) then return -4 end
elseif owner == "" then
  if pendingLen > 0 then return -1 end
  local lastClock = tonumber(redis.call("HGET", state, "clock") or "0")
  if (tonumber(expected) or 0) < lastClock then return -1 end
elseif expected == "0" then
  return -1
elseif pendingLen >= tonumber(limit) then
  return -4
end
redis.call("HINCRBY", state, "version", 1)
redis.call("HDEL", state, "wd_attempts", "wd_claim")
refreshTTL(state)
redis.call("HSET", receipt, "expected", expected, "digest", digest, "delivery", delivery)
refreshTTL(receipt)
redis.call("RPUSH", controls, raw)
refreshTTL(controls)
syncRecovery(state, lease, controls, recovery, member, 0)
notify(state, controls)
return 1
`)

// The head can only become current (Ack) or be settled (Finish). The reason
// and bound stopID belong to that same target, not to the worker holding its lease.
var cancel = rueidis.NewLuaScript(sessionKeys + target + ownerDelivery + `
local reqID, rawReason, stopID, member = unpack(ARGV)
if target ~= reqID and (not current or scope ~= "client" or redis.call("HGET", receipt, "alias") ~= current) then
  return {"conflict"}
end
local previous, prevID = unpack(redis.call("HMGET", state, "cancel", "cancel_id"))
if previous then
  redis.call("ZADD", recovery, "NX", nowMillis(), member)
  return {"existing", previous, prevID or ""}
end
if redis.call("HEXISTS", state, "closing") == 1 then return {"conflict"} end
redis.call("HSET", state,
  "cancel", rawReason,
  "cancel_id", stopID,
  "cancel_target", target, "cancel_scope", scope
)
redis.call("HDEL", state, "wd_attempts", "wd_claim")
refreshTTL(state)
refreshTTL(controls)
if scope == "client" and (target ~= reqID or
   (current and not ownerMismatch(receipt, stream, delivery)) or
   (not current and checkDelivery(receipt, delivery) ~= "mismatch")) then
  refreshTTL(receipt)
end
syncRecovery(state, lease, controls, recovery, member, 0)
notify(state, controls)
return {"accepted", rawReason, stopID}
`)

// cancelTurn records a target-fenced cancellation for parked or active turns using
// primary-DB-verified origin and current turn clock bounds. Missing origin identity
// fails closed instead of falling back to zero.
var cancelTurn = rueidis.NewLuaScript(sessionKeys + controlHeader + `
local function cancelFenceOK(reqRevert, reqTurn, observedCurrent, authTurnOpen, authIsSystem, authOriginTurn, authCurrentTurn)
  if authOriginTurn <= 0 or authCurrentTurn < authOriginTurn then
    return false
  end
  if reqTurn < authOriginTurn or reqTurn > authCurrentTurn then
    return false
  end
  local current, lastClockStr, lastRevertStr, activeRevertStr, originTurnStr, activeTurnStr = unpack(
    redis.call("HMGET", state, "current", "clock", "revert_clock", "active_revert_clock", "origin_turn_clock", "turn_clock")
  )
  local curID = current or ""
  -- A customer Ack may have raced the caller's empty snapshot. Require a
  -- fresh owner observation before binding a stop that must survive takeover.
  if authTurnOpen == "1" and authIsSystem == "0" and observedCurrent == "" then
    return false
  end
  if observedCurrent ~= "" and curID ~= observedCurrent then
    return false
  end
  local lastRevert = tonumber(lastRevertStr or "0") or 0
  local lastClock = tonumber(lastClockStr or "0") or 0
  if curID ~= "" then
    local internalCur = redis.call("HGET", state, "current_scope") == "system"
    if authTurnOpen == "1" and internalCur ~= (authIsSystem == "1") then return false end
    if activeRevertStr and activeRevertStr ~= "" and reqRevert ~= (tonumber(activeRevertStr) or -1) then
      return false
    end
    if originTurnStr and originTurnStr ~= "" then
      local origTurn = tonumber(originTurnStr) or 0
      local curTurn = tonumber(activeTurnStr or originTurnStr) or 0
      if origTurn <= 0 or curTurn < origTurn then
        return false
      end
      if authTurnOpen == "1" and authIsSystem == "0" and not internalCur and observedCurrent == curID and authCurrentTurn >= curTurn then
        return reqTurn == authCurrentTurn
      end
      if authTurnOpen == "1" and authOriginTurn == origTurn and authCurrentTurn > curTurn then
        curTurn = authCurrentTurn
      end
      return reqTurn >= origTurn and reqTurn <= curTurn
    end -- origin_turn_clock fence
    if activeTurnStr and activeTurnStr ~= "" then
      local curTurn = tonumber(activeTurnStr) or 0
      if curTurn <= 0 then
        return false
      end
      if internalCur then
        return authTurnOpen == "1" and authIsSystem == "1" and observedCurrent == curID and authCurrentTurn >= curTurn
      end
      return reqTurn == curTurn or (authTurnOpen == "1" and authIsSystem == "0" and observedCurrent == curID and reqTurn == authCurrentTurn)
    end -- active turn_clock fence
    if observedCurrent == "" then
      return false
    end
    if internalCur then
      return authTurnOpen == "1" and authIsSystem == "1"
    end
    if authTurnOpen ~= "1" or authIsSystem ~= "0" or reqTurn ~= authCurrentTurn then
      return false
    end
    return reqRevert > lastRevert or (reqRevert == lastRevert and reqTurn > lastClock)
  end -- active current branch
  if reqRevert < lastRevert or (reqRevert == lastRevert and reqTurn < lastClock) then
    return false
  end
  local head = redis.call("LINDEX", controls, 0)
  if head and parseHeader(head) ~= "system" then
    return false
  end
  if authTurnOpen == "1" then
    return authIsSystem == "1"
  end
  return reqTurn == authCurrentTurn
end

local reqRevert = tonumber(ARGV[1])
local reqTurn = tonumber(ARGV[2])
local stopID = ARGV[3]
local rawReason = ARGV[4]
local targetTag = ARGV[5]
local observedCurrent = ARGV[6] or ""
local authTurnOpen = ARGV[7] or "0"
local authIsSystem = ARGV[8] or "0"
local authOriginTurn = tonumber(ARGV[9] or "0") or 0
local authCurrentTurn = tonumber(ARGV[10] or "0") or 0
local member = ARGV[11]

local prevCancel, prevTarget, prevID = unpack(redis.call("HMGET", state, "cancel", "cancel_target", "cancel_id"))
if prevCancel then
  if not prevTarget or string.match(prevTarget, "^([^%z]+)%z") ~= targetTag then return {"conflict"} end
  redis.call("ZADD", recovery, "NX", nowMillis(), member)
  return {"existing", prevCancel, prevID or ""}
end
if redis.call("HEXISTS", state, "closing") == 1 then
  return {"conflict"}
end
if not cancelFenceOK(reqRevert, reqTurn, observedCurrent, authTurnOpen, authIsSystem, authOriginTurn, authCurrentTurn) then
  return {"conflict"}
end
-- Message IDs cannot contain NUL. Keep the target and optional customer binding
-- in one field so both the runner and watchdog compare the same identity.
local messageID, scope = "", "system"
if authTurnOpen == "1" and authIsSystem == "0" then
  messageID, scope = observedCurrent, "client"
end
redis.call("HSET", state,
  "cancel", rawReason,
  "cancel_target", targetTag .. string.char(0) .. messageID,
  "cancel_id", stopID,
  "cancel_scope", scope
)
redis.call("HDEL", state, "wd_attempts", "wd_claim")
refreshTTL(state)
refreshTTL(controls)
syncRecovery(state, lease, controls, recovery, member, 0)
notify(state, controls)
return {"accepted", rawReason, stopID}
`)

// The wakeup receipt belongs to the producer. Its delivery also binds the
// independent system owner to this grant, without creating a client stream.
var ackInternal = rueidis.NewLuaScript(requireLease + `
-- A lost reply can be retried without acknowledging anything in the new queue.
if redis.call("HGET", state, "current") == ARGV[11] then
  local scope, delivery, rev, origin, turn = unpack(redis.call("HMGET", state,
    "current_scope", "current_delivery", "active_revert_clock", "origin_turn_clock", "turn_clock"))
  if scope ~= "system" or delivery ~= ARGV[8] or rev ~= ARGV[12] or origin ~= ARGV[13] or turn ~= ARGV[14] then return -1 end
  local saved, clock, digest = unpack(redis.call("HMGET", receipt, "delivery", "clock", "digest"))
  if saved ~= delivery or clock ~= "0" or digest ~= ARGV[15] then return -1 end
  return 1
end
` + exactEntry + `
local ownerID, revClock, originTurnClock, turnClock, digest = unpack(ARGV, 11)
if current or index ~= "0" or scope ~= "system" then return -1 end
if ownership == "mismatch" then return -5 end
if redis.call("HEXISTS", state, "cancel") == 1 and redis.call("HGET", state, "cancel_scope") ~= scope then return -3 end
removeEntry()
redis.call("HSET", receipt, "expected", expected, "delivery", delivery, "digest", digest,
  "clock", "0", "code", "", "notice", "")
redis.call("EXPIRE", receipt, ` + retentionSeconds + `)
redis.call("HSET", state,
  "current", ownerID, "current_scope", scope, "current_delivery", delivery,
  "active_revert_clock", revClock,
  "origin_turn_clock", originTurnClock,
  "turn_clock", turnClock
)
redis.call("SET", lease, leaseValue(ARGV[1]), "KEEPTTL")
` + afterRemoval + `return 1`)

// A deferred control returns to its durable producer. A stale control is
// consumed. Both leave an independent cancellation with the current lease.
var releaseSystem = rueidis.NewLuaScript(exactControl + `
local expectedCurrent, digest, retry, code = unpack(ARGV, 11)
if scope ~= "system" or index ~= "0" or (current or "") ~= expectedCurrent then return -1 end
if retry == "true" then
  if ownership == "mismatch" then return -1 end
  if ownership == "matched" then
    local prevExp, prevDigest = unpack(redis.call("HMGET", receipt, "expected", "digest"))
    if prevExp ~= expected or prevDigest ~= digest then return -1 end -- never delete a conflicting receipt
  end
  removeEntry()
  redis.call("DEL", receipt)
else
  if current then return -1 end
  if ownership == "mismatch" then return -5 end
  removeEntry()
  redis.call("HSET", receipt, "expected", expected, "delivery", delivery, "digest", digest,
    "clock", "0", "code", code, "notice", "")
  redis.call("EXPIRE", receipt, ` + retentionSeconds + `)
end
local hasCancel = redis.call("HEXISTS", state, "cancel") == 1
local moreControls = redis.call("LLEN", controls) > 0
redis.call("HDEL", state, "wd_attempts", "wd_claim")
if not current then redis.call("HDEL", state, "closing") end
if not current and not hasCancel then
  redis.call("HDEL", state, "phase")
  redis.call("DEL", lease)
  -- No Redis work does not prove that the database turn is closed.
  redis.call("ZADD", recovery, nowMillis(), member)
else
  syncRecovery(state, lease, controls, recovery, member, 0)
end
refreshTTL(state)
refreshTTL(controls)
notify(state, controls)
return (hasCancel and 2 or 0) + (moreControls and 1 or 0)
`)

var ack = rueidis.NewLuaScript(exactControl + `
if current then return -1 end
if ownership == "mismatch" then return -5 end
if redis.call("HEXISTS", state, "cancel") == 1 and
   (redis.call("HGET", state, "cancel_target") ~= id or
    redis.call("HGET", state, "cancel_scope") ~= scope) then return -3 end
removeEntry()
redis.call("HSET", state, "current", id, "current_scope", scope, "current_delivery", delivery)
redis.call("SET", lease, leaseValue(ARGV[1]), "KEEPTTL")
if ARGV[11] ~= "" then redis.call("HSETNX", state, "stream_start_commit_index", ARGV[11]) end
if ARGV[13] ~= "0" then
  redis.call("HSET", state, "active_revert_clock", ARGV[12], "origin_turn_clock", ARGV[13], "turn_clock", ARGV[13])
end
if ownership == "missing" then redis.call("HSET", receipt, "expected", expected, "delivery", delivery) end
refreshTTL(receipt)
` + afterRemoval + readSnapshot)

var join = rueidis.NewLuaScript(exactControl + `
if not current or ownerScope ~= "client" then return -1 end
if ownership == "mismatch" then return -5 end
removeEntry()
redis.call("HSETNX", receipt, "expected", expected)
redis.call("HSET", receipt, "alias", current)
redis.call("EXPIRE", receipt, ` + aliasRetentionSeconds + `)
` + afterRemoval + `return 1`)

var consume = rueidis.NewLuaScript(exactControl + consumeEntry + afterRemoval + `return 1`)

var finishIndependent = rueidis.NewLuaScript(exactControl + `
if current or index ~= "0" then return -1 end
if ownership == "mismatch" then return -5 end
local stopID, commandID = unpack(ARGV, 15)
local cancel, cancelTarget, cancelID, cancelScope, cancelCommand = unpack(redis.call("HMGET", state, ` + cancelFields + `))
-- A turn-targeted stop contains a NUL separator, never a bare message ID.
if stopID == "" then
  if cancel then return -1 end
elseif not cancel or cancel == "" or cancelID ~= stopID or cancelScope ~= scope or
       cancelTarget ~= id or (cancelCommand and cancelCommand ~= commandID) then
  return -1
end
-- Redis does not roll back a script error. Require the recovery write first.
` + indexOpenTurn + consumeEntry + `
if cancel then redis.call("HDEL", state, ` + cancelFields + `) end
` + releaseIndexed + `return hasPendingWork(state, controls) and 1 or 0`)

var finish = rueidis.NewLuaScript(requireLease + target + ownerDelivery + `
if target ~= ARGV[2] or scope ~= ARGV[3] then return -1 end
if current then
  if ARGV[11] ~= "" then return -1 end
elseif (redis.call("HGET", state, "version") or "0") ~= ARGV[10] or
       redis.call("LINDEX", controls, 0) ~= ARGV[11] then
  return -1
end
if not current and checkDelivery(receipt, delivery) == "mismatch" then return -5 end
if ARGV[12] == "true" then return -1 end
local mismatch = current and ownerMismatch(receipt, stream, delivery)
local ttl = ARGV[7]
local member = ARGV[8]
local isInternalTarget = scope == "system"
redis.call("HINCRBY", state, "version", 1)
-- A settled owner may release its grant even if its receipt was replaced.
-- The replacement receipt and stream, including their expiry, are not ours.
if not mismatch then
  redis.call("HSETNX", receipt, "delivery", delivery)
  redis.call("HSETNX", receipt, "expected", expected)
  redis.call("HSET", receipt, "clock", ARGV[4], "code", ARGV[5], "notice", ARGV[6])
  redis.call("EXPIRE", receipt, ttl)
  if not isInternalTarget then redis.call("EXPIRE", stream, ttl) end -- client stream only
end
if not current then redis.call("LPOP", controls) end

-- Finishing an unacknowledged internal recovery control must never erase an
-- independently accepted concurrent cancellation; pop only the control and wake a successor.
if not current and isInternalTarget and redis.call("HEXISTS", state, "cancel") == 1 then
` + indexOpenTurn + releaseIndexed + `
  return 1
end

local clock = tonumber(ARGV[4]) or 0
local rev = tonumber(ARGV[9]) or 0
` + advanceSettlementClock + `
` + clearActiveState + `
redis.call("DEL", lease)
local more = redis.call("LLEN", controls) > 0
if not more then
  if not current and not isInternalTarget and clock == 0 and ARGV[5] ~= "" then redis.call("HSET", state, "phase", ARGV[13]) end
  redis.call("EXPIRE", state, ttl)
  redis.call("ZREM", recovery, member)
else
  refreshTTL(state)
  refreshTTL(controls)
  redis.call("ZADD", recovery, nowMillis(), member)
end
notify(state, (not current or mismatch) and controls)
return more and 1 or 0
`)

var finishCancel = rueidis.NewLuaScript(requireLease + `
local stopID, clockStr, ttl, member, revStr = unpack(ARGV, 2)
local current = redis.call("HGET", state, "current")
if current and current ~= "" then return -1 end
local cancel = redis.call("HGET", state, "cancel")
if not cancel or cancel == "" then return -1 end
if stopID ~= "" and (redis.call("HGET", state, "cancel_id") or "") ~= stopID then
  return -1
end
redis.call("HINCRBY", state, "version", 1)
local clock = tonumber(clockStr) or 0
local rev = tonumber(revStr) or 0
` + advanceSettlementClock + clearActiveState + `
redis.call("DEL", lease)
local more = redis.call("LLEN", controls) > 0
if not more then
  redis.call("EXPIRE", state, ttl)
  redis.call("ZREM", recovery, member)
else
  refreshTTL(state)
  refreshTTL(controls)
  redis.call("ZADD", recovery, nowMillis(), member)
end
notify(state, controls)
return more and 1 or 0
`)

type deferrableControlEnvelope struct {
	Text        string                   `json:"text"`
	Predecessor string                   `json:"predecessor"`
	Command     any                      `json:"command"`
	Settings    any                      `json:"settings"`
	System      *deferrableSystemPayload `json:"system"`
}

type deferrableSystemPayload struct {
	Kind           string `json:"kind"`
	RecoveryResume any    `json:"recovery_resume"`
	EventReady     *struct {
		InstanceID string `json:"instance_id"`
		EventID    string `json:"event_id"`
	} `json:"event_ready"`
	AwaitTimeout *struct {
		InstanceID string `json:"instance_id"`
		Dynamic    bool   `json:"dynamic"`
	} `json:"await_timeout"`
	ScheduleDelivery *struct {
		ScheduleID string `json:"schedule_id"`
		FireSeq    int64  `json:"fire_seq"`
	} `json:"schedule_delivery"`
	SubagentNotification *struct {
		SourceEventID string `json:"source_event_id"`
		Kind          string `json:"kind"`
	} `json:"subagent_notification"`
}

func (c TurnControl) identity() (string, string) {
	digest := sha256.Sum256([]byte(cmp.Or(c.Intent, c.Payload)))
	return strconv.FormatInt(c.ExpectedTurnClock, 10), string(digest[:])
}

func (c TurnControl) validAdmission() bool {
	scope := c.Scope.normalized()
	return (scope == ScopeClient || scope == ScopeSystem) && c.MessageID != "" &&
		!strings.ContainsRune(c.MessageID, 0) && c.ExpectedTurnClock >= 0
}

func (c TurnControl) suffixes() []string {
	if c.MessageID == "" {
		return nil
	}
	if c.Scope == ScopeSystem {
		return []string{":system-receipt:" + c.MessageID}
	}
	return []string{":receipt:" + c.MessageID, ":stream:" + c.MessageID}
}

func (c TurnControl) envelope(expected string) (string, string) {
	delivery := uuid.NewV4().String()
	return strings.Join([]string{string(c.Scope.normalized()), c.MessageID, delivery, expected, c.Payload}, "\x00"), delivery
}

func (s *TurnStore) Inspect(ctx context.Context, key TurnKey) (TurnSnapshot, error) {
	view, _, err := s.snapshot(ctx, key, inspect, nil)
	return view, err
}

func (s *TurnStore) snapshot(ctx context.Context, key TurnKey, script *rueidis.Lua, suffixes []string, args ...string) (TurnSnapshot, bool, error) {
	var fresh bool
	for {
		reply := s.runSuffixes(ctx, key, script, suffixes, args...)
		fields, err := reply.AsStrSlice()
		if err != nil {
			if code, codeErr := reply.AsInt64(); codeErr == nil && code < 0 {
				_, statusErr := status(reply)
				return TurnSnapshot{}, false, statusErr
			}
			return TurnSnapshot{}, false, mapTurnErr(err)
		}
		if script == sealForClose && len(fields) > 0 {
			// A delivery recheck can repeat the script under the same lease.
			fresh = fresh || fields[len(fields)-1] == "1"
			fields = fields[:len(fields)-1]
		}
		view, err := decodeInspect(fields)
		if err != nil || len(view.Pending) == 0 {
			return view, fresh && err == nil, err
		}
		stable, err := s.checkDeliveries(ctx, key, view)
		if err != nil {
			return TurnSnapshot{}, false, err
		}
		if stable {
			return view, fresh, nil
		}
		// Ack already removed the exact entry. Only retry the read if a
		// producer appended between the snapshot and the receipt check.
		if script == ack {
			script, suffixes, args = inspect, nil, nil
		}
	}
}

// Check all pending deliveries before the runner can open a turn or commit
// a follow-up. A concurrent queue mutation requires a fresh snapshot.
func (s *TurnStore) checkDeliveries(ctx context.Context, key TurnKey, view TurnSnapshot) (bool, error) {
	suffixes := make([]string, 0, len(view.Pending))
	args := []string{strconv.FormatInt(view.Version, 10)}
	for i, c := range view.Pending {
		if c.Corrupted {
			continue
		}
		if c.MessageID == view.MessageID && c.Scope == view.Scope {
			view.Pending[i].Corrupted = true
			continue
		}
		_, delivery := decodeControl(c.Raw, i, view.Version)
		suffixes = append(suffixes, c.suffixes()[0])
		args = append(args, strconv.Itoa(i), c.Raw, delivery)
	}
	if len(suffixes) == 0 {
		return true, nil
	}
	states, err := s.runSuffixes(ctx, key, verifyDeliveries, suffixes, args...).AsStrSlice()
	if err != nil {
		return false, mapTurnErr(err)
	}
	if len(states) == 0 {
		return false, nil
	}
	if len(states) != len(suffixes) {
		return false, mapTurnErr(errReply)
	}
	for i, c := range view.Pending {
		if !c.Corrupted {
			view.Pending[i].Corrupted = states[0] == "mismatch"
			states = states[1:]
		}
	}
	return true, nil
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
	cmds := make(rueidis.Commands, 0, 3*len(ids))
	for _, id := range ids {
		state, keyErr := s.stateKey(TurnKey{TenantID: tenant, SessionID: public.SessionIDFromUUID(id)})
		if keyErr != nil {
			return nil, mapTurnErr(keyErr)
		}
		// Query controls before current and cancel so an interleaving Ack cannot
		// produce a false negative between pipelined commands.
		cmds = append(cmds,
			rc.B().Llen().Key(state+controlsSuffix).Build(),
			rc.B().Hexists().Key(state).Field("current").Build(),
			rc.B().Hexists().Key(state).Field("cancel").Build(),
		)
	}
	replies := rc.DoMulti(ctx, cmds...)
	if len(replies) != len(cmds) {
		return nil, mapTurnErr(errReply)
	}
	return decodeActiveSessions(ids, replies)
}

// CheckAdmission looks up the original intent before reading any mutable
// execution state. A new submission needs no queued message bodies.
func (s *TurnStore) CheckAdmission(ctx context.Context, key TurnKey, c TurnControl) (AdmissionState, error) {
	if !c.validAdmission() {
		return AdmissionState{}, ErrTurnConflict
	}
	expected, digest := c.identity()
	fields, err := s.runSuffixes(ctx, key, admission, c.suffixes(), expected, digest, c.MessageID,
		string(c.Scope.normalized()), strconv.FormatBool(c.SessionScoped)).AsStrSlice()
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
	return s.admit(ctx, key, owner, c, false)
}

// AdmitSystemControl appends event and timeout deliveries independently of a
// customer owner. The durable producer retries when cancellation or closing wins.
func (s *TurnStore) AdmitSystemControl(ctx context.Context, key TurnKey, c TurnControl) (bool, error) {
	if c.Scope != ScopeSystem || !IsInternalID(c.MessageID) || c.Payload == "" || c.Intent != "" {
		return false, ErrTurnConflict
	}
	return s.admit(ctx, key, "", c, true)
}

func (s *TurnStore) admit(ctx context.Context, key TurnKey, owner string, c TurnControl, independent bool) (bool, error) {
	if !c.validAdmission() {
		return false, ErrTurnConflict
	}
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		return false, mapTurnErr(err)
	}
	expected, digest := c.identity()
	raw, delivery := c.envelope(expected)
	args := []string{expected, digest, c.MessageID, string(c.Scope.normalized()), raw, delivery, owner, member, strconv.Itoa(maxPendingControls)}
	if independent {
		args = append(args, "true", c.Payload)
	}
	return status(s.runSuffixes(ctx, key, enqueue, c.suffixes(), args...))
}

// Cancel resolves joined IDs atomically, binds a stable stopID on first acceptance,
// and preserves the first accepted reason and stopID across retries.
func (s *TurnStore) Cancel(ctx context.Context, key TurnKey, messageID string, reason domain.CompletedFailurePayload) error {
	if messageID == "" {
		return ErrTurnConflict
	}
	if err := reason.Validate(); err != nil {
		return err
	}
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		return mapTurnErr(err)
	}
	stopID := strings.TrimSpace(reason.StopCommandID)
	if stopID == "" {
		stopID = messageCancelTargetPrefix + uuid.NewV7().String()
	}
	raw, err := json.Marshal(reason)
	if err != nil {
		return mapTurnErr(err)
	}
	reply, err := s.run(ctx, key, cancel, messageID, messageID, string(raw), stopID, member).AsStrSlice()
	if err != nil {
		return mapTurnErr(err)
	}
	return verifyCancelReply(reply, reason)
}

// RemovePendingInput removes an unconsumed queued client entry matching exact raw bytes.
func (s *TurnStore) RemovePendingInput(ctx context.Context, key TurnKey, entry TurnControl) (bool, error) {
	if entry.Scope.normalized() != ScopeClient || entry.MessageID == "" || entry.Raw == "" {
		return false, ErrTurnConflict
	}
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		return false, mapTurnErr(err)
	}
	n, err := s.runSuffixes(ctx, key, removePendingInput, entry.suffixes(), entry.MessageID, entry.Raw, member).AsInt64()
	if err != nil {
		return false, mapTurnErr(err)
	}
	return n == 1, nil
}

// AckAndInspect promotes the exact opening delivery, publishes the optional
// active turn clock and returns the resulting queue in the same script.
func (s *TurnStore) AckAndInspect(ctx context.Context, l TurnLease, c TurnControl, startCommitIndex int64, targets ...TurnTarget) (TurnSnapshot, error) {
	args, err := controlArgs(l, c, false)
	if err != nil {
		return TurnSnapshot{}, err
	}
	var target TurnTarget
	if len(targets) != 0 {
		target = targets[0]
		if len(targets) != 1 || target.RevertClock < 0 || target.TurnClock < 0 {
			return TurnSnapshot{}, ErrTurnConflict
		}
	}
	streamStart := ""
	if c.Scope == ScopeClient && startCommitIndex >= 0 {
		streamStart = strconv.FormatInt(startCommitIndex, 10)
	}
	args = append(args, streamStart, strconv.FormatInt(target.RevertClock, 10), strconv.FormatInt(target.TurnClock, 10))
	view, _, err := s.snapshot(ctx, l.TurnKey, ack, c.suffixes(), args...)
	return view, err
}

// CancelTurn records a target-fenced cancellation for a parked or active turn using the
// primary-DB-verified TurnCancelAuth fence. Missing origin identity fails closed.
func (s *TurnStore) CancelTurn(
	ctx context.Context,
	key TurnKey,
	target TurnTarget,
	auth TurnCancelAuth,
	stopID string,
	reason domain.CompletedFailurePayload,
) error {
	if target.RevertClock < 0 || target.TurnClock < 1 || strings.TrimSpace(stopID) == "" {
		return ErrTurnConflict
	}
	if auth.OriginTurnClock < 1 || auth.CurrentTurnClock < auth.OriginTurnClock {
		return ErrTurnConflict
	}
	if target.TurnClock < auth.OriginTurnClock || target.TurnClock > auth.CurrentTurnClock {
		return ErrTurnConflict
	}
	if reason.StopCommandID != "" && reason.StopCommandID != stopID {
		return ErrTurnConflict
	}
	reason.StopCommandID = stopID
	if err := reason.Validate(); err != nil {
		return err
	}
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		return mapTurnErr(err)
	}
	raw, err := json.Marshal(reason)
	if err != nil {
		return mapTurnErr(err)
	}
	revStr := strconv.FormatInt(target.RevertClock, 10)
	turnStr := strconv.FormatInt(target.TurnClock, 10)
	targetTag := turnCancelTargetPrefix + revStr + ":" + turnStr
	turnOpenFlag := boolFlag(auth.TurnOpen)
	isSystemFlag := boolFlag(auth.IsSystemTurn)
	reply, err := s.run(
		ctx,
		key,
		cancelTurn,
		"",
		revStr,
		turnStr,
		stopID,
		string(raw),
		targetTag,
		auth.ObservedCurrent,
		turnOpenFlag,
		isSystemFlag,
		strconv.FormatInt(auth.OriginTurnClock, 10),
		strconv.FormatInt(auth.CurrentTurnClock, 10),
		member,
	).AsStrSlice()
	if err != nil {
		return mapTurnErr(err)
	}
	return verifyCancelReply(reply, reason)
}

// AckInternal atomically promotes a queued internal system control head to a stable
// non-customer-UUID internal execution owner ("sys:<uuid>") in state.current using
// the primary-DB authoritative OriginTurnClock (never guessing from expired Redis state).
func (s *TurnStore) AckInternal(ctx context.Context, l TurnLease, c TurnControl, ownerID string, target InternalTurnTarget) error {
	if c.Scope != ScopeSystem || c.Index != 0 || c.Corrupted || !IsInternalID(c.MessageID) || !IsInternalID(ownerID) || strings.ContainsRune(ownerID, 0) ||
		c.MessageID == ownerID || target.RevertClock < 0 || target.OriginTurnClock <= 0 || target.TurnClock < target.OriginTurnClock {
		return ErrTurnConflict
	}
	args, err := controlArgs(l, c, false)
	if err != nil {
		return err
	}
	_, digest := c.identity()
	args = append(args, ownerID,
		strconv.FormatInt(target.RevertClock, 10),
		strconv.FormatInt(target.OriginTurnClock, 10),
		strconv.FormatInt(target.TurnClock, 10), digest)
	_, err = status(s.runSuffixes(ctx, l.TurnKey, ackInternal, c.suffixes(), args...))
	return err
}

// ReleaseSilent pops a stale or invalid unacknowledged internal system control head
// and marks its receipt permanently consumed without clearing an independent cancellation.
func (s *TurnStore) ReleaseSilent(ctx context.Context, l TurnLease, c TurnControl, code string) (SilentReleaseResult, error) {
	return s.releaseSystem(ctx, l, c, "", false, code)
}

func (s *TurnStore) releaseSystem(ctx context.Context, l TurnLease, c TurnControl, current string, retry bool, code string) (SilentReleaseResult, error) {
	if c.Scope != ScopeSystem || !IsInternalID(c.MessageID) {
		return SilentReleaseResult{}, ErrTurnConflict
	}
	args, err := controlArgs(l, c, false)
	if err != nil {
		return SilentReleaseResult{}, err
	}
	_, digest := c.identity()
	reply := s.runSuffixes(ctx, l.TurnKey, releaseSystem, c.suffixes(), append(args, current, digest, strconv.FormatBool(retry), code)...)
	n, err := reply.AsInt64()
	if err != nil {
		return SilentReleaseResult{}, mapTurnErr(err)
	}
	if n < 0 || n > 3 {
		_, err = status(reply)
		return SilentReleaseResult{}, err
	}
	return SilentReleaseResult{MoreWork: n&1 != 0, CancelPending: n&2 != 0}, nil
}

// DeferSystemControl removes the exact retryable delivery and its pending
// receipt so the producer can redeliver the same control ID later.
func (s *TurnStore) DeferSystemControl(ctx context.Context, l TurnLease, params DeferSystemControlParams) (DeferSystemControlResult, error) {
	if !isDeferrableSystemControl(params.Control, params.RetryTimer) {
		return DeferSystemControlResult{}, ErrTurnConflict
	}
	result, err := s.releaseSystem(ctx, l, params.Control, params.ExpectedCurrent, true, "")
	return DeferSystemControlResult(result), err
}

// Consume settles a separate command, including a damaged entry without an active owner.
func (s *TurnStore) Consume(ctx context.Context, l TurnLease, c TurnControl, result TurnResult) error {
	return s.removeControl(ctx, l, c, consume, c.resultArgs(result)...)
}

func (c TurnControl) resultArgs(result TurnResult) []string {
	var digest string
	if c.Scope == ScopeSystem {
		_, digest = c.identity()
	}
	return []string{strconv.FormatInt(result.Clock, 10), result.Code, result.Notice, digest}
}

// FinishIndependent settles an exact unacknowledged head without retiring
// the open turn's recovery entry. An empty stopID requires no pending stop.
// The result reports whether another delivery needs a wakeup.
func (s *TurnStore) FinishIndependent(ctx context.Context, l TurnLease, c TurnControl, result TurnResult, stopID string) (bool, error) {
	args, err := controlArgs(l, c, false)
	if err != nil {
		return false, err
	}
	args = append(args, c.resultArgs(result)...)
	args = append(args, stopID, domain.ControlSourceID(c.MessageID))
	return status(s.runSuffixes(ctx, l.TurnKey, finishIndependent, c.suffixes(), args...))
}

// Join binds a committed client control to the existing stream rather than copying
// its frames. The alias has its own one-day retry window.
func (s *TurnStore) Join(ctx context.Context, l TurnLease, c TurnControl) error {
	if c.Scope.normalized() != ScopeClient {
		return ErrTurnConflict
	}
	return s.removeControl(ctx, l, c, join)
}

func (s *TurnStore) removeControl(ctx context.Context, l TurnLease, c TurnControl, script *rueidis.Lua, extra ...string) error {
	args, err := controlArgs(l, c, script == consume)
	if err != nil {
		return err
	}
	_, err = status(s.runSuffixes(ctx, l.TurnKey, script, c.suffixes(), append(args, extra...)...))
	return err
}

func controlArgs(l TurnLease, c TurnControl, allowDamaged bool) ([]string, error) {
	entry, delivery := decodeControl(c.Raw, c.Index, c.Version)
	damaged := ""
	switch {
	case entry.Corrupted:
		if !allowDamaged {
			return nil, ErrTurnConflict
		}
		damaged = "envelope"
	case c.Corrupted:
		// Inspect matched the envelope but not its receipt. Recheck in Lua
		// after the queue fence, before discarding the entry without a result.
		entry.Corrupted = true
		damaged = "mismatch"
	}
	if c.Index < 0 || c.Version < 0 || entry != c {
		return nil, ErrTurnConflict
	}
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return nil, mapTurnErr(err)
	}
	return []string{
		l.Token, member, strconv.FormatInt(c.Version, 10), strconv.Itoa(c.Index), c.Raw,
		string(c.Scope), c.MessageID, delivery, strconv.FormatInt(c.ExpectedTurnClock, 10), damaged,
	}, nil
}

// FinishCancel settles a parked-turn cancellation when no current execution owner exists.
func (s *TurnStore) FinishCancel(ctx context.Context, l TurnLease, stopID string, result TurnResult) (bool, error) {
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return false, mapTurnErr(err)
	}
	return status(s.run(
		ctx,
		l.TurnKey,
		finishCancel,
		"",
		l.Token,
		stopID,
		strconv.FormatInt(result.Clock, 10),
		retentionSeconds,
		member,
		strconv.FormatInt(result.RevertClock, 10),
	))
}

func isDeferrableSystemControl(c TurnControl, retryTimer bool) bool {
	if c.ExpectedTurnClock < 0 || c.Payload == "" {
		return false
	}
	var env deferrableControlEnvelope
	if err := json.Unmarshal([]byte(c.Payload), &env); err != nil {
		return false
	}
	if env.System == nil || env.System.RecoveryResume != nil || env.Text != "" || env.Predecessor != "" || env.Command != nil || env.Settings != nil {
		return false
	}
	switch env.System.Kind {
	case "event_ready":
		return isDeferrableEventReady(c.MessageID, env.System)
	case "await_timeout":
		return isDeferrableAwaitTimeout(c.MessageID, env.System, retryTimer)
	case "schedule_delivery":
		return isDeferrableScheduleDelivery(c.MessageID, env.System)
	case "subagent_notification":
		return isDeferrableSubagentNotification(c.MessageID, env.System)
	default:
		return false
	}
}

func isDeferrableEventReady(id string, sys *deferrableSystemPayload) bool {
	if !strings.HasPrefix(id, internalEventIDPrefix) || len(id) <= len(internalEventIDPrefix) {
		return false
	}
	if sys.EventReady == nil || sys.AwaitTimeout != nil || sys.ScheduleDelivery != nil || sys.SubagentNotification != nil {
		return false
	}
	return isNonBlankControlToken(sys.EventReady.InstanceID) && isNonBlankControlToken(sys.EventReady.EventID)
}

func isDeferrableAwaitTimeout(id string, sys *deferrableSystemPayload, retryTimer bool) bool {
	if !strings.HasPrefix(id, internalTimeoutIDPrefix) || len(id) <= len(internalTimeoutIDPrefix) {
		return false
	}
	if sys.AwaitTimeout == nil || sys.EventReady != nil || sys.ScheduleDelivery != nil || sys.SubagentNotification != nil {
		return false
	}
	return (retryTimer || sys.AwaitTimeout.Dynamic) && isNonBlankControlToken(sys.AwaitTimeout.InstanceID)
}

func isDeferrableScheduleDelivery(id string, sys *deferrableSystemPayload) bool {
	if !strings.HasPrefix(id, internalScheduleIDPrefix) || len(id) <= len(internalScheduleIDPrefix) {
		return false
	}
	if sys.ScheduleDelivery == nil || sys.EventReady != nil || sys.AwaitTimeout != nil || sys.SubagentNotification != nil {
		return false
	}
	parsed, err := uuid.Parse(sys.ScheduleDelivery.ScheduleID)
	return err == nil && parsed != uuid.Nil() && sys.ScheduleDelivery.FireSeq > 0
}

func isDeferrableSubagentNotification(id string, sys *deferrableSystemPayload) bool {
	if !strings.HasPrefix(id, internalSubagentIDPrefix) || len(id) <= len(internalSubagentIDPrefix) {
		return false
	}
	if sys.SubagentNotification == nil || sys.EventReady != nil || sys.AwaitTimeout != nil || sys.ScheduleDelivery != nil {
		return false
	}
	return isNonBlankControlToken(sys.SubagentNotification.SourceEventID) &&
		domain.SubagentNotificationKind(sys.SubagentNotification.Kind).IsValid()
}

func isNonBlankControlToken(value string) bool {
	return strings.TrimSpace(value) != "" && !strings.ContainsRune(value, 0)
}

func boolFlag(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

// Finish settles either an acknowledged owner (scope and ID only) or the
// exact unacknowledged queue head that opened a standalone command.
func (s *TurnStore) Finish(ctx context.Context, l TurnLease, c TurnControl, result TurnResult) (bool, error) {
	if c.MessageID == "" || c.Index != 0 {
		return false, ErrTurnConflict
	}
	if c.Corrupted {
		if decoded, _ := decodeControl(c.Raw, c.Index, c.Version); decoded.Corrupted {
			return false, ErrTurnConflict
		}
	}
	member, err := EncodeRecoveryMember(l.TurnKey)
	if err != nil {
		return false, mapTurnErr(err)
	}
	phase := "failed"
	if result.InputRejected {
		phase = rejectedInputPhase
	}
	return status(s.runSuffixes(ctx, l.TurnKey, finish, c.suffixes(), l.Token, c.MessageID, string(c.Scope.normalized()),
		strconv.FormatInt(result.Clock, 10), result.Code, result.Notice, retentionSeconds,
		member, strconv.FormatInt(result.RevertClock, 10), strconv.FormatInt(c.Version, 10), c.Raw, strconv.FormatBool(c.Corrupted), phase))
}

func decodeInspect(fields []string) (TurnSnapshot, error) {
	const header = 13
	if len(fields) < header {
		return TurnSnapshot{}, mapTurnErr(errReply)
	}
	version, err := strconv.ParseInt(fields[4], 10, 64)
	if err != nil || version < 0 {
		return TurnSnapshot{}, mapTurnErr(errReply)
	}
	view := TurnSnapshot{
		MessageID: fields[0],
		Scope:     ControlDeduplicationScope(fields[7]),
		Running:   fields[2] == "1",
		Phase:     fields[3],
		Version:   version,
		Pending:   decodePendingControls(fields[header:], version),
	}
	if view.Phase == rejectedInputPhase {
		view.Phase = "failed"
		view.InputRejected = true
	}
	if fields[10] != "" || fields[11] != "" || fields[12] != "" {
		view.ActiveTarget, err = decodeActiveTarget(fields[10], fields[11], fields[12])
		if err != nil {
			return TurnSnapshot{}, mapTurnErr(err)
		}
	}
	if fields[1] != "" {
		view.Cancel, err = decodeTurnCancel(fields[1], fields[5], fields[6], fields[8], fields[9])
		if err != nil {
			return TurnSnapshot{}, mapTurnErr(err)
		}
	}
	return view, nil
}

func decodeActiveTarget(revert, origin, turn string) (*InternalTurnTarget, error) {
	rev, revErr := strconv.ParseInt(revert, 10, 64)
	first, originErr := strconv.ParseInt(origin, 10, 64)
	current, turnErr := strconv.ParseInt(turn, 10, 64)
	if revErr != nil || originErr != nil || turnErr != nil || rev < 0 || first < 1 || current < first {
		return nil, errReply
	}
	return &InternalTurnTarget{RevertClock: rev, OriginTurnClock: first, TurnClock: current}, nil
}

func decodePendingControls(raw []string, version int64) []TurnControl {
	if len(raw) == 0 {
		return nil
	}
	out := make([]TurnControl, len(raw))
	for i, entry := range raw {
		out[i], _ = decodeControl(entry, i, version)
	}
	return out
}

func decodeControl(raw string, index int, version int64) (TurnControl, string) {
	c := TurnControl{Raw: raw, Index: index, Version: version, Corrupted: true}
	parts := strings.SplitN(raw, "\x00", 5)
	if len(parts) < 4 || (parts[0] != string(ScopeClient) && parts[0] != string(ScopeSystem)) || parts[1] == "" || parts[2] == "" {
		return c, ""
	}
	c.Scope, c.MessageID = ControlDeduplicationScope(parts[0]), parts[1]
	if len(parts) == 5 {
		c.Payload = parts[4]
		clock, err := strconv.ParseInt(parts[3], 10, 64)
		if err == nil && clock >= 0 && strconv.FormatInt(clock, 10) == parts[3] {
			c.ExpectedTurnClock, c.Corrupted = clock, false
		}
	}
	return c, parts[2]
}

func decodeTurnCancel(raw, stopID, cancelTarget, scope, commandID string) (*TurnCancel, error) {
	reason, err := decodeStop(raw)
	if err != nil {
		return nil, err
	}
	info := &TurnCancel{
		StopID:          cmp.Or(stopID, reason.StopCommandID),
		CommandID:       commandID,
		TargetMessageID: cancelTarget,
		TargetScope:     ControlDeduplicationScope(scope).normalized(),
		Reason:          *reason,
	}
	tag, messageID, targeted := strings.Cut(cancelTarget, "\x00")
	if !targeted {
		return info, nil
	}
	clocks, ok := strings.CutPrefix(tag, turnCancelTargetPrefix)
	revRaw, turnRaw, split := strings.Cut(clocks, ":")
	revClock, revErr := strconv.ParseInt(revRaw, 10, 64)
	turnClock, turnErr := strconv.ParseInt(turnRaw, 10, 64)
	if !ok || !split || revErr != nil || turnErr != nil || revClock < 0 || turnClock < 1 ||
		(messageID != "") != (info.TargetScope == ScopeClient) {
		return nil, errReply
	}
	info.Target = &TurnTarget{RevertClock: revClock, TurnClock: turnClock}
	info.MessageID, info.TargetMessageID = messageID, messageID
	return info, nil
}

func decodeActiveSessions(ids []uuid.UUID, replies []rueidis.RedisResult) (map[uuid.UUID]bool, error) {
	active := make(map[uuid.UUID]bool, len(ids))
	for i, id := range ids {
		queueLen, queueErr := replies[3*i].AsInt64()
		if queueErr != nil {
			return nil, mapTurnErr(queueErr)
		}
		hasCurrent, currentErr := replies[3*i+1].AsInt64()
		if currentErr != nil {
			return nil, mapTurnErr(currentErr)
		}
		hasCancel, cancelErr := replies[3*i+2].AsInt64()
		if cancelErr != nil {
			return nil, mapTurnErr(cancelErr)
		}
		active[id] = queueLen > 0 || hasCurrent > 0 || hasCancel > 0
	}
	return active, nil
}

func verifyCancelReply(reply []string, requested domain.CompletedFailurePayload) error {
	if len(reply) == 0 {
		return mapTurnErr(errReply)
	}
	switch reply[0] {
	case replyConflict:
		return ErrTurnConflict
	case "accepted":
		return nil
	case "existing":
		if len(reply) < 2 {
			return mapTurnErr(errReply)
		}
		accepted, err := decodeStop(reply[1])
		if err != nil {
			return mapTurnErr(err)
		}
		if accepted.Kind != requested.Kind || accepted.AbortReason != requested.AbortReason || accepted.Message != requested.Message {
			return ErrTurnConflict
		}
		if requested.StopCommandID != "" && len(reply) >= 3 && reply[2] != "" && reply[2] != requested.StopCommandID {
			return ErrTurnConflict
		}
		return nil
	default:
		return mapTurnErr(errReply)
	}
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
