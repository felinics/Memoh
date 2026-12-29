package turncontrol

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"strconv"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// SystemKindEventReady signals that an awaited dynamic event occurred for a wait instance.
	SystemKindEventReady SystemControlKind = "event_ready"
	// SystemKindAwaitTimeout signals that an await call reached its deadline.
	SystemKindAwaitTimeout SystemControlKind = "await_timeout"
	// SystemKindScheduleDelivery signals that a fired schedule occurrence is ready in PG.
	SystemKindScheduleDelivery SystemControlKind = "schedule_delivery"
	// SystemKindExecutionUpdated signals that a background script execution reached a terminal state.
	SystemKindExecutionUpdated SystemControlKind = "execution_updated"
	// SystemKindSubagentNotification signals that a child subagent lifecycle/ask notification is ready in PG.
	SystemKindSubagentNotification SystemControlKind = "subagent_notification"

	systemEventIDPrefix     = "sys:event:"
	systemTimeoutIDPrefix   = "sys:timeout:"
	systemScheduleIDPrefix  = "sys:schedule:"
	systemExecutionIDPrefix = "sys:exec:"
	systemSubagentIDPrefix  = "sys:subagent:"
	systemIDDigestBytes     = 16
)

// SystemControlKind classifies internal system controls queued in Redis.
type SystemControlKind string

// SystemControl is the minimal orthogonal union for internal system wakeups.
// Exactly one kind-matching payload field must be populated.
type SystemControl struct {
	Kind                 SystemControlKind            `json:"kind"`
	EventReady           *EventReadyControl           `json:"event_ready,omitzero"`
	AwaitTimeout         *AwaitTimeoutControl         `json:"await_timeout,omitzero"`
	RecoveryResume       *RecoveryResumeControl       `json:"recovery_resume,omitzero"`
	ScheduleDelivery     *ScheduleDeliveryControl     `json:"schedule_delivery,omitzero"`
	ExecutionUpdated     *ExecutionUpdatedControl     `json:"execution_updated,omitzero"`
	SubagentNotification *SubagentNotificationControl `json:"subagent_notification,omitzero"`
}

// SubagentNotificationControl references a committed child-to-parent notification row in PostgreSQL.
type SubagentNotificationControl struct {
	SourceEventID string `json:"source_event_id"`
	Kind          string `json:"kind"`
}

// EventReadyControl notifies the runner that a dynamic awaited event occurred for wait instanceID.
// CompletionSourceID identifies the specific occurrence when EventID is a reusable session completion address.
type EventReadyControl struct {
	InstanceID         string `json:"instance_id"`
	EventID            string `json:"event_id"`
	CompletionSourceID string `json:"completion_source_id,omitzero"`
}

// AwaitTimeoutControl notifies the runner that wait instanceID reached its deadline.
// Dynamic marks waits watching dynamic events so retryable deferral is strictly limited
// to waits backed by the events database and never applies to pure timer waits.
type AwaitTimeoutControl struct {
	InstanceID string `json:"instance_id"`
	Dynamic    bool   `json:"dynamic,omitzero"`
}

// ScheduleDeliveryControl references a committed schedule occurrence in PostgreSQL
// without copying prompt text into Redis.
type ScheduleDeliveryControl struct {
	ScheduleID uuid.UUID `json:"schedule_id"`
	FireSeq    int64     `json:"fire_seq"`
}

// ExecutionUpdatedControl notifies the owner session that a background execution
// has a newly available terminal result to verify and commit.
type ExecutionUpdatedControl struct {
	InstanceID  string `json:"instance_id"`
	DispatchID  string `json:"dispatch_id"`
	WorkspaceID string `json:"workspace_id"`
	ExecutionID string `json:"execution_id"`
	EventID     string `json:"event_id"`
	Name        string `json:"name,omitzero"`
}

// NewEventReadyControl validates and constructs a dynamic EventReady SystemControl.
func NewEventReadyControl(instanceID, eventID, completionSourceID string) (SystemControl, error) {
	ctrl := SystemControl{
		Kind: SystemKindEventReady,
		EventReady: &EventReadyControl{
			InstanceID:         instanceID,
			EventID:            eventID,
			CompletionSourceID: completionSourceID,
		},
	}
	if err := ctrl.Validate(); err != nil {
		return SystemControl{}, err
	}
	return ctrl, nil
}

// NewAwaitTimeoutControl validates and constructs a timer-only AwaitTimeout SystemControl.
func NewAwaitTimeoutControl(instanceID string) (SystemControl, error) {
	return newAwaitTimeoutControl(instanceID, false)
}

// NewDynamicAwaitTimeoutControl validates and constructs a dynamic AwaitTimeout SystemControl.
func NewDynamicAwaitTimeoutControl(instanceID string) (SystemControl, error) {
	return newAwaitTimeoutControl(instanceID, true)
}

func newAwaitTimeoutControl(instanceID string, dynamic bool) (SystemControl, error) {
	ctrl := SystemControl{
		Kind: SystemKindAwaitTimeout,
		AwaitTimeout: &AwaitTimeoutControl{
			InstanceID: instanceID,
			Dynamic:    dynamic,
		},
	}
	if err := ctrl.Validate(); err != nil {
		return SystemControl{}, err
	}
	return ctrl, nil
}

// NewScheduleDeliveryControl validates and constructs a ScheduleDelivery SystemControl.
func NewScheduleDeliveryControl(scheduleID uuid.UUID, fireSeq int64) (SystemControl, error) {
	ctrl := SystemControl{
		Kind: SystemKindScheduleDelivery,
		ScheduleDelivery: &ScheduleDeliveryControl{
			ScheduleID: scheduleID,
			FireSeq:    fireSeq,
		},
	}
	if err := ctrl.Validate(); err != nil {
		return SystemControl{}, err
	}
	return ctrl, nil
}

// NewSubagentNotificationControl validates and constructs a SubagentNotification SystemControl.
func NewSubagentNotificationControl(sourceEventID, kind string) (SystemControl, error) {
	sc := SystemControl{
		Kind: SystemKindSubagentNotification,
		SubagentNotification: &SubagentNotificationControl{
			SourceEventID: sourceEventID,
			Kind:          kind,
		},
	}
	if err := sc.Validate(); err != nil {
		return SystemControl{}, err
	}
	return sc, nil
}

// NewExecutionUpdatedControl validates and constructs an ExecutionUpdated SystemControl.
func NewExecutionUpdatedControl(ctrl ExecutionUpdatedControl) (SystemControl, error) {
	sc := SystemControl{
		Kind:             SystemKindExecutionUpdated,
		ExecutionUpdated: &ctrl,
	}
	if err := sc.Validate(); err != nil {
		return SystemControl{}, err
	}
	return sc, nil
}

// EncodeSystemControl validates ctrl and encodes it into a deduplicated Redis TurnControl.
func EncodeSystemControl(ctrl SystemControl) (store.TurnControl, domain.WakeupReason, error) {
	reason, err := ctrl.WakeupReason()
	if err != nil {
		return store.TurnControl{}, "", err
	}
	raw, err := json.Marshal(Input{System: &ctrl})
	if err != nil {
		return store.TurnControl{}, "", apperr.Wrap(err, apperr.KindInternal, public.CodeInvalidPayload, "encode system turn control")
	}
	return store.TurnControl{
		Scope:             store.ScopeSystem,
		MessageID:         ctrl.controlID(raw),
		ExpectedTurnClock: 0,
		Payload:           string(raw),
	}, reason, nil
}

// DecodeSystemControl inspects a queued TurnControl and extracts a validated SystemControl
// when present. Customer inputs and commands return (zero, false, nil).
func DecodeSystemControl(c store.TurnControl) (SystemControl, bool, error) {
	in, system, err := DecodeTurnControl(c)
	if err != nil || !system {
		return SystemControl{}, system, err
	}
	return *in.System, true, nil
}

// Validate enforces strict kind-to-payload orthogonality and field hygiene.
func (c SystemControl) Validate() error {
	if c.payloadCount() != 1 {
		return Invalid("system", apperr.ViolationConflict, "system control requires exactly one matching payload")
	}
	switch c.Kind {
	case SystemKindEventReady:
		if c.EventReady == nil {
			return Invalid("system", apperr.ViolationConflict, "event_ready control requires only event_ready payload")
		}
		return c.EventReady.validate()
	case SystemKindAwaitTimeout:
		if c.AwaitTimeout == nil {
			return Invalid("system", apperr.ViolationConflict, "await_timeout control requires only await_timeout payload")
		}
		return validateControlToken("instance_id", c.AwaitTimeout.InstanceID)
	case SystemKindRecoveryResume:
		if c.RecoveryResume == nil {
			return Invalid("system", apperr.ViolationConflict, "recovery_resume control requires only recovery_resume payload")
		}
		return c.RecoveryResume.validate()
	case SystemKindScheduleDelivery:
		if c.ScheduleDelivery == nil {
			return Invalid("system", apperr.ViolationConflict, "schedule_delivery control requires only schedule_delivery payload")
		}
		return c.ScheduleDelivery.validate()
	case SystemKindExecutionUpdated:
		if c.ExecutionUpdated == nil {
			return Invalid("system", apperr.ViolationConflict, "execution_updated control requires only execution_updated payload")
		}
		return c.ExecutionUpdated.validate()
	case SystemKindSubagentNotification:
		if c.SubagentNotification == nil {
			return Invalid("system", apperr.ViolationConflict, "subagent_notification control requires only subagent_notification payload")
		}
		return c.SubagentNotification.validate()
	default:
		return Invalid("system.kind", apperr.ViolationInvalidEnum, "unknown system control kind")
	}
}

func (c SubagentNotificationControl) validate() error {
	if err := validateControlToken("source_event_id", c.SourceEventID); err != nil {
		return err
	}
	if !domain.SubagentNotificationKind(c.Kind).IsValid() {
		return Invalid("kind", apperr.ViolationInvalidEnum, "unknown subagent notification kind")
	}
	return nil
}

func (c ExecutionUpdatedControl) validate() error {
	for _, item := range []struct{ field, value string }{
		{"instance_id", c.InstanceID},
		{"dispatch_id", c.DispatchID},
		{"workspace_id", c.WorkspaceID},
		{"execution_id", c.ExecutionID},
		{"event_id", c.EventID},
	} {
		if err := validateControlToken(item.field, item.value); err != nil {
			return err
		}
	}
	if c.Name != "" && !domain.IsValidToolTitle(c.Name) {
		return Invalid("name", apperr.ViolationInvalidFormat, "name must be valid single-line text")
	}
	return nil
}

func (c EventReadyControl) validate() error {
	if err := validateControlToken("instance_id", c.InstanceID); err != nil {
		return err
	}
	if err := validateControlToken("event_id", c.EventID); err != nil {
		return err
	}
	if c.CompletionSourceID != "" {
		return validateControlToken("completion_source_id", c.CompletionSourceID)
	}
	return nil
}

func (c ScheduleDeliveryControl) validate() error {
	if c.ScheduleID == uuid.Nil() {
		return Invalid("schedule_id", apperr.ViolationRequired, "schedule_id must be a nonzero UUID")
	}
	if c.FireSeq <= 0 {
		return Invalid("fire_seq", apperr.ViolationMinValue, "fire_seq must be positive")
	}
	return nil
}

// WakeupReason returns the River wakeup reason corresponding to c.
func (c SystemControl) WakeupReason() (domain.WakeupReason, error) {
	if err := c.Validate(); err != nil {
		return "", err
	}
	switch c.Kind {
	case SystemKindEventReady:
		return domain.WakeupReasonEventReady, nil
	case SystemKindAwaitTimeout:
		return domain.WakeupReasonAwaitTimeout, nil
	case SystemKindRecoveryResume:
		return domain.WakeupReasonRecovery, nil
	case SystemKindScheduleDelivery:
		return domain.WakeupReasonSteer, nil
	case SystemKindExecutionUpdated:
		return domain.WakeupReasonToolCompleted, nil
	case SystemKindSubagentNotification:
		return domain.WakeupReasonSteer, nil
	default:
		return "", Invalid("system.kind", apperr.ViolationInvalidEnum, "unknown system control kind")
	}
}

// ControlID derives a deterministic, compact internal "sys:..." identifier for Redis
// receipt deduplication without embedding raw event identifiers into Redis keys.
// For reusable session completion addresses, CompletionSourceID participates in the digest
// so distinct completion occurrences produce distinct Redis receipts.
func (c SystemControl) ControlID() (string, error) {
	control, _, err := EncodeSystemControl(c)
	return control.MessageID, err
}

func (c SystemControl) payloadCount() int {
	n := 0
	if c.EventReady != nil {
		n++
	}
	if c.AwaitTimeout != nil {
		n++
	}
	if c.RecoveryResume != nil {
		n++
	}
	if c.ScheduleDelivery != nil {
		n++
	}
	if c.ExecutionUpdated != nil {
		n++
	}
	if c.SubagentNotification != nil {
		n++
	}
	return n
}

func (c SystemControl) controlID(raw []byte) string {
	switch c.Kind {
	case SystemKindEventReady:
		return eventReadyControlID(*c.EventReady)
	case SystemKindAwaitTimeout:
		sum := sha256.Sum256([]byte(c.AwaitTimeout.InstanceID))
		return systemTimeoutIDPrefix + hex.EncodeToString(sum[:systemIDDigestBytes])
	case SystemKindScheduleDelivery:
		return pairControlID(systemScheduleIDPrefix, c.ScheduleDelivery.ScheduleID[:], []byte(strconv.FormatInt(c.ScheduleDelivery.FireSeq, 10)))
	case SystemKindExecutionUpdated:
		return pairControlID(systemExecutionIDPrefix, []byte(c.ExecutionUpdated.ExecutionID), []byte(c.ExecutionUpdated.EventID))
	case SystemKindSubagentNotification:
		sum := sha256.Sum256([]byte(c.SubagentNotification.SourceEventID))
		return systemSubagentIDPrefix + hex.EncodeToString(sum[:systemIDDigestBytes])
	default:
		// Recovery coalesces only identical durable frontiers.
		digest := sha256.Sum256(raw)
		return hex.EncodeToString(digest[:systemIDDigestBytes])
	}
}

func eventReadyControlID(ctrl EventReadyControl) string {
	h := sha256.New()
	_, _ = h.Write([]byte(ctrl.InstanceID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(ctrl.EventID))
	if ctrl.CompletionSourceID != "" {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(ctrl.CompletionSourceID))
	}
	return systemEventIDPrefix + hex.EncodeToString(h.Sum(nil)[:systemIDDigestBytes])
}

func pairControlID(prefix string, a, b []byte) string {
	h := sha256.New()
	_, _ = h.Write(a)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(b)
	return prefix + hex.EncodeToString(h.Sum(nil)[:systemIDDigestBytes])
}

func validateControlToken(field, value string) error {
	if strings.TrimSpace(value) == "" || strings.ContainsRune(value, 0) {
		return Invalid(field, apperr.ViolationRequired, field+" must be nonblank and contain no NUL bytes")
	}
	return nil
}
