package domain

import (
	"context"
	"errors"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

const (
	// CompletionRelayJobKind is the canonical River job kind that relays committed primary-DB
	// session completion lifecycle intents sequentially to the dedicated events database.
	CompletionRelayJobKind = "agentcore.completion.relay"
	// DefaultCompletionRelayMaxAttempts is the retry attempt budget for fast completion relay jobs.
	DefaultCompletionRelayMaxAttempts = 25
)

// CompletionRelayRequest identifies a session with unacknowledged completion lifecycle intents
// awaiting sequential relay to the dedicated events database.
type CompletionRelayRequest struct {
	TenantID  uuid.UUID
	SessionID public.SessionID
}

// CompletionRelayHandler relays unacknowledged completion intents for one session.
type CompletionRelayHandler func(ctx context.Context, req CompletionRelayRequest) error

// Validate checks that TenantID and SessionID are populated.
func (r CompletionRelayRequest) Validate() error {
	if r.TenantID == uuid.Nil() {
		return errors.New("agentcore: completion relay tenant_id must not be nil")
	}
	if r.SessionID.IsZero() {
		return errors.New("agentcore: completion relay session_id must not be zero")
	}
	return nil
}
