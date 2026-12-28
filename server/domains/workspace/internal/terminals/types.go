// Package terminals stores short-lived terminal execution metadata, dispatch
// claims, liveness deadlines, and pending completion notifications in Redis.
// PostgreSQL remains authoritative for registrations, credentials, and event delivery.
package terminals

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/redis/rueidis"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

const (
	// DefaultBuckets is the fixed number of Redis Cluster hash-tag buckets.
	DefaultBuckets = 16
	// MaxLiveBatch matches the per-daemon live execution heartbeat cap.
	MaxLiveBatch = 512
	// DefaultListLimit is used when ListQuery.Limit is zero.
	DefaultListLimit = 50
	// MaxListLimit caps one List page size.
	MaxListLimit = 200
	// DefaultSweepLimit is used when a Sweep or Due caller passes zero.
	DefaultSweepLimit = 64
	// MaxSweepLimit caps one bounded Sweep or Due call.
	MaxSweepLimit = 256
	// DefaultLivenessTimeout marks unrenewed active attempts lost after 60s on Redis TIME.
	DefaultLivenessTimeout = 60 * time.Second
	// DefaultRetentionTTL retains finished or lost metadata and recent entries for 10 minutes.
	DefaultRetentionTTL = 600 * time.Second
	// DefaultDedupTTL retains execution-ID anti-collision state independently of metadata retention.
	DefaultDedupTTL = 24 * time.Hour
	// DefaultNotifyClaimLease prevents concurrent watchdogs from retrying the same notification simultaneously.
	DefaultNotifyClaimLease = 15 * time.Second

	renewBatchSize = 64
	maxListScans   = 4
	maxStopIDs     = 256
	maxStopIDLen   = 128

	livenessMs    = int64(DefaultLivenessTimeout / time.Millisecond)
	retentionMs   = int64(DefaultRetentionTTL / time.Millisecond)
	dedupMs       = int64(DefaultDedupTTL / time.Millisecond)
	notifyLeaseMs = int64(DefaultNotifyClaimLease / time.Millisecond)

	// StateRegistered marks a fresh, unclaimed execution attempt.
	StateRegistered State = "registered"
	// StateDispatched marks an attempt whose single spawn claim was consumed.
	StateDispatched State = "dispatched"
	// StateRunning marks a dispatched attempt confirmed live by daemon renewal.
	StateRunning State = "running"
	// StateFinished marks a confirmed outcome (exit, kill, timeout, died, or start_failed).
	StateFinished State = "finished"
	// StateLost marks an attempt whose liveness deadline elapsed without confirmation.
	StateLost State = "lost"
	// StateCanceled marks an unclaimed attempt canceled by Stop before dispatch.
	StateCanceled State = "canceled"

	// FinishRecorded means Finish wrote the first terminal outcome and queued a notification.
	FinishRecorded FinishOutcome = "recorded"
	// FinishCorrectedLoss means a late confirmed outcome replaced a retained loss without extending retention or re-notifying.
	FinishCorrectedLoss FinishOutcome = "corrected_loss"
	// FinishDuplicate means the exact same final event was already recorded.
	FinishDuplicate FinishOutcome = "duplicate"
	// FinishAlreadyFinished means another confirmed outcome was already stored first.
	FinishAlreadyFinished FinishOutcome = "already_finished"

	// StopCanceled means an unclaimed attempt was canceled before dispatch and must not be started.
	StopCanceled StopOutcome = "canceled"
	// StopDispatched means the stop ID was consumed once for a dispatched/running attempt and tool access was revoked.
	StopDispatched StopOutcome = "dispatched"
	// StopDuplicate means the stop ID was already consumed and must not be resent.
	StopDuplicate StopOutcome = "duplicate"
	// StopAlreadyTerminal means the attempt already finished, canceled, or turned lost.
	StopAlreadyTerminal StopOutcome = "already_terminal"
)

var (
	// ErrNotConfigured reports a nil store or uninitialized Redis client.
	ErrNotConfigured = errors.New("terminals: redis client is not configured")
	// ErrInvalidInput reports a zero identifier, invalid field, or disallowed state transition input.
	ErrInvalidInput = errors.New("terminals: invalid terminal request")
	// ErrNotFound reports a missing or expired terminal record.
	ErrNotFound = errors.New("terminals: terminal record not found")
	// ErrCollision reports a Register attempt for an execution ID already seen.
	ErrCollision = errors.New("terminals: execution id already registered")
	// ErrBindingMismatch reports a mismatched tenant, workspace, credential, boot, epoch, or revision.
	ErrBindingMismatch = errors.New("terminals: terminal binding mismatch")
	// ErrAlreadyClaimed reports a repeated Claim on an attempt already consumed.
	ErrAlreadyClaimed = errors.New("terminals: spawn already claimed")
	// ErrExpired reports a Claim or Register whose expiry window has passed on Redis TIME.
	ErrExpired = errors.New("terminals: claim window expired")
	// ErrTerminal reports an operation rejected because the attempt already ended or was lost.
	ErrTerminal = errors.New("terminals: terminal already reached an outcome")
	// ErrLimit reports an exceeded internal state cap such as distinct stop IDs.
	ErrLimit = errors.New("terminals: terminal state limit exceeded")
	// ErrCorrupt reports an unreadable or inconsistent Redis record.
	ErrCorrupt = errors.New("terminals: corrupt terminal record")
	// ErrUnavailable reports a Redis failure; callers must fail closed.
	ErrUnavailable = errors.New("terminals: redis terminal store unavailable")
)

// State describes the lifecycle state persisted in Redis.
type State string

// FinishOutcome classifies the effect of a Finish call.
type FinishOutcome string

// StopOutcome classifies the effect of a Stop call.
type StopOutcome string

// Store manages short-lived terminal records in fixed-bucket, same-slot Redis keys.
type Store struct {
	client *redis.Client
	prefix string
}

// Record pairs the domain execution view with Redis-only dispatch, liveness, and notification metadata.
type Record struct {
	domain.Execution
	State           State
	ConnectionEpoch uint64
	LastEpoch       uint64
	AccessRevision  int64
	ClaimExpiresAt  time.Time
	StartConfirmed  bool
	StartedAt       time.Time
	DueAt           time.Time
	NotifyEventID   uuid.UUID
	NotifyAcked     bool
	RetainUntil     time.Time
}

// RegisterRequest registers one fresh terminal attempt before spawn dispatch.
// Script, environment, working directory, stdin, output, and plaintext tokens are never supplied here.
type RegisterRequest struct {
	Execution       domain.Execution
	ConnectionEpoch uint64
	AccessRevision  int64
	ExpiresAt       time.Time
}

// ClaimRequest consumes the single spawn permission of a registered attempt.
type ClaimRequest struct {
	TenantID        uuid.UUID
	WorkspaceID     public.WorkspaceID
	ExecutionID     domain.ExecutionID
	CredentialID    domain.CredentialID
	BootSequence    uint64
	ConnectionEpoch uint64
	AccessRevision  int64
}

// RenewRequest confirms and renews live executions reported by an authenticated connection on the original boot.
type RenewRequest struct {
	TenantID        uuid.UUID
	WorkspaceID     public.WorkspaceID
	CredentialID    domain.CredentialID
	BootSequence    uint64
	ConnectionEpoch uint64
	LiveIDs         []domain.ExecutionID
}

// RenewedTool carries the execution ID and tool proof digest of an active,
// non-revoked execution renewed during a batch heartbeat.
type RenewedTool struct {
	ExecutionID domain.ExecutionID
	ProofHash   [sha256.Size]byte
}

// RenewResult reports which IDs were renewed, which were missed, and which active
// non-revoked executions need their tool index entries refreshed or restored.
type RenewResult struct {
	Renewed      []domain.ExecutionID
	Missed       []domain.ExecutionID
	RenewedTools []RenewedTool
}

// FinishRequest records a confirmed terminal outcome or corrects a retained loss.
type FinishRequest struct {
	// OnlyUnclaimed fences a pre-dispatch rejection against a competing claim.
	OnlyUnclaimed bool
	TenantID      uuid.UUID
	WorkspaceID   public.WorkspaceID
	ExecutionID   domain.ExecutionID
	CredentialID  domain.CredentialID
	BootSequence  uint64
	EventID       string
	Result        domain.ExecutionResult
}

// FinishResult carries the stored record, outcome classification, and any newly created notification.
type FinishResult struct {
	Record       Record
	Outcome      FinishOutcome
	Notification *PendingNotification
}

// StopRequest consumes one explicit stop request ID.
type StopRequest struct {
	TenantID    uuid.UUID
	WorkspaceID public.WorkspaceID
	ExecutionID domain.ExecutionID
	StopID      string
}

// StopResult describes whether the caller should send one kill command (never on duplicates or canceled starts).
type StopResult struct {
	Record       Record
	Outcome      StopOutcome
	ShouldSend   bool
	Notification *PendingNotification
}

// ListQuery pages recent executions for one tenant and workspace in (CreatedAt DESC, ID DESC) order.
type ListQuery struct {
	TenantID    uuid.UUID
	WorkspaceID public.WorkspaceID
	Limit       int
	Cursor      string
}

// ListPage returns one page of live or retained records plus an optional next cursor.
type ListPage struct {
	Items      []Record
	NextCursor string
}

// PendingNotification identifies one unacknowledged completion or loss event waiting for PG PublishTx.
type PendingNotification struct {
	TenantID    uuid.UUID
	WorkspaceID public.WorkspaceID
	ExecutionID domain.ExecutionID
	EventID     uuid.UUID
	RecordedAt  time.Time
	Attempts    int64
}

// SweepResult summarizes one bounded watchdog pass over a single bucket.
type SweepResult struct {
	Lost          []PendingNotification
	Notifications []PendingNotification
	Reaped        int
	Orphans       int
}

type scopeKeys struct {
	bucketPrefix string
	scopePrefix  string
	due          string
	pending      string
	reap         string
	recent       string
}

// New constructs a Store backed by client. A nil or uninitialized client causes every method to return ErrNotConfigured.
func New(client *redis.Client) *Store {
	if client == nil {
		return &Store{}
	}
	return &Store{
		client: client,
		prefix: client.Key("term:"),
	}
}

// Bucket maps a tenant and workspace deterministically to a fixed hash-tag bucket in [0, DefaultBuckets).
func Bucket(tenantID uuid.UUID, workspaceID public.WorkspaceID) int {
	sum := sha256.Sum256([]byte(tenantID.String() + ":" + workspaceID.String()))
	return int(sum[0]) % DefaultBuckets
}

// BucketCount returns the fixed number of Redis Cluster hash-tag buckets.
func (*Store) BucketCount() int {
	return DefaultBuckets
}

func (s *Store) ready(ctx context.Context) (rueidis.Client, error) {
	if s == nil || s.client == nil || !s.client.Enabled() {
		return nil, ErrNotConfigured
	}
	rc, err := s.client.Raw(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return rc, nil
}

func (s *Store) bucketPrefix(bucket int) string {
	return s.prefix + fmt.Sprintf("{b%02d}:", bucket)
}

func (s *Store) keysForBucket(bucket int) scopeKeys {
	bp := s.bucketPrefix(bucket)
	return scopeKeys{
		bucketPrefix: bp,
		due:          bp + "due",
		pending:      bp + "pending",
		reap:         bp + "reap",
	}
}

func (s *Store) keysForScope(tenantID uuid.UUID, workspaceID public.WorkspaceID) scopeKeys {
	k := s.keysForBucket(Bucket(tenantID, workspaceID))
	k.scopePrefix = k.bucketPrefix + tenantID.String() + ":" + workspaceID.String() + ":"
	k.recent = k.scopePrefix + "recent"
	return k
}

func (k scopeKeys) recKey(id domain.ExecutionID) string {
	return k.scopePrefix + "rec:" + id.String()
}

func (k scopeKeys) stopKey(id domain.ExecutionID) string {
	return k.scopePrefix + "stp:" + id.String()
}

func (k scopeKeys) notifyKey(id domain.ExecutionID) string {
	return k.scopePrefix + "ntf:" + id.String()
}

func (k scopeKeys) dedupKey(id domain.ExecutionID) string {
	return k.scopePrefix + "ded:" + id.String()
}

func validBucketLimit(bucket, limit, defaultLimit, maxLimit int) (int, error) {
	if bucket < 0 || bucket >= DefaultBuckets {
		return 0, ErrInvalidInput
	}
	if limit == 0 {
		return defaultLimit, nil
	}
	if limit < 0 || limit > maxLimit {
		return 0, ErrInvalidInput
	}
	return limit, nil
}

func validScope(tenantID uuid.UUID, workspaceID public.WorkspaceID, id domain.ExecutionID) bool {
	return tenantID != uuid.Nil() && !workspaceID.IsZero() && !id.IsZero()
}

func validStopID(stopID string) bool {
	if stopID == "" || len(stopID) > maxStopIDLen || strings.TrimSpace(stopID) != stopID {
		return false
	}
	for _, r := range stopID {
		if r < 0x21 || r == 0x7f {
			return false
		}
	}
	return true
}

func mapRedisErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

func codeErr(code int64) error {
	switch code {
	case -1:
		return ErrNotFound
	case -2:
		return ErrCollision
	case -3:
		return ErrBindingMismatch
	case -4:
		return ErrAlreadyClaimed
	case -5:
		return ErrExpired
	case -6:
		return ErrTerminal
	case -7:
		return ErrLimit
	case -8:
		return ErrInvalidInput
	default:
		return ErrCorrupt
	}
}

func formatUint64(v uint64) string {
	return fmt.Sprintf("%020d", v)
}

func formatInt64(v int64) string {
	return fmt.Sprintf("%020d", v)
}

func parseUint64Field(raw string) (uint64, error) {
	if raw == "" {
		return 0, ErrCorrupt
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, ErrCorrupt
	}
	return v, nil
}

func parseInt64Field(raw string) (int64, error) {
	if raw == "" {
		return 0, ErrCorrupt
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, ErrCorrupt
	}
	return v, nil
}
