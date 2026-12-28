package store

import (
	"context"
	"crypto/sha256"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	// RecoveryBucketCount is the fixed number of Redis Cluster hash-tag buckets
	// partitioning all AgentSession coordination keys and recovery sorted sets.
	RecoveryBucketCount = 256
	// RecoverySlotStride is the exact slot distance between consecutive bucket tags (16384 / 256).
	RecoverySlotStride = 64

	// DefaultRecoveryBaseBackoff is the initial watchdog re-claim backoff for an unprogressed session.
	DefaultRecoveryBaseBackoff = 15 * time.Second
	// DefaultRecoveryMaxBackoff is the upper bound on exponential watchdog backoff.
	DefaultRecoveryMaxBackoff = 5 * time.Minute
	// DefaultRecoveryClaimTTL bounds a watchdog claim window (longer than the per-entry PG inspection budget).
	DefaultRecoveryClaimTTL = 15 * time.Second

	// DefaultRecoveryScanLimit bounds each bucket page, including the first batch.
	DefaultRecoveryScanLimit = 64
)

const (
	// RecoveryActionRemove deletes an idle or validly parked session from its bucket recovery ZSET.
	RecoveryActionRemove RecoveryAction = "remove"
	// RecoveryActionClearCancel clears a persisted cancellation intent while preserving queued controls.
	RecoveryActionClearCancel RecoveryAction = "clear_cancel"
	// RecoveryActionWake retains and backs off the recovery entry (optionally enqueuing an internal
	// recovery control) so the caller can dispatch a River wakeup after CAS confirmation.
	RecoveryActionWake RecoveryAction = "wake"
	// RecoveryActionBackoff releases the claim and backs off the recovery entry without waking River.
	RecoveryActionBackoff RecoveryAction = "backoff"
)

const currentRecoveryClaim = sessionKeys + `
local member, claimToken, deadline, override = unpack(ARGV)
local now = tonumber(override) or nowMillis()
local score = redis.call("ZSCORE", recovery, member)
local valid = score and tonumber(score) == tonumber(deadline) and now < tonumber(deadline)
    and redis.call("HGET", state, "wd_claim") == claimToken and redis.call("EXISTS", lease) == 0
`

// recoveryBucketTags maps each bucket index i in [0, 255] to a short ASCII hash tag
// whose Redis Cluster CRC16-CCITT slot equals i*64 exactly, covering [0, 16320] with
// uniform stride 64 and zero collisions.
var recoveryBucketTags = [RecoveryBucketCount]string{
	"s96h", "s539", "shm6", "s1b7", "sf6v", "s70o", "s8b", "s3aa",
	"s0iy", "s4e0", "s48w", "s0p6", "soig", "s6ff", "sc1q", "s27h",
	"sduh", "s57y", "shiv", "s1fw", "s38f", "sae", "s7ih", "sfoq",
	"s0m9", "s4ap", "sa6g", "s0tv", "s2no", "schv", "sc51", "sg9x",
	"s5wu", "sd5d", "s1bs", "shmr", "sea", "s3xj", "sfku", "s7ml",
	"s4et", "secm", "s04z", "s483", "sclr", "s2jk", "sgyt", "sc15",
	"s5s5", "s92l", "s1f3", "s5jz", "s74k", "sf2r", "s3ee", "sxn",
	"s4a4", "s8de", "s0t2", "sp43", "s6bb", "somc", "s23l", "sc5u",
	"s1jz", "s5f3", "sq34", "s1s5", "snjd", "s7ee", "smh", "s34k",
	"s85k", "s4t2", "sin5", "s0a4", "sg5u", "s63l", "skmc", "s2bb",
	"sddj", "s5bs", "shxt", "s1wu", "s3ml", "s4o", "s7xj", "sn3c",
	"s083", "s44z", "sacm", "s0et", "sg15", "scyt", "s6jk", "sglr",
	"s5fw", "sliv", "s17y", "sh8x", "s0k", "s3ih", "sfzw", "s78f",
	"s4tv", "se6g", "s0ap", "s4m9", "sc9x", "sg51", "sghv", "s6no",
	"s5b7", "s9gf", "s139", "shx0", "s7aa", "sfgx", "s30o", "sil",
	"s4p6", "s08w", "s0e0", "s4iy", "s67h", "sg1q", "s2ff", "skig",
	"sf7f", "sd5", "s9r", "snc9", "s1zh", "sh1a", "s5on", "sdiw",
	"sgao", "s6gv", "sc0a", "s26x", "s0hi", "sanp", "s49g", "sm6f",
	"s39v", "s7q7", "s7hx", "s3d1", "s938", "s56i", "shhf", "s1gg",
	"sol7", "s6c6", "s6zy", "s228", "s8e1", "saj0", "sa7w", "s01n",
	"sdq", "s3yz", "sfje", "s96", "s52m", "s9s4", "s1cc", "shlb",
	"s6g2", "soh3", "s2r4", "sr25", "s4dd", "s8a5", "s05j", "sa3s",
	"s7qs", "s392", "s3du", "sbbl", "sh5e", "s9wt", "sdms", "s5kj",
	"s6cr", "sgek", "s2vt", "sc4e", "sajt", "s0lm", "s882", "s4yk",
	"sfbl", "su7", "slx", "s3qs", "s1kj", "shdk", "s0deo", "sdxu",
	"sg4e", "s6vt", "scek", "s2cr", "s0yk", "si2b", "s4lm", "sejt",
	"sno4", "sqw", "sh8", "s3u3", "s9f2", "s5cc", "shyd", "s12m",
	"sv25", "s6r4", "skh3", "s2g2", "s8t3", "s45j", "sike", "s0dd",
	"sus", "s3hx", "s3q7", "s79v", "s5gg", "s9b6", "s16i", "sh9h",
	"s628", "s2zy", "s2c6", "skl7", "s41n", "s8p7", "s8ix", "safy",
	"sq3", "s3l8", "s3uw", "sb7f", "sqkg", "s1on", "sd8y", "s5zh",
	"s66x", "sg0a", "s2gv", "scao", "si6f", "s09g", "s8m8", "s4hi",
}

// Recheck the score atomically: an entry may disappear or move after discovery.
var claimDueRecovery = rueidis.NewLuaScript(sessionKeys + `
local member, claimToken, ttl, clock = unpack(ARGV)
local now = tonumber(clock) or nowMillis()
local scoreStr = redis.call("ZSCORE", recovery, member)
if not scoreStr or tonumber(scoreStr) > now then
  return {"skipped"}
end

local pttl = redis.call("PTTL", lease)
if pttl ~= -2 then
  local targetDue = now + math.max(pttl, 1)
  redis.call("ZADD", recovery, targetDue, member)
  redis.call("HDEL", state, "wd_claim")
  return {"lease_active"}
end

local claimDeadline = now + tonumber(ttl)
redis.call("HSET", state, "wd_claim", claimToken)
redis.call("ZADD", recovery, claimDeadline, member)

local phase = redis.call("HGET", state, "phase")
if phase and phase ~= "" and phase ~= "failed" then
  redis.call("HDEL", state, "phase")
end

refreshTTL(state)
refreshTTL(controls)
notify(state)

local version, current, closing, attempts, cancel, cancelID, cancelTarget, scope, cancelScope, cancelCommand = unpack(
  redis.call("HMGET", state,
    "version", "current", "closing", "wd_attempts",
    "cancel", "cancel_id", "cancel_target", "current_scope", "cancel_scope", "cancel_command"
  )
)

local out = {
  "claimed",
  tostring(claimDeadline),
  version or "0",
  current or "",
  closing or "",
  attempts or "0",
  cancel or "",
  cancelID or "",
  cancelTarget or "",
  scope or "client",
  cancelScope or "client",
  cancelCommand or "",
}
for _, v in ipairs(redis.call("LRANGE", controls, 0, -1)) do
  out[#out + 1] = v
end
return out
`)

var verifyRecoveryClaim = rueidis.NewLuaScript(currentRecoveryClaim + `return valid and 1 or 0`)

// applyRecoveryClaim verifies the claim token, expired lease, expected ZSET deadline,
// and unchanged coordination snapshot before atomically executing the watchdog decision.
// It allows internal recovery control enqueue under closing=1 without unsealing closing,
// never resets wd_attempts on watchdog-initiated recovery controls, and never sets a TTL
// on KEYS[4].
var applyRecoveryClaim = rueidis.NewLuaScript(currentRecoveryClaim + refreshDeliveryKeys + `
local stale = {"stale", "0", "0"}
local conflict = {"conflict", "0", "0"}
if not valid then return stale end
local action, version, owner, closing, scope, cancelScope, cancel, cancelID, cancelTarget, cancelCommand = unpack(ARGV, 5, 14)
local limit = tonumber(ARGV[15])
local baseDelay, maxDelay = tonumber(ARGV[16]), tonumber(ARGV[17])
local rev = tonumber(ARGV[18]) or 0
local clock = tonumber(ARGV[19]) or 0
local ctrlID, expected, digest, raw, delivery = unpack(ARGV, 20, 24)

local curVersion, curOwner, curClosing, curScope, curCancelScope, curCancel, curCancelID, curCancelTarget, curCancelCommand = unpack(
  redis.call("HMGET", state, "version", "current", "closing", "current_scope",
    "cancel_scope", "cancel", "cancel_id", "cancel_target", "cancel_command")
)
if (curVersion or "0") ~= version or (curOwner or "") ~= owner or
   (curClosing or "") ~= closing or (curScope or "client") ~= scope or
   (curCancelScope or "client") ~= cancelScope or (curCancel or "") ~= cancel or
   (curCancelID or "") ~= cancelID or (curCancelTarget or "") ~= cancelTarget or
   (curCancelCommand or "") ~= cancelCommand then
  return stale
end
local pending = redis.call("LRANGE", controls, 0, -1)
if #pending ~= #ARGV - 24 then return stale end
for i, entry in ipairs(pending) do
  if entry ~= ARGV[24 + i] then return stale end -- raw entry changed
end

if action == "remove" or action == "clear_cancel" then
  if owner ~= "" and scope ~= "system" then return conflict end
  if action == "remove" and (#pending > 0 or cancel ~= "") then return conflict end
  if action == "clear_cancel" and cancel == "" then return conflict end
  if owner ~= "" or cancel ~= "" then
    redis.call("HINCRBY", state, "version", 1)
  end
` + advanceSettlementClock + clearActiveState + `
  if #pending == 0 then
    redis.call("EXPIRE", state, ` + retentionSeconds + `)
    redis.call("ZREM", recovery, member)
    notify(state, action == "clear_cancel" and controls)
    return {"removed", "0", "0"}
  end
  refreshTTL(state)
  refreshTTL(controls)
  refreshExtraKeys()
  redis.call("ZADD", recovery, now, member)
  notify(state, controls)
  return {"woken", "0", "0"}
end

if action ~= "wake" and action ~= "backoff" then return conflict end
local enqueued = false
if ctrlID ~= "" then
  local previous, original = unpack(redis.call("HMGET", receipt, "expected", "digest"))
  if previous and (original ~= digest or previous ~= expected) then return conflict end
  -- A receipt can survive eviction of the queue or vice versa. Only an
  -- actual system delivery can carry a wakeup for the same frontier.
  local covered = owner == ctrlID and scope == "system"
  for _, entry in ipairs(pending) do
    if string.match(entry, "^system%z([^%z]+)%z") == ctrlID then covered = true; break end -- already queued
  end
  if not covered then
    if #pending >= limit then return {"queue_full", "0", "0"} end
    redis.call("HINCRBY", state, "version", 1)
    redis.call("HDEL", receipt, "clock", "code", "notice")
    redis.call("HSET", receipt, "expected", expected, "digest", digest, "delivery", delivery)
    redis.call("RPUSH", controls, raw)
    enqueued = true
  end -- new delivery
end
local attempts = redis.call("HINCRBY", state, "wd_attempts", 1)
redis.call("HDEL", state, "wd_claim")
refreshTTL(state)
refreshTTL(controls)
refreshExtraKeys()
local delay = backoffMillis(attempts, baseDelay, maxDelay)
redis.call("ZADD", recovery, now + delay, member)
if action == "wake" then notify(state, enqueued and controls) end
return {action == "wake" and "woken" or "backed_off", tostring(attempts), tostring(delay)}
`)

// scanBucketDueRecoveryAfter atomically returns up to limit due entries (score <= maxScore)
// strictly after an optional keyset cursor (afterScore, afterMember) inside one bucket ZSET.
// Fast path uses O(log N) ZSCORE+ZRANK when afterMember still holds afterScore; concurrent
// removal or score mutation falls back to an O(log N) binary search over ZCOUNT+ZRANGE so
// subsequent entries are never skipped across rank shifts.
var scanBucketDueRecoveryAfter = rueidis.NewLuaScript(`
local key = KEYS[1]
local maxScore = tonumber(ARGV[1])
local limit = tonumber(ARGV[2]) or 64
if limit < 1 then limit = 1 end
local hasCursor = ARGV[3] == "1"

local startRank = 0
if hasCursor then
  local afterScoreStr = ARGV[4]
  local afterScore = tonumber(afterScoreStr)
  local afterMember = ARGV[5]

  local existing = redis.call("ZSCORE", key, afterMember)
  if existing and tonumber(existing) == afterScore then
    local r = redis.call("ZRANK", key, afterMember)
    if r then
      startRank = r + 1
    end -- rank resolved
  else
    local lo = redis.call("ZCOUNT", key, "-inf", "(" .. afterScoreStr)
    local hi = redis.call("ZCOUNT", key, "-inf", afterScoreStr)
    while lo < hi do
      local mid = math.floor((lo + hi) / 2)
      local elem = redis.call("ZRANGE", key, mid, mid)[1]
      if elem and elem <= afterMember then
        lo = mid + 1
      else
        hi = mid
      end -- midpoint checked
    end -- binary search done
    startRank = lo
  end -- cursor resolved
end -- start rank resolved

local raw = redis.call("ZRANGE", key, startRank, startRank + limit - 1, "WITHSCORES")
local out = {}
for i = 1, #raw, 2 do
  local member = raw[i]
  local scoreStr = raw[i + 1]
  local scoreNum = tonumber(scoreStr)
  if scoreNum and scoreNum <= maxScore then
    out[#out + 1] = member
    out[#out + 1] = scoreStr
  else
    break
  end -- score checked
end -- scan complete
return out
`)

// RecoveryCursor identifies a stable ZSET keyset position (Score, Member) inside a single
// recovery bucket so pages in one sweep never skip members under concurrent
// removals or score updates.
type RecoveryCursor struct {
	Score  float64
	Member string
}

// RecoveryDueEntry identifies a due member read from one bucket's recovery ZSET.
type RecoveryDueEntry struct {
	Bucket uint8
	Member string
	Score  float64
	Key    TurnKey
	Valid  bool
}

// RecoveryClaimOptions configures a claim on a due recovery entry.
type RecoveryClaimOptions struct {
	Now         time.Time
	ClaimTTL    time.Duration
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
}

// RecoveryClaim captures the atomic Redis coordination snapshot bound to one watchdog claim.
type RecoveryClaim struct {
	TurnKey
	// Now is set only when the caller supplied a deterministic clock.
	Now                time.Time
	Token              string
	ExpectedDeadlineMS int64
	Version            int64
	CurrentScope       ControlDeduplicationScope
	Current            string
	Closing            bool
	Cancel             *TurnCancel
	RawCancel          string
	CancelID           string
	CancelTarget       string
	Pending            []TurnControl
	cancelScope        ControlDeduplicationScope
	cancelCommand      string
}

// RecoveryClaimResult reports the atomic outcome of phase-one recovery claim.
type RecoveryClaimResult struct {
	Claim       *RecoveryClaim
	LeaseActive bool
	Skipped     bool
	Corrupt     bool
}

// RecoveryDecision specifies the phase-two CAS action to apply to a claimed recovery entry.
type RecoveryDecision struct {
	Action             RecoveryAction
	EnqueueControl     *TurnControl
	SettledRevertClock int64
	SettledTurnClock   int64
	Now                time.Time
	BaseBackoff        time.Duration
	MaxBackoff         time.Duration
}

// RecoveryApplyResult reports the atomic outcome of phase-two recovery application.
type RecoveryApplyResult struct {
	Wake      bool
	Removed   bool
	BackedOff bool
	Stale     bool
	Attempts  int64
	Delay     time.Duration
}

// After reports whether c orders strictly after other under Redis ZSET ordering (Score, Member).
func (c RecoveryCursor) After(other RecoveryCursor) bool {
	if c.Score != other.Score {
		return c.Score > other.Score
	}
	return c.Member > other.Member
}

// Cursor returns the stable ZSET keyset cursor pointing to e.
func (e RecoveryDueEntry) Cursor() RecoveryCursor {
	return RecoveryCursor{Score: e.Score, Member: e.Member}
}

// RecoveryBucketTag returns the precomputed static Redis Cluster hash tag for bucket.
func RecoveryBucketTag(bucket uint8) string {
	return recoveryBucketTags[bucket]
}

// RecoveryBucketFor deterministically maps a session key to one of the 256 buckets.
func RecoveryBucketFor(key TurnKey) uint8 {
	var raw [32]byte
	copy(raw[:16], key.TenantID[:])
	sid := key.SessionID.UUID()
	copy(raw[16:], sid[:])
	sum := sha256.Sum256(raw[:])
	return sum[0]
}

// EncodeRecoveryMember encodes a TurnKey into its canonical recovery ZSET member string.
func EncodeRecoveryMember(key TurnKey) (string, error) {
	if key.TenantID == uuid.Nil() || key.SessionID.IsZero() {
		return "", redis.ErrInvalidKey
	}
	return key.TenantID.String() + ":" + key.SessionID.String(), nil
}

// ParseRecoveryMember decodes a recovery ZSET member string back into a validated TurnKey.
// Only strictly canonical encodings matching EncodeRecoveryMember are accepted so non-canonical
// members (such as uppercase UUIDs) are treated as malformed and cleaned up by ZREM.
func ParseRecoveryMember(member string) (TurnKey, error) {
	tenantRaw, sessionRaw, ok := strings.Cut(member, ":")
	if !ok || strings.ContainsRune(sessionRaw, ':') {
		return TurnKey{}, redis.ErrInvalidKey
	}
	tenantID, err := uuid.Parse(tenantRaw)
	if err != nil || tenantID == uuid.Nil() {
		return TurnKey{}, redis.ErrInvalidKey
	}
	sessionID, err := public.ParseSessionID(sessionRaw)
	if err != nil || sessionID.IsZero() {
		return TurnKey{}, redis.ErrInvalidKey
	}
	key := TurnKey{TenantID: tenantID, SessionID: sessionID}
	canonical, err := EncodeRecoveryMember(key)
	if err != nil || canonical != member {
		return TurnKey{}, redis.ErrInvalidKey
	}
	return key, nil
}

// RecoveryKey returns the co-located recovery ZSET key for one of the 256 buckets.
func (s *TurnStore) RecoveryKey(bucket uint8) (string, error) {
	if s == nil || s.client == nil {
		return "", mapTurnErr(redis.ErrClientNotConfigured)
	}
	return s.recoveryKey(bucket), nil
}

// ScanDueRecovery scans all 256 bucket recovery sorted sets in a single DoMulti batch
// and returns entries whose score is at or before now.
func (s *TurnStore) ScanDueRecovery(ctx context.Context, now time.Time, perBucketLimit int) ([]RecoveryDueEntry, error) {
	if s == nil || s.client == nil {
		return nil, mapTurnErr(redis.ErrClientNotConfigured)
	}
	rc, err := s.client.Raw(ctx)
	if err != nil {
		return nil, mapTurnErr(err)
	}
	if now.IsZero() {
		now = time.Now()
	}
	if perBucketLimit <= 0 {
		perBucketLimit = DefaultRecoveryScanLimit
	}
	maxScore := strconv.FormatInt(now.UnixMilli(), 10)
	cmds := make(rueidis.Commands, RecoveryBucketCount)
	for bucket := range RecoveryBucketCount {
		cmds[bucket] = rc.B().Zrangebyscore().
			Key(s.recoveryKey(uint8(bucket))).
			Min("-inf").
			Max(maxScore).
			Withscores().
			Limit(0, int64(perBucketLimit)).
			Build()
	}
	replies := rc.DoMulti(ctx, cmds...)
	if len(replies) != len(cmds) {
		return nil, mapTurnErr(errReply)
	}
	return decodeRecoveryScan(replies)
}

// ScanBucketDueRecoveryAfter atomically scans up to limit due entries (score <= now) strictly
// after cursor inside a single bucket recovery ZSET. Passing nil cursor scans from the head.
func (s *TurnStore) ScanBucketDueRecoveryAfter(
	ctx context.Context,
	bucket uint8,
	now time.Time,
	cursor *RecoveryCursor,
	limit int,
) ([]RecoveryDueEntry, error) {
	if s == nil || s.client == nil {
		return nil, mapTurnErr(redis.ErrClientNotConfigured)
	}
	rc, err := s.client.Raw(ctx)
	if err != nil {
		return nil, mapTurnErr(err)
	}
	if now.IsZero() {
		now = time.Now()
	}
	if limit <= 0 {
		limit = DefaultRecoveryScanLimit
	}
	hasCursor := "0"
	afterScore := ""
	afterMember := ""
	if cursor != nil {
		hasCursor = "1"
		// Round-trip the ZSET double only at page boundaries.
		afterScore = strconv.FormatFloat(cursor.Score, 'g', -1, 64)
		afterMember = cursor.Member
	}
	scores, err := scanBucketDueRecoveryAfter.Exec(
		ctx,
		rc,
		[]string{s.recoveryKey(bucket)},
		[]string{
			strconv.FormatInt(now.UnixMilli(), 10),
			strconv.Itoa(limit),
			hasCursor,
			afterScore,
			afterMember,
		},
	).AsZScores()
	if err != nil {
		return nil, mapTurnErr(err)
	}
	return decodeRecoveryZScores(bucket, scores), nil
}

// ClaimDueRecovery executes phase one of the two-phase watchdog claim inside the session's
// Redis Cluster slot, returning an immutable snapshot bound to a unique claim token.
func (s *TurnStore) ClaimDueRecovery(ctx context.Context, key TurnKey, opts RecoveryClaimOptions) (RecoveryClaimResult, error) {
	if s == nil || s.client == nil {
		return RecoveryClaimResult{}, mapTurnErr(redis.ErrClientNotConfigured)
	}
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		return RecoveryClaimResult{}, mapTurnErr(err)
	}
	claimTTL := opts.ClaimTTL
	if claimTTL <= 0 {
		claimTTL = DefaultRecoveryClaimTTL
	}
	token := uuid.NewV4().String()
	fields, err := s.run(
		ctx,
		key,
		claimDueRecovery,
		"",
		member,
		token,
		strconv.FormatInt(max(claimTTL.Milliseconds(), 1), 10),
		recoveryTime(opts.Now),
	).AsStrSlice()
	if err != nil {
		return RecoveryClaimResult{}, mapTurnErr(err)
	}
	res, err := decodeClaimResult(key, token, fields)
	if err != nil || res.Claim == nil {
		return res, err
	}
	res.Claim.Now = opts.Now
	if !res.Corrupt {
		return res, nil
	}
	// A malformed cancellation is not a queued command. Keep its stop fence
	// intact and back off through the same CAS as an inspection failure.
	_, err = s.ApplyRecoveryClaim(ctx, *res.Claim, RecoveryDecision{
		Action: RecoveryActionBackoff, BaseBackoff: opts.BaseBackoff, MaxBackoff: opts.MaxBackoff,
	})
	return RecoveryClaimResult{Corrupt: true}, err
}

func recoveryTime(now time.Time) string {
	if now.IsZero() {
		return ""
	}
	return strconv.FormatInt(now.UnixMilli(), 10)
}

func (claim RecoveryClaim) fenceArgs(now time.Time) ([]string, error) {
	member, err := EncodeRecoveryMember(claim.TurnKey)
	if err != nil {
		return nil, mapTurnErr(err)
	}
	if claim.Token == "" || claim.ExpectedDeadlineMS <= 0 {
		return nil, ErrTurnConflict
	}
	if now.IsZero() {
		now = claim.Now
	}
	return []string{member, claim.Token, strconv.FormatInt(claim.ExpectedDeadlineMS, 10), recoveryTime(now)}, nil
}

// VerifyRecoveryClaim rechecks ownership after reading the PostgreSQL baseline
// and before locking the session row. It does not extend the claim or lease.
func (s *TurnStore) VerifyRecoveryClaim(ctx context.Context, claim RecoveryClaim) (bool, error) {
	if s == nil || s.client == nil {
		return false, mapTurnErr(redis.ErrClientNotConfigured)
	}
	args, err := claim.fenceArgs(claim.Now)
	if err != nil {
		return false, err
	}
	return status(s.run(ctx, claim.TurnKey, verifyRecoveryClaim, "", args...))
}

// ApplyRecoveryClaim executes phase two of the watchdog protocol, atomically verifying that
// the claim token, expired lease, ZSET deadline, and coordination snapshot remain unchanged
// before removing, clearing cancellation, backing off, or enqueuing an internal recovery control.
func (s *TurnStore) ApplyRecoveryClaim(ctx context.Context, claim RecoveryClaim, decision RecoveryDecision) (RecoveryApplyResult, error) {
	if s == nil || s.client == nil {
		return RecoveryApplyResult{}, mapTurnErr(redis.ErrClientNotConfigured)
	}
	args, err := claim.fenceArgs(decision.Now)
	if err != nil {
		return RecoveryApplyResult{}, err
	}
	ctrl := decision.EnqueueControl
	if ctrl != nil && (decision.Action != RecoveryActionWake || ctrl.Scope != ScopeSystem || !ctrl.validAdmission()) {
		return RecoveryApplyResult{}, ErrTurnConflict
	}
	args = buildApplyRecoveryArgs(args, claim, decision)
	fields, err := s.runSuffixes(ctx, claim.TurnKey, applyRecoveryClaim, recoveryApplySuffixes(claim, ctrl), args...).AsStrSlice()
	if err != nil {
		return RecoveryApplyResult{}, mapTurnErr(err)
	}
	return decodeApplyResult(fields)
}

func recoveryApplySuffixes(claim RecoveryClaim, ctrl *TurnControl) []string {
	var suffixes []string
	if ctrl != nil {
		suffixes = append(suffixes, ctrl.suffixes()...)
	}
	owner := TurnControl{Scope: claim.CurrentScope, MessageID: claim.Current}
	suffixes = append(suffixes, owner.suffixes()...)
	for _, c := range claim.Pending {
		if !c.Corrupted && c.MessageID != "" {
			suffixes = append(suffixes, c.suffixes()[0])
		}
	}
	return suffixes
}

func buildApplyRecoveryArgs(args []string, claim RecoveryClaim, decision RecoveryDecision) []string {
	baseBackoff, maxBackoff := normalizeRecoveryBackoff(decision.BaseBackoff, decision.MaxBackoff)
	closingFlag := ""
	if claim.Closing {
		closingFlag = "1"
	}
	var id, expected, digest, raw, delivery string
	if ctrl := decision.EnqueueControl; ctrl != nil {
		id = ctrl.MessageID
		expected, digest = ctrl.identity()
		raw, delivery = ctrl.envelope(expected)
	}
	args = append(args,
		string(decision.Action),
		strconv.FormatInt(claim.Version, 10),
		claim.Current,
		closingFlag,
		string(claim.CurrentScope.normalized()),
		string(claim.cancelScope.normalized()),
		claim.RawCancel,
		claim.CancelID,
		claim.CancelTarget,
		claim.cancelCommand,
		strconv.Itoa(maxInternalControls),
		strconv.FormatInt(max(baseBackoff.Milliseconds(), 1), 10),
		strconv.FormatInt(max(maxBackoff.Milliseconds(), 1), 10),
		strconv.FormatInt(decision.SettledRevertClock, 10),
		strconv.FormatInt(decision.SettledTurnClock, 10),
		id, expected, digest, raw, delivery,
	)
	for _, c := range claim.Pending {
		args = append(args, c.Raw)
	}
	return args
}

// RemoveRecoveryMember removes a malformed or misplaced member (including an empty string
// member) from a bucket recovery ZSET.
func (s *TurnStore) RemoveRecoveryMember(ctx context.Context, bucket uint8, member string) error {
	if s == nil || s.client == nil {
		return mapTurnErr(redis.ErrClientNotConfigured)
	}
	rc, err := s.client.Raw(ctx)
	if err != nil {
		return mapTurnErr(err)
	}
	if err = rc.Do(ctx, rc.B().Zrem().Key(s.recoveryKey(bucket)).Member(member).Build()).Error(); err != nil {
		return mapTurnErr(err)
	}
	return nil
}

func (s *TurnStore) recoveryKey(bucket uint8) string {
	return s.prefix + "{" + recoveryBucketTags[bucket] + "}" + recoverySuffix
}

func decodeRecoveryScan(replies []rueidis.RedisResult) ([]RecoveryDueEntry, error) {
	var entries []RecoveryDueEntry
	var firstErr error
	for i, reply := range replies {
		zscores, err := reply.AsZScores()
		if err != nil {
			if firstErr == nil {
				firstErr = mapTurnErr(err)
			}
			continue
		}
		entries = append(entries, decodeRecoveryZScores(uint8(i), zscores)...)
	}
	return entries, firstErr
}

func decodeRecoveryZScores(bucket uint8, zscores []rueidis.ZScore) []RecoveryDueEntry {
	entries := make([]RecoveryDueEntry, 0, len(zscores))
	for _, z := range zscores {
		key, parseErr := ParseRecoveryMember(z.Member)
		valid := parseErr == nil && RecoveryBucketFor(key) == bucket
		entries = append(entries, RecoveryDueEntry{
			Bucket: bucket,
			Member: z.Member,
			Score:  z.Score,
			Key:    key,
			Valid:  valid,
		})
	}
	return entries
}

func normalizeRecoveryBackoff(baseBackoff, maxBackoff time.Duration) (time.Duration, time.Duration) {
	if baseBackoff <= 0 {
		baseBackoff = DefaultRecoveryBaseBackoff
	}
	if maxBackoff <= 0 {
		maxBackoff = DefaultRecoveryMaxBackoff
	}
	if maxBackoff < baseBackoff {
		maxBackoff = baseBackoff
	}
	return baseBackoff, maxBackoff
}

func decodeClaimResult(key TurnKey, token string, fields []string) (RecoveryClaimResult, error) {
	if len(fields) == 0 {
		return RecoveryClaimResult{}, mapTurnErr(errReply)
	}
	switch fields[0] {
	case "skipped":
		return RecoveryClaimResult{Skipped: true}, nil
	case "lease_active":
		return RecoveryClaimResult{LeaseActive: true}, nil
	case "claimed":
		return decodeClaimedSnapshot(key, token, fields)
	default:
		return RecoveryClaimResult{}, mapTurnErr(errReply)
	}
}

func decodeClaimedSnapshot(key TurnKey, token string, fields []string) (RecoveryClaimResult, error) {
	const header = 12
	if len(fields) < header {
		return RecoveryClaimResult{}, mapTurnErr(errReply)
	}
	deadlineMS, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || deadlineMS <= 0 {
		return RecoveryClaimResult{}, mapTurnErr(errReply)
	}
	version, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || version < 0 {
		return RecoveryClaimResult{}, mapTurnErr(errReply)
	}
	// Reject a corrupt counter before inspection; only Redis advances it on apply.
	if attempts, parseErr := strconv.ParseInt(fields[5], 10, 64); parseErr != nil || attempts < 0 {
		return RecoveryClaimResult{}, mapTurnErr(errReply)
	}
	claim := &RecoveryClaim{
		TurnKey:            key,
		Token:              token,
		ExpectedDeadlineMS: deadlineMS,
		Version:            version,
		Current:            fields[3],
		CurrentScope:       ControlDeduplicationScope(fields[9]),
		Closing:            fields[4] == "1",
		RawCancel:          fields[6],
		CancelID:           fields[7],
		CancelTarget:       fields[8],
		cancelScope:        ControlDeduplicationScope(fields[10]),
		cancelCommand:      fields[11],
		Pending:            decodePendingControls(fields[header:], version),
	}
	if claim.RawCancel != "" {
		claim.Cancel, err = decodeTurnCancel(claim.RawCancel, claim.CancelID, claim.CancelTarget, fields[10], claim.cancelCommand)
	}
	return RecoveryClaimResult{Claim: claim, Corrupt: err != nil}, nil
}

func decodeApplyResult(fields []string) (RecoveryApplyResult, error) {
	if len(fields) != 3 {
		return RecoveryApplyResult{}, mapTurnErr(errReply)
	}
	attempts, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return RecoveryApplyResult{}, mapTurnErr(errReply)
	}
	delayMS, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return RecoveryApplyResult{}, mapTurnErr(errReply)
	}
	out := RecoveryApplyResult{
		Attempts: attempts,
		Delay:    time.Duration(delayMS) * time.Millisecond,
	}
	switch fields[0] {
	case "stale":
		out.Stale = true
	case "removed":
		out.Removed = true
	case "woken":
		out.Wake = true
	case "backed_off":
		out.BackedOff = true
	case replyConflict:
		return RecoveryApplyResult{}, ErrTurnConflict
	case "queue_full":
		return RecoveryApplyResult{}, ErrTurnQueueFull
	default:
		return RecoveryApplyResult{}, mapTurnErr(errReply)
	}
	return out, nil
}
