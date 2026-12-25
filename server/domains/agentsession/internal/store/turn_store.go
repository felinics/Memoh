package store

import (
	"context"
	"errors"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	controlsSuffix            = ":controls"
	retentionSeconds          = "600"
	aliasRetentionSeconds     = "86400"
	safetyTTLSeconds          = "7200"
	maxStreamLen              = "4096"
	maxPendingControls        = 64
	maxPendingControlElements = "192"
	framePageSize             = 128
)

// Only the combined channel receives stream frames. State listeners also
// wake for every queue change. refreshTTL enforces a finite backstop TTL
// on active keys without shortening longer retention windows (such as 24h aliases).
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
`

const sessionKeys = signals + `
local state, lease, controls, receipt, stream = unpack(KEYS)
`

var (
	ErrTurnConflict  = errors.New("turnstore: conflicting control or session version")
	ErrTurnLeaseLost = errors.New("turnstore: lease expired or replaced")
	ErrTurnQueueFull = errors.New("turnstore: pending control queue is full")
	errReply         = errors.New("turnstore: invalid Redis reply")
)

type TurnKey struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
}

type TurnLease struct {
	TurnKey
	Token string
}

type TurnControl struct {
	MessageID         string
	ExpectedTurnClock int64
	Payload           string
	// Intent is the original input before resolving defaults and binding a
	// predecessor. Omit it when Payload already describes the caller's intent.
	Intent string
}

// AdmissionState describes a prior receipt or the acknowledged turn for a new intent.
type AdmissionState struct {
	Admitted bool
	Consumed bool
	Current  string
}

type TurnSnapshot struct {
	MessageID string
	Pending   []TurnControl
	Stop      *domain.CompletedFailurePayload
	Running   bool
	Phase     string
	Version   string
}

type TurnFrame struct {
	Offset  string
	Payload string
}

// TurnResult carries the settled clock and customer-visible outcome.
type TurnResult struct {
	Clock int64
	Code  string
	// Notice is the explicit failure notice committed to history, never an internal error.
	Notice string
}

// TurnPage keeps the resolved stream ID for the next read. It starts as the
// requested ID and changes only if the worker joins it to another stream.
type TurnPage struct {
	StreamID string
	Frames   []TurnFrame
	Result   *TurnResult
}

// TurnStore coordinates session writers and transient chat output in Redis.
type TurnStore struct {
	client *redis.Client
	prefix string
}

func NewTurnStore(client *redis.Client) *TurnStore {
	// Session keys carry a per-session Redis Cluster hash tag so all keys of
	// one session stay in the same slot while sessions spread across all slots.
	return &TurnStore{client: client, prefix: client.Key("agentsession:")}
}

// Active reports queued or in-flight work, independent of lease ownership.
func (v TurnSnapshot) Active() bool {
	return v.MessageID != "" || len(v.Pending) != 0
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
	if key.TenantID == uuid.Nil() || key.SessionID.IsZero() {
		return "", redis.ErrInvalidKey
	}
	return s.prefix + "{" + key.TenantID.String() + ":" + key.SessionID.String() + "}", nil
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
	state, err := s.stateKey(key)
	if err != nil {
		return rueidis.NewErrorResult(err)
	}
	rc, err := s.client.Raw(ctx)
	if err != nil {
		return rueidis.NewErrorResult(err)
	}
	keys := make([]string, 3, 3+len(suffixes))
	keys[0], keys[1], keys[2] = state, state+":lease", state+controlsSuffix
	for _, suffix := range suffixes {
		keys = append(keys, state+suffix)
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
		errors.Is(err, ErrTurnConflict) || errors.Is(err, ErrTurnLeaseLost) || errors.Is(err, ErrTurnQueueFull) {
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
