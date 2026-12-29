package domain

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

const (
	// SubagentNotificationRelayJobKind identifies the isolated River job delivering
	// durable primary-DB subagent notifications to the parent session.
	SubagentNotificationRelayJobKind = "agentcore_subagent_notification_relay"
	// DefaultSubagentNotificationRelayMaxAttempts bounds River retry attempts before fallback sweep takes over.
	DefaultSubagentNotificationRelayMaxAttempts = 10

	SubagentNotificationKindCreated   SubagentNotificationKind = "created"
	SubagentNotificationKindCompleted SubagentNotificationKind = "completed"
	SubagentNotificationKindAsk       SubagentNotificationKind = "ask"
)

// SubagentNotificationKind classifies one durable child-to-parent lifecycle notification.
type SubagentNotificationKind string

// SubagentNotification is one durable outbox row in public.agent_session_subagent_notifications.
type SubagentNotification struct {
	TenantID        uuid.UUID
	ParentSessionID public.SessionID
	ChildSessionID  public.SessionID
	SourceEventID   string
	Kind            SubagentNotificationKind
	Payload         jsontext.Value
	CreatedAt       time.Time
}

// SubagentNotificationRelayRequest identifies one pending parent notification to relay.
type SubagentNotificationRelayRequest struct {
	TenantID        uuid.UUID
	ParentSessionID public.SessionID
	SourceEventID   string
}

// SubagentNotificationRelayHandler delivers one durable subagent notification to its parent session.
type SubagentNotificationRelayHandler func(ctx context.Context, req SubagentNotificationRelayRequest) error

// IsValid reports whether k is a supported subagent notification kind.
func (k SubagentNotificationKind) IsValid() bool {
	switch k {
	case SubagentNotificationKindCreated, SubagentNotificationKindCompleted, SubagentNotificationKindAsk:
		return true
	default:
		return false
	}
}

// Validate checks that req identifies a non-zero tenant, parent session, and non-blank source event ID.
func (r SubagentNotificationRelayRequest) Validate() error {
	if r.TenantID == uuid.Nil() {
		return errors.New("agentcore: subagent notification relay tenant_id must not be nil")
	}
	if r.ParentSessionID.IsZero() {
		return errors.New("agentcore: subagent notification relay parent_session_id must not be zero")
	}
	if strings.TrimSpace(r.SourceEventID) == "" || strings.ContainsRune(r.SourceEventID, 0) {
		return errors.New("agentcore: subagent notification relay source_event_id must be nonblank")
	}
	return nil
}
