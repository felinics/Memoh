package terminals

import "github.com/redis/rueidis"

// Pure decimal-string arithmetic keeps all 64-bit timestamps, epochs, boot
// sequences, and revisions exact in Lua without converting through double.
const luaDecimalHelpers = `
local function stripLeadingZeros(s)
  local i = 1
  local n = #s
  while i < n and string.byte(s, i) == 48 do
    i = i + 1
  end
  return string.sub(s, i)
end

local function pad20(s)
  s = stripLeadingZeros(s)
  if #s >= 20 then return s end
  return string.rep("0", 20 - #s) .. s
end

local function addDec20(a, b)
  local i, j, carry = #a, #b, 0
  local digits = {}
  local k = 0
  while i > 0 or j > 0 or carry > 0 do
    local da = i > 0 and (string.byte(a, i) - 48) or 0
    local db = j > 0 and (string.byte(b, j) - 48) or 0
    local sum = da + db + carry
    k = k + 1
    digits[k] = string.char(48 + (sum % 10))
    carry = math.floor(sum / 10)
    i = i - 1
    j = j - 1
  end
  local out = {}
  for idx = k, 1, -1 do
    out[#out + 1] = digits[idx]
  end
  return pad20(table.concat(out))
end

local function nowTime()
  local t = redis.call("TIME")
  local sec = t[1]
  local usec = t[2]
  if #usec < 6 then
    usec = string.rep("0", 6 - #usec) .. usec
  end
  local ms = pad20(sec .. string.sub(usec, 1, 3))
  local us = pad20(sec .. usec)
  return ms, us
end

local function splitColon(s)
  local parts = {}
  local start = 1
  while true do
    local pos = string.find(s, ":", start, true)
    if not pos then
      parts[#parts + 1] = string.sub(s, start)
      break
    end
    parts[#parts + 1] = string.sub(s, start, pos - 1)
    start = pos + 1
  end
  return parts
end

local function enqueueNotification(ntf, pending, tenant, ws, id, eventID, nowMs, readyMs)
  local member = readyMs .. ":" .. tenant .. ":" .. ws .. ":" .. id
  redis.call("DEL", ntf)
  redis.call("HSET", ntf,
    "tenant_id", tenant,
    "workspace_id", ws,
    "execution_id", id,
    "event_id", eventID,
    "recorded_at_ms", nowMs,
    "attempts", "00000000000000000000",
    "pending_member", member)
  redis.call("ZADD", pending, 0, member)
  return { tenant, ws, id, eventID, nowMs, "00000000000000000000" }
end

local function markTerminalRetention(rec, stp, ded, reap, tenant, ws, id, createdUs, nowMs, retentionMs, dedupMs)
  local retainUntil = addDec20(nowMs, retentionMs)
  redis.call("HSET", rec, "retain_until_ms", retainUntil)
  redis.call("ZADD", reap, 0, retainUntil .. ":" .. tenant .. ":" .. ws .. ":" .. createdUs .. ":" .. id)
  redis.call("PEXPIRE", rec, retentionMs)
  redis.call("PEXPIRE", stp, retentionMs)
  redis.call("PEXPIRE", ded, dedupMs)
  return retainUntil
end
`

const luaClaimPending = `
local function claimPending(bucketPrefix, pending, limit, nowMs, leaseMs)
  local maxMember = "[" .. nowMs .. ":\255"
  local members = redis.call("ZRANGE", pending, "-", maxMember, "BYLEX", "LIMIT", 0, limit)
  local claimed = {}
  local nextReady = addDec20(nowMs, leaseMs)
  for _, member in ipairs(members) do
    redis.call("ZREM", pending, member)
    local parts = splitColon(member)
    if #parts == 4 then
      local tenant, ws, id = parts[2], parts[3], parts[4]
      local ntf = bucketPrefix .. tenant .. ":" .. ws .. ":ntf:" .. id
      if redis.call("EXISTS", ntf) == 1 then
        local eventID, recordedMs, attempts = unpack(redis.call("HMGET", ntf, "event_id", "recorded_at_ms", "attempts"))
        local nextAttempts = addDec20(attempts or "0", "1")
        local newMember = nextReady .. ":" .. tenant .. ":" .. ws .. ":" .. id
        redis.call("HSET", ntf, "attempts", nextAttempts, "pending_member", newMember)
        redis.call("ZADD", pending, 0, newMember)
        claimed[#claimed + 1] = { tenant, ws, id, eventID, recordedMs, nextAttempts }
      end -- exists
    end -- parts
  end -- loop
  return claimed
end
`

var registerScript = rueidis.NewLuaScript(luaDecimalHelpers + `
local rec, recent, due, ded = KEYS[1], KEYS[2], KEYS[3], KEYS[4]
local id, tenant, ws, initiator, initiatorType, displayName = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6]
local cred, boot, epoch, accessRev, createdArg, expMs = ARGV[7], ARGV[8], ARGV[9], ARGV[10], ARGV[11], ARGV[12]
local proofHash, toolMember, toolRev, toolKind, toolCred, toolSession = ARGV[13], ARGV[14], ARGV[15], ARGV[16], ARGV[17], ARGV[18]
local livenessMs, dedupMs = ARGV[19], ARGV[20]

if redis.call("EXISTS", rec) == 1 or redis.call("EXISTS", ded) == 1 then
  return -2
end

local nowMs, nowUs = nowTime()
if expMs <= nowMs then
  return -5
end
local createdUs = createdArg
if createdUs == "" then
  createdUs = nowUs
end
local dueMs = addDec20(nowMs, livenessMs)
local claimExpMs = expMs
if claimExpMs > dueMs then
  claimExpMs = dueMs
end
local dueMember = dueMs .. ":" .. tenant .. ":" .. ws .. ":" .. id
local recentMember = createdUs .. ":" .. id

redis.call("HSET", rec,
  "id", id,
  "tenant_id", tenant,
  "workspace_id", ws,
  "initiator", initiator,
  "initiator_type", initiatorType,
  "display_name", displayName,
  "credential_id", cred,
  "boot_seq", boot,
  "conn_epoch", epoch,
  "last_epoch", epoch,
  "access_rev", accessRev,
  "created_us", createdUs,
  "claim_exp_ms", claimExpMs,
  "due_ms", dueMs,
  "due_member", dueMember,
  "state", "registered",
  "spawn_sent", "0",
  "start_confirmed", "0",
  "started_at_ms", "",
  "tool_revoked", "0",
  "tool_proof_hash", proofHash,
  "tool_member_id", toolMember,
  "tool_revision", toolRev,
  "tool_kind", toolKind,
  "tool_credential_id", toolCred,
  "tool_agent_session_id", toolSession,
  "result_json", "",
  "final_event_id", "",
  "notify_event_id", "",
  "notify_acked", "0",
  "retain_until_ms", "")
redis.call("SET", ded, "active", "PX", dedupMs)
redis.call("PEXPIRE", rec, dedupMs)
redis.call("ZADD", recent, 0, recentMember)
redis.call("ZADD", due, 0, dueMember)
return { 1, redis.call("HGETALL", rec) }
`)

var claimScript = rueidis.NewLuaScript(luaDecimalHelpers + `
local rec = KEYS[1]
local id, tenant, ws, cred, boot, epoch, accessRev = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7]
if redis.call("EXISTS", rec) == 0 then
  return -1
end
local rTenant, rWs, rID, rCred, rBoot, rEpoch, rRev, state, sent, revoked, claimExp, dueMs = unpack(redis.call("HMGET", rec,
  "tenant_id", "workspace_id", "id", "credential_id", "boot_seq", "conn_epoch", "access_rev",
  "state", "spawn_sent", "tool_revoked", "claim_exp_ms", "due_ms"))
if rTenant ~= tenant or rWs ~= ws or rID ~= id or rCred ~= cred or rBoot ~= boot or rEpoch ~= epoch or rRev ~= accessRev then
  return -3
end
if state == "dispatched" or state == "running" or sent == "1" then
  return -4
end
if state ~= "registered" or revoked == "1" then
  return -6
end
local nowMs = nowTime()
if nowMs >= claimExp or nowMs >= dueMs then
  return -5
end
redis.call("HSET", rec, "state", "dispatched", "spawn_sent", "1")
return { 1, redis.call("HGETALL", rec) }
`)

var renewScript = rueidis.NewLuaScript(luaDecimalHelpers + `
local due = KEYS[1]
local tenant, ws, cred, boot, epoch, livenessMs, dedupMs = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7]
local nowMs = nowTime()
local newDueMs = addDec20(nowMs, livenessMs)
local renewed = {}
local missed = {}
local tools = {}
local count = (#KEYS - 1) / 3
for i = 0, count - 1 do
  local rec = KEYS[2 + i * 3]
  local stp = KEYS[3 + i * 3]
  local ded = KEYS[4 + i * 3]
  local id = ARGV[8 + i]
  if redis.call("EXISTS", rec) == 0 then
    missed[#missed + 1] = id
  else
    local rTenant, rWs, rID, rCred, rBoot, lastEpoch, state, sent, oldDueMs, oldMember, startedAt, revoked, proofHash = unpack(redis.call("HMGET", rec,
      "tenant_id", "workspace_id", "id", "credential_id", "boot_seq", "last_epoch",
      "state", "spawn_sent", "due_ms", "due_member", "started_at_ms", "tool_revoked", "tool_proof_hash"))
    if rTenant == tenant and rWs == ws and rID == id and rCred == cred and rBoot == boot and
       epoch >= lastEpoch and sent == "1" and (state == "dispatched" or state == "running") and
       oldDueMs and #oldDueMs == 20 and nowMs < oldDueMs and oldMember and oldMember ~= "" then
      local newMember = newDueMs .. ":" .. tenant .. ":" .. ws .. ":" .. id
      if oldMember and oldMember ~= "" and oldMember ~= newMember then
        redis.call("ZREM", due, oldMember)
      end
      redis.call("ZADD", due, 0, newMember)
      if not startedAt or startedAt == "" then
        startedAt = nowMs
      end
      redis.call("HSET", rec,
        "state", "running",
        "start_confirmed", "1",
        "started_at_ms", startedAt,
        "last_epoch", epoch,
        "due_ms", newDueMs,
        "due_member", newMember)
      redis.call("PEXPIRE", rec, dedupMs)
      redis.call("PEXPIRE", ded, dedupMs)
      redis.call("PEXPIRE", stp, dedupMs)
      renewed[#renewed + 1] = id
      if revoked ~= "1" and proofHash and proofHash ~= "" then
        tools[#tools + 1] = id
        tools[#tools + 1] = proofHash
      end
    else
      missed[#missed + 1] = id
    end -- matched
  end -- exists
end -- loop
return { renewed, missed, tools }
`)

var finishScript = rueidis.NewLuaScript(luaDecimalHelpers + `
local rec, stp, due, reap, ntf, pending, ded = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6], KEYS[7]
local id, tenant, ws, cred, boot, finalEventID, resultJSON, notifyEventID = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6], ARGV[7], ARGV[8]
local canUnclaimed, retentionMs, dedupMs = ARGV[9], ARGV[10], ARGV[11]
if redis.call("EXISTS", rec) == 0 then
  return -1
end
local rTenant, rWs, rID, rCred, rBoot, state, sent, dueMember, createdUs, curEventID = unpack(redis.call("HMGET", rec,
  "tenant_id", "workspace_id", "id", "credential_id", "boot_seq",
  "state", "spawn_sent", "due_member", "created_us", "final_event_id"))
if rTenant ~= tenant or rWs ~= ws or rID ~= id or rCred ~= cred or rBoot ~= boot then
  return -3
end
if ARGV[12] == "true" and sent == "1" then
  return -4
end
if state == "finished" or state == "canceled" then
  if finalEventID ~= "" and curEventID == finalEventID then
    return { 2, redis.call("HGETALL", rec) }
  end
  return { 3, redis.call("HGETALL", rec) }
end
if state == "lost" then
  -- Correct only a retained dispatched loss; never extend retention or emit a second notification.
  if sent ~= "1" or finalEventID == "" or (curEventID and curEventID ~= "") then
    return -3
  end
  local _, nowUs = nowTime()
  local payload = string.gsub(resultJSON, "__NOW_US__", stripLeadingZeros(nowUs))
  redis.call("HSET", rec, "state", "finished", "result_json", payload, "final_event_id", finalEventID, "tool_revoked", "1")
  redis.call("HDEL", rec, "tool_proof_hash")
  return { 4, redis.call("HGETALL", rec) }
end
if state == "registered" and canUnclaimed ~= "1" then
  return -8
end
if dueMember and dueMember ~= "" then
  redis.call("ZREM", due, dueMember)
end
local nowMs, nowUs = nowTime()
local payload = string.gsub(resultJSON, "__NOW_US__", stripLeadingZeros(nowUs))
redis.call("HSET", rec,
  "state", "finished",
  "result_json", payload,
  "final_event_id", finalEventID,
  "due_member", "",
  "tool_revoked", "1",
  "notify_event_id", notifyEventID,
  "notify_acked", "0")
redis.call("HDEL", rec, "tool_proof_hash")
markTerminalRetention(rec, stp, ded, reap, tenant, ws, id, createdUs, nowMs, retentionMs, dedupMs)
local notif = enqueueNotification(ntf, pending, tenant, ws, id, notifyEventID, nowMs, nowMs)
return { 1, redis.call("HGETALL", rec), notif }
`)

var stopScript = rueidis.NewLuaScript(luaDecimalHelpers + `
local rec, stp, due, reap, ntf, pending, ded = KEYS[1], KEYS[2], KEYS[3], KEYS[4], KEYS[5], KEYS[6], KEYS[7]
local id, tenant, ws, stopID, cancelResultJSON, notifyEventID = ARGV[1], ARGV[2], ARGV[3], ARGV[4], ARGV[5], ARGV[6]
local retentionMs, dedupMs, maxStops = ARGV[7], ARGV[8], tonumber(ARGV[9])
if redis.call("EXISTS", rec) == 0 then
  return -1
end
local rTenant, rWs, rID, state, dueMember, createdUs = unpack(redis.call("HMGET", rec,
  "tenant_id", "workspace_id", "id", "state", "due_member", "created_us"))
if rTenant ~= tenant or rWs ~= ws or rID ~= id then
  return -3
end
if redis.call("HEXISTS", stp, stopID) == 1 then
  return { 2, redis.call("HGETALL", rec) }
end
if state == "finished" or state == "lost" or state == "canceled" then
  return { 3, redis.call("HGETALL", rec) }
end
if redis.call("HLEN", stp) >= maxStops then
  return -7
end
local nowMs, nowUs = nowTime()
redis.call("HSET", stp, stopID, nowMs)
redis.call("HSET", rec, "tool_revoked", "1")
redis.call("HDEL", rec, "tool_proof_hash")
if state == "registered" then
  if dueMember and dueMember ~= "" then
    redis.call("ZREM", due, dueMember)
  end
  local payload = string.gsub(cancelResultJSON, "__NOW_US__", stripLeadingZeros(nowUs))
  redis.call("HSET", rec,
    "state", "canceled",
    "result_json", payload,
    "due_member", "",
    "notify_event_id", notifyEventID,
    "notify_acked", "0")
  markTerminalRetention(rec, stp, ded, reap, tenant, ws, id, createdUs, nowMs, retentionMs, dedupMs)
  local notif = enqueueNotification(ntf, pending, tenant, ws, id, notifyEventID, nowMs, nowMs)
  return { 1, redis.call("HGETALL", rec), notif }
end
return { 4, redis.call("HGETALL", rec) }
`)

var dueScript = rueidis.NewLuaScript(luaDecimalHelpers + luaClaimPending + `
local pending = KEYS[1]
local bucketPrefix, limit, leaseMs = ARGV[1], tonumber(ARGV[2]), ARGV[3]
local nowMs = nowTime()
return claimPending(bucketPrefix, pending, limit, nowMs, leaseMs)
`)

var sweepScript = rueidis.NewLuaScript(luaDecimalHelpers + luaClaimPending + `
local due, pending, reap = KEYS[1], KEYS[2], KEYS[3]
local bucketPrefix, limit = ARGV[1], tonumber(ARGV[2])
local retentionMs, dedupMs, leaseMs, lostJSON = ARGV[3], ARGV[4], ARGV[5], ARGV[6]
local nowMs, nowUs = nowTime()

-- 1. Remove expired entries from workspace recent lists.
local reapMax = "[" .. nowMs .. ":\255"
local expired = redis.call("ZRANGE", reap, "-", reapMax, "BYLEX", "LIMIT", 0, limit)
local reaped = 0
for _, member in ipairs(expired) do
  redis.call("ZREM", reap, member)
  local parts = splitColon(member)
  if #parts == 5 then
    local tenant, ws, createdUs, id = parts[2], parts[3], parts[4], parts[5]
    local recent = bucketPrefix .. tenant .. ":" .. ws .. ":recent"
    redis.call("ZREM", recent, createdUs .. ":" .. id)
    reaped = reaped + 1
  end -- valid reap member
end -- reap loop

-- 2. Mark overdue active attempts lost and enqueue stable notifications.
local dueMax = "[" .. nowMs .. ":\255"
local overdue = redis.call("ZRANGE", due, "-", dueMax, "BYLEX", "LIMIT", 0, limit)
local lostList = {}
local orphans = 0
local nextReady = addDec20(nowMs, leaseMs)
for i, member in ipairs(overdue) do
  redis.call("ZREM", due, member)
  local parts = splitColon(member)
  if #parts ~= 4 then
    orphans = orphans + 1
  else
    local tenant, ws, id = parts[2], parts[3], parts[4]
    local scope = bucketPrefix .. tenant .. ":" .. ws .. ":"
    local rec = scope .. "rec:" .. id
    if redis.call("EXISTS", rec) == 0 then
      orphans = orphans + 1
    else
      local state, curMember, createdUs = unpack(redis.call("HMGET", rec, "state", "due_member", "created_us"))
      if (state == "registered" or state == "dispatched" or state == "running") and curMember == member then
        local eventID = ARGV[6 + i]
        local payload = string.gsub(lostJSON, "__LOST_AT_US__", stripLeadingZeros(nowUs))
        redis.call("HSET", rec,
          "state", "lost",
          "result_json", payload,
          "due_member", "",
          "tool_revoked", "1",
          "notify_event_id", eventID,
          "notify_acked", "0")
        redis.call("HDEL", rec, "tool_proof_hash")
        markTerminalRetention(rec, scope .. "stp:" .. id, scope .. "ded:" .. id, reap, tenant, ws, id, createdUs, nowMs, retentionMs, dedupMs)
        local ntf = scope .. "ntf:" .. id
        local pendingMember = nextReady .. ":" .. tenant .. ":" .. ws .. ":" .. id
        redis.call("DEL", ntf)
        redis.call("HSET", ntf,
          "tenant_id", tenant,
          "workspace_id", ws,
          "execution_id", id,
          "event_id", eventID,
          "recorded_at_ms", nowMs,
          "attempts", "00000000000000000001",
          "pending_member", pendingMember)
        redis.call("ZADD", pending, 0, pendingMember)
        lostList[#lostList + 1] = { tenant, ws, id, eventID, nowMs, "00000000000000000001" }
      else
        orphans = orphans + 1
      end -- active
    end -- exists
  end -- valid member
end -- overdue loop

-- 3. Claim ready unacknowledged notifications for retry.
local pendingList = claimPending(bucketPrefix, pending, limit, nowMs, leaseMs)
return { lostList, pendingList, reaped, orphans }
`)

var ackScript = rueidis.NewLuaScript(`
local ntf, pending, rec = KEYS[1], KEYS[2], KEYS[3]
local eventID = ARGV[1]
if redis.call("EXISTS", ntf) == 0 then
  return 0
end
local storedEventID, pendingMember = unpack(redis.call("HMGET", ntf, "event_id", "pending_member"))
if storedEventID ~= eventID then
  return -3
end
if pendingMember and pendingMember ~= "" then
  redis.call("ZREM", pending, pendingMember)
end
redis.call("DEL", ntf)
if redis.call("EXISTS", rec) == 1 and redis.call("HGET", rec, "notify_event_id") == eventID then
  redis.call("HSET", rec, "notify_acked", "1")
end
return 1
`)
