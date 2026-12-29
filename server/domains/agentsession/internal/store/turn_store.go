package store

import (
	"context"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	// SessionSafetyTTL is the finite backstop TTL applied to per-session Redis keys
	// (state, controls, receipts, streams). Watchdog sweep/backoff windows must stay
	// well below this TTL so unprogressed sessions are refreshed before keys expire.
	SessionSafetyTTL = 7200 * time.Second

	turnStoreKeyNamespace     = "agentsession:v2:"
	controlsSuffix            = ":controls"
	recoverySuffix            = ":recovery"
	retentionSeconds          = "600"
	aliasRetentionSeconds     = "86400"
	safetyTTLSeconds          = "7200"
	leaseTTLMillis            = "20000"
	defaultBackoffBaseMillis  = "15000"
	defaultBackoffMaxMillis   = "300000"
	maxStreamLen              = "4096"
	maxPendingControls        = 64
	maxInternalControls       = maxPendingControls + 4
	framePageSize             = 128
	internalIDPrefix          = "sys:"
	internalEventIDPrefix     = "sys:event:"
	internalTimeoutIDPrefix   = "sys:timeout:"
	internalScheduleIDPrefix  = "sys:schedule:"
	turnCancelTargetPrefix    = "turn:"
	messageCancelTargetPrefix = "msg:"
	replyConflict             = "conflict"

	ScopeClient ControlDeduplicationScope = "client"
	ScopeSystem ControlDeduplicationScope = "system"
)

// Only the combined channel receives stream frames. State listeners also
// wake for every queue change. refreshTTL enforces a finite backstop TTL
// on per-session keys without shortening longer retention windows (such as 24h aliases).
// Never call EXPIRE or refreshTTL on KEYS[4] (the shared bucket recovery ZSET).
const signals = `
local function notify(key, queue)
  if queue then redis.call("PUBLISH", queue, "") end
  redis.call("PUBLISH", key, "")
  redis.call("PUBLISH", key .. ":state", "")
end
local function refreshTTL(k)
  local t = redis.call("TTL", k)
  if t == -1 or (t >= 0 and t < ` + safetyTTLSeconds + `) then
    redis.call("EXPIRE", k, ` + safetyTTLSeconds + `)
  end
  return t
end
local function nowMillis()
  local t = redis.call("TIME")
  return tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
end
local function backoffMillis(attempts, baseDelay, maxDelay)
  if attempts <= 0 then return 0 end
  local delay = baseDelay
  local exp = math.min(attempts - 1, 30)
  for _ = 1, exp do
    delay = math.min(delay * 2, maxDelay)
  end
  return math.min(delay, maxDelay)
end
local function hasPendingWork(state, controls)
  local current = redis.call("HGET", state, "current")
  if current and current ~= "" then return true end
  if redis.call("LLEN", controls) > 0 then return true end
  local cancel = redis.call("HGET", state, "cancel")
  return cancel and cancel ~= ""
end
local function syncRecovery(state, lease, controls, recovery, member, floorDelay)
  local pttl = redis.call("PTTL", lease)
  if pttl > 0 then
    local delay = pttl
    if floorDelay and floorDelay > delay then delay = floorDelay end
    redis.call("ZADD", recovery, nowMillis() + delay, member)
    return
  end
  if hasPendingWork(state, controls) then
    local delay = floorDelay or 0
    redis.call("ZADD", recovery, nowMillis() + delay, member)
    return
  end
  redis.call("ZREM", recovery, member)
end
`

// KEYS[1..4] are fixed across every multi-key Lua script:
//
//	KEYS[1] = session state hash
//	KEYS[2] = session lease key
//	KEYS[3] = session pending control list
//	KEYS[4] = shared bucket recovery sorted set (never EXPIRE or refreshTTL)
//	KEYS[5+] = optional per-session receipt and stream keys
const sessionKeyBindings = `
local state, lease, controls, recovery, receipt, stream = unpack(KEYS)
`

const sessionKeys = signals + sessionKeyBindings

var (
	ErrTurnConflict         = errors.New("turnstore: conflicting control or session version")
	ErrTurnDeliveryMismatch = errors.New("turnstore: receipt belongs to a different delivery")
	ErrTurnLeaseLost        = errors.New("turnstore: lease expired or replaced")
	ErrTurnQueueFull        = errors.New("turnstore: pending control queue is full")
	errReply                = errors.New("turnstore: invalid Redis reply")
)

type TurnKey struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
}

type TurnLease struct {
	TurnKey
	Token string
}

// ControlDeduplicationScope separates client and system admissions with the same ID.
type ControlDeduplicationScope string

type TurnControl struct {
	// SessionScoped lets a version-bound client intent find its original
	// receipt even after the server observes a later turn.
	SessionScoped     bool
	Scope             ControlDeduplicationScope
	MessageID         string
	ExpectedTurnClock int64
	Payload           string
	// Intent is the original input before resolving defaults and binding a
	// predecessor. Omit it when Payload already describes the caller's intent.
	Intent string
	// Snapshot fields identify an exact list element, even when its envelope is unreadable.
	Index     int
	Version   int64
	Raw       string
	Corrupted bool
}

// DispatchCheckStatus reports the authoritative pre-dispatch coordination state
// evaluated atomically by VerifyDispatch without mutating Redis.
type DispatchCheckStatus int

// RecoveryAction selects the atomic Redis CAS mutation applied after PostgreSQL state inspection.
type RecoveryAction string

// TurnCancel records an accepted cancellation intent together with its stable stop identity.
type TurnCancel struct {
	StopID          string
	CommandID       string // Interrupted manual summary, distinct from the user's stop.
	TargetScope     ControlDeduplicationScope
	TargetMessageID string
	Reason          domain.CompletedFailurePayload
	// MessageID pins an accepted turn-targeted customer stop across lease takeovers.
	MessageID string
	Target    *TurnTarget
}

// TurnTarget addresses a session turn by its revert and turn clocks.
type TurnTarget struct {
	RevertClock int64
	TurnClock   int64
}

// TurnCancelAuth carries the primary-database-verified turn identity and previously observed
// Redis execution owner used to fence target-based cancellation atomically in Redis.
type TurnCancelAuth struct {
	ObservedCurrent  string
	TurnOpen         bool
	IsSystemTurn     bool
	OriginTurnClock  int64
	CurrentTurnClock int64
}

// AdmissionState describes a prior receipt or the acknowledged turn for a new intent.
type AdmissionState struct {
	Admitted bool
	Consumed bool
	Current  string
}

type TurnSnapshot struct {
	MessageID string
	Scope     ControlDeduplicationScope
	Pending   []TurnControl
	Cancel    *TurnCancel
	Running   bool
	Phase     string
	Version   int64
	// InputRejected distinguishes a failed pre-Ack input from a standalone control receipt.
	InputRejected bool
	// ActiveTarget is the interval published with this execution, or nil before clock publication.
	ActiveTarget *InternalTurnTarget
}

type TurnFrame struct {
	Offset  string
	Payload string
}

// TurnResult carries the settled clock and customer-visible outcome.
type TurnResult struct {
	Clock int64
	// RevertClock optionally records the revert generation at settlement so stale
	// target cancellations from older generations remain fenced in Redis.
	RevertClock int64
	Code        string
	// Notice is the explicit failure notice committed to history, never an internal error.
	Notice string
	// InputRejected projects a rejected user input without a completed turn.
	InputRejected bool
}

// TurnPage keeps the resolved stream ID for the next read. It starts as the
// requested ID and changes only if the worker joins it to another stream.
type TurnPage struct {
	StreamID string
	Frames   []TurnFrame
	Result   *TurnResult
}

// SilentReleaseResult reports the atomic outcome of popping a stale or invalid
// unacknowledged internal system control without clearing an independent cancellation.
type SilentReleaseResult struct {
	MoreWork      bool
	CancelPending bool
}

// DeferSystemControlParams specifies the exact queued dynamic system control head to defer
// back to its durable producer without marking its receipt permanently consumed.
type DeferSystemControlParams struct {
	Control         TurnControl
	ExpectedCurrent string
	// RetryTimer allows redelivery before the deadline or while the customer still owns the turn.
	RetryTimer bool
}

// DeferSystemControlResult reports the atomic outcome of deferring a retryable dynamic system control.
type DeferSystemControlResult struct {
	MoreWork      bool
	CancelPending bool
}

// InternalTurnTarget binds an internal system-awakened owner to its revert generation,
// primary-persisted origin turn clock, and active PG turn clock.
type InternalTurnTarget struct {
	RevertClock     int64
	OriginTurnClock int64
	TurnClock       int64
}

// TurnStore coordinates session writers, recovery indices, and transient chat output in Redis.
type TurnStore struct {
	client        *redis.Client
	prefix        string
	scheduleWaits func(context.Context, TurnKey, []domain.PendingToolCall) error
}

func (s ControlDeduplicationScope) normalized() ControlDeduplicationScope {
	if s == "" {
		return ScopeClient
	}
	return s
}

// NewInternalOwnerID allocates a stable non-customer-UUID execution owner ID for system-awakened turns.
func NewInternalOwnerID() string {
	return internalIDPrefix + uuid.NewV7().String()
}

// IsInternalID reports whether id uses the internal system prefix rather than a customer UUID.
func IsInternalID(id string) bool {
	return strings.HasPrefix(id, internalIDPrefix) && len(id) > len(internalIDPrefix)
}

// NewTurnStore constructs a TurnStore using the versioned 256-bucket hash-tag key prefix.
//
// Rollout constraint: legacy "agentsession:" workers and v2 "agentsession:v2:" workers
// must never serve the same session concurrently because their leases, control queues,
// receipts, and Pub/Sub channels live under distinct keys. Deployment must pause new
// admissions, drain active legacy executions and queues, stop legacy workers, and then
// switch traffic onto the v2 prefix.
func NewTurnStore(client *redis.Client) *TurnStore {
	return &TurnStore{
		client: client,
		prefix: client.Key(turnStoreKeyNamespace),
	}
}

// Active reports queued, in-flight, or pending-cancellation work, independent of lease ownership.
func (v TurnSnapshot) Active() bool {
	return v.MessageID != "" || len(v.Pending) != 0 || v.Cancel != nil
}

// StateKey returns the bucketed Redis hash key for a session.
func (s *TurnStore) StateKey(key TurnKey) (string, error) {
	if s == nil || s.client == nil {
		return "", mapTurnErr(redis.ErrClientNotConfigured)
	}
	state, err := s.stateKey(key)
	if err != nil {
		return "", mapTurnErr(err)
	}
	return state, nil
}

// Subscribe waits for SUBSCRIBE confirmation. Read after subscribing and again on
// every signal (including reconnect). The caller owns the subscription, not the bus.
func (s *TurnStore) Subscribe(ctx context.Context, key TurnKey) (*redis.SignalSubscription, error) {
	return s.subscribe(ctx, key, "")
}

// SubscribeState invalidates a session mirror without waking it for each delta.
func (s *TurnStore) SubscribeState(ctx context.Context, key TurnKey) (*redis.SignalSubscription, error) {
	return s.subscribe(ctx, key, ":state")
}

// SubscribeControl wakes workers for queue changes and stop requests only.
func (s *TurnStore) SubscribeControl(ctx context.Context, key TurnKey) (*redis.SignalSubscription, error) {
	return s.subscribe(ctx, key, controlsSuffix)
}

func (s *TurnStore) stateKey(key TurnKey) (string, error) {
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		return "", err
	}
	bucket := RecoveryBucketFor(key)
	return s.prefix + "{" + recoveryBucketTags[bucket] + "}:" + member, nil
}

func (s *TurnStore) keysFor(key TurnKey, suffixes []string) ([]string, error) {
	member, err := EncodeRecoveryMember(key)
	if err != nil {
		return nil, err
	}
	bucket := RecoveryBucketFor(key)
	tag := recoveryBucketTags[bucket]
	state := s.prefix + "{" + tag + "}:" + member
	recovery := s.prefix + "{" + tag + "}" + recoverySuffix
	keys := make([]string, 4, 4+len(suffixes))
	keys[0], keys[1], keys[2], keys[3] = state, state+":lease", state+controlsSuffix, recovery
	for _, suffix := range suffixes {
		keys = append(keys, state+suffix)
	}
	return keys, nil
}

func (s *TurnStore) subscribe(ctx context.Context, key TurnKey, suffix string) (*redis.SignalSubscription, error) {
	if s == nil || s.client == nil {
		return nil, mapTurnErr(redis.ErrClientNotConfigured)
	}
	state, err := s.stateKey(key)
	if err != nil {
		return nil, mapTurnErr(err)
	}
	bus := s.client.PubSub()
	if bus == nil {
		return nil, mapTurnErr(redis.ErrClientNotConfigured)
	}
	sub, err := bus.SubscribeSignal(ctx, state+suffix)
	if err != nil {
		return nil, mapTurnErr(err)
	}
	return sub, nil
}

func (s *TurnStore) run(ctx context.Context, key TurnKey, script *rueidis.Lua, messageID string, args ...string) rueidis.RedisResult {
	var extra []string
	if messageID != "" {
		extra = []string{":receipt:" + messageID, ":stream:" + messageID}
	}
	return s.runSuffixes(ctx, key, script, extra, args...)
}

func (s *TurnStore) runSuffixes(ctx context.Context, key TurnKey, script *rueidis.Lua, suffixes []string, args ...string) rueidis.RedisResult {
	if s == nil || s.client == nil {
		return rueidis.NewErrorResult(redis.ErrClientNotConfigured)
	}
	keys, err := s.keysFor(key, suffixes)
	if err != nil {
		return rueidis.NewErrorResult(err)
	}
	rc, err := s.client.Raw(ctx)
	if err != nil {
		return rueidis.NewErrorResult(err)
	}
	return script.Exec(ctx, rc, keys, args)
}

func status(reply rueidis.RedisResult) (bool, error) {
	n, err := reply.AsInt64()
	if err != nil {
		return false, mapTurnErr(err)
	}
	switch n {
	case -1:
		return false, ErrTurnConflict
	case -2:
		return false, ErrTurnLeaseLost
	case -3:
		return false, context.Canceled
	case -4:
		return false, ErrTurnQueueFull
	case -5:
		return false, ErrTurnDeliveryMismatch
	case 0, 1:
		return n == 1, nil
	default:
		return false, mapTurnErr(errReply)
	}
}

func mapTurnErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrTurnConflict) || errors.Is(err, ErrTurnDeliveryMismatch) ||
		errors.Is(err, ErrTurnLeaseLost) || errors.Is(err, ErrTurnQueueFull) {
		return err
	}
	if _, ok := errors.AsType[*apperr.Error](err); ok {
		return err
	}
	if errors.Is(err, redis.ErrInvalidKey) {
		return apperr.WrapFieldError(
			err,
			public.CodeInvalidInput,
			"invalid turn session key",
			"session_id",
			apperr.ViolationInvalidFormat,
			"tenant_id and session_id must be nonzero",
		)
	}
	return apperr.Wrap(err, apperr.KindDependency, public.CodeStoreFailed, "turn coordination store unavailable")
}
