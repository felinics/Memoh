package domain

import (
	"context"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

const (
	// AwaitTimeoutJobKind is the canonical River job kind for scheduled await_event deadlines.
	AwaitTimeoutJobKind = "agentcore.await.timeout"
	// DefaultAwaitTimeoutMaxAttempts is the retry attempt budget for scheduled await timeout jobs.
	DefaultAwaitTimeoutMaxAttempts = 25
)

// AwaitTimeoutRequest schedules or handles one durable timeout signal for a specific wait instance.
type AwaitTimeoutRequest struct {
	TenantID   uuid.UUID
	SessionID  public.SessionID
	InstanceID string
	TimeoutAt  time.Time
}

// AwaitTimeoutHandler processes a fired await timeout job.
type AwaitTimeoutHandler func(ctx context.Context, req AwaitTimeoutRequest) error

// Validate checks that TenantID, SessionID, InstanceID, and TimeoutAt are all populated and valid.
func (r AwaitTimeoutRequest) Validate() error {
	if r.TenantID == uuid.Nil() {
		return errors.New("agentcore: await timeout tenant_id must not be nil")
	}
	if r.SessionID.IsZero() {
		return errors.New("agentcore: await timeout session_id must not be zero")
	}
	if _, err := NormalizeWaitInstanceID(r.InstanceID); err != nil {
		return err
	}
	if r.TimeoutAt.IsZero() {
		return errors.New("agentcore: await timeout timeout_at must not be zero")
	}
	return nil
}
