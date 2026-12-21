package public

import (
	"time"
	"uuid"
)

// CloudEvents v1.0 source and versioned event type constants published by IAM.
const (
	// EventSource is the CloudEvents source identifier for IAM domain events.
	EventSource = "memoh.iam"
	// EventUserCreatedV1 is emitted when a new user account is provisioned.
	EventUserCreatedV1 = "iam.user.created.v1"
	// EventUserDeletedV1 is emitted when a user account is erased.
	EventUserDeletedV1 = "iam.user.deleted.v1"
	// EventTenantCreatedV1 is emitted when a new tenant is created.
	EventTenantCreatedV1 = "iam.tenant.created.v1"
	// EventTenantDeletionScheduledV1 is emitted when tenant deletion grace begins.
	EventTenantDeletionScheduledV1 = "iam.tenant.deletion_scheduled.v1"
	// EventTenantRestoredV1 is emitted when a scheduled tenant deletion is cancelled.
	EventTenantRestoredV1 = "iam.tenant.restored.v1"
	// EventTenantDeletedV1 is emitted when a tenant is purged.
	EventTenantDeletedV1 = "iam.tenant.deleted.v1"
	// EventTenantOwnershipTransferredV1 is emitted when tenant ownership transfers between members.
	EventTenantOwnershipTransferredV1 = "iam.tenant.ownership_transferred.v1"
	// EventTenantMemberAddedV1 is emitted when a user joins a tenant.
	EventTenantMemberAddedV1 = "iam.tenant.member.added.v1"
	// EventTenantAuditRecordedV1 is emitted for customer-visible tenant audit events.
	EventTenantAuditRecordedV1 = "iam.tenant.audit.v1"
	// EventSecurityAlertV1 is emitted when security-sensitive account changes occur.
	EventSecurityAlertV1 = "iam.security.alert.v1"

	// Supported SecurityAlertKind constants emitted on EventSecurityAlertV1.

	// SecurityAlertEmailChangeCollision notifies a user when another account attempted to claim their email.
	SecurityAlertEmailChangeCollision SecurityAlertKind = "email_change_collision"
	// SecurityAlertEmailChangeRequested notifies the current email before completing an email change.
	SecurityAlertEmailChangeRequested SecurityAlertKind = "email_change_requested"
	// SecurityAlertEmailChanged confirms a completed account email change.
	SecurityAlertEmailChanged SecurityAlertKind = "email_changed"
	// SecurityAlertOAuthLinked notifies the user when a third-party OAuth identity is linked.
	SecurityAlertOAuthLinked SecurityAlertKind = "oauth_linked"
	// SecurityAlertOAuthUnlinked notifies the user when a third-party OAuth identity is unlinked.
	SecurityAlertOAuthUnlinked SecurityAlertKind = "oauth_unlinked"
	// SecurityAlertPasskeyAdded notifies the user when a passkey is registered.
	SecurityAlertPasskeyAdded SecurityAlertKind = "passkey_added"
	// SecurityAlertPasskeyRemoved notifies the user when a passkey is removed.
	SecurityAlertPasskeyRemoved SecurityAlertKind = "passkey_removed"
	// SecurityAlertTOTPEnabled notifies the user when TOTP two-factor auth is enabled.
	SecurityAlertTOTPEnabled SecurityAlertKind = "totp_enabled"
	// SecurityAlertTOTPDisabled notifies the user when TOTP two-factor auth is disabled.
	SecurityAlertTOTPDisabled SecurityAlertKind = "totp_disabled"
	// SecurityAlertRecoveryCodeUsed notifies the user when a backup recovery code is redeemed.
	SecurityAlertRecoveryCodeUsed SecurityAlertKind = "recovery_code_used"
	// SecurityAlertRecoveryCodeRegenerated notifies the user when backup recovery codes are regenerated.
	SecurityAlertRecoveryCodeRegenerated SecurityAlertKind = "recovery_code_regenerated"
	// SecurityAlertPasswordChanged notifies the user when their local password is set or changed.
	SecurityAlertPasswordChanged SecurityAlertKind = "password_changed"
	// SecurityAlertPasswordReset notifies the user when an operator resets their local password.
	SecurityAlertPasswordReset SecurityAlertKind = "password_reset"
	// SecurityAlertPasskeyCloned notifies the user when a passkey assertion fails sign-count clone detection.
	SecurityAlertPasskeyCloned SecurityAlertKind = "passkey_cloned"
	// SecurityAlertMFAReset notifies the user when an operator removed every strong factor and recovery code.
	SecurityAlertMFAReset SecurityAlertKind = "mfa_reset"
	// SecurityAlertEmailAdminChanged notifies both old and new mailboxes when an operator replaced the account email address.
	SecurityAlertEmailAdminChanged SecurityAlertKind = "email_admin_changed"
	// SecurityAlertTenantOwnershipTransferred notifies outgoing and incoming owners when an operator transferred tenant ownership.
	SecurityAlertTenantOwnershipTransferred SecurityAlertKind = "tenant_ownership_transferred"
	// SecurityAlertNewDeviceLogin notifies the user when a sign-in occurs from an unrecognized device or IP prefix.
	SecurityAlertNewDeviceLogin SecurityAlertKind = "new_device_login"
)

// UserCreatedV1 announces a verified signup without including account PII.
type UserCreatedV1 struct {
	// UserID is the raw UUID of the created user.
	UserID uuid.UUID `json:"user_id"`
	// CreatedAt records when signup committed in UTC.
	CreatedAt time.Time `json:"created_at"`
}

// UserDeletedV1 records an account erasure using only the opaque user ID.
type UserDeletedV1 struct {
	// UserID is the raw UUID of the deleted user.
	UserID uuid.UUID `json:"user_id"`
	// DeletedAt records when erasure committed in UTC.
	DeletedAt time.Time `json:"deleted_at"`
}

// TenantDeletionScheduledV1 is the thin CloudEvents payload emitted when a Tenant enters deletion grace.
type TenantDeletionScheduledV1 struct {
	// TenantID identifies the tenant scheduled for deletion.
	TenantID uuid.UUID `json:"tenant_id"`
	// DeleteAfter records when the tenant becomes eligible for purge in UTC.
	DeleteAfter time.Time `json:"delete_after"`
	// ScheduledAt records when deletion was requested in UTC.
	ScheduledAt time.Time `json:"scheduled_at"`
}

// TenantRestoredV1 is the thin CloudEvents payload emitted when a scheduled Tenant deletion is cancelled.
type TenantRestoredV1 struct {
	// TenantID identifies the restored tenant.
	TenantID uuid.UUID `json:"tenant_id"`
	// RestoredAt records when restoration committed in UTC.
	RestoredAt time.Time `json:"restored_at"`
}

// TenantDeletedV1 is the thin CloudEvents payload emitted when a Tenant is deleted.
type TenantDeletedV1 struct {
	// TenantID identifies the deleted tenant.
	TenantID uuid.UUID `json:"tenant_id"`
	// DeletedAt records when deletion committed in UTC.
	DeletedAt time.Time `json:"deleted_at"`
}

// TenantOwnershipTransferredV1 is the thin CloudEvents payload emitted when Tenant ownership moves between users.
type TenantOwnershipTransferredV1 struct {
	// TenantID identifies the tenant whose ownership transferred.
	TenantID uuid.UUID `json:"tenant_id"`
	// FromOwnerUserID identifies the outgoing OWNER user.
	FromOwnerUserID uuid.UUID `json:"from_owner_user_id"`
	// ToOwnerUserID identifies the incoming OWNER user.
	ToOwnerUserID uuid.UUID `json:"to_owner_user_id"`
	// TransferredAt records when ownership transferred in UTC.
	TransferredAt time.Time `json:"transferred_at"`
}

// TenantCreatedV1 is the thin CloudEvents payload emitted when a new Tenant is created.
type TenantCreatedV1 struct {
	// TenantID identifies the newly created tenant.
	TenantID uuid.UUID `json:"tenant_id"`
	// Slug is the URL-safe tenant identifier.
	Slug string `json:"slug"`
	// DisplayName is the human-readable tenant name.
	DisplayName string `json:"display_name"`
	// OwnerUserID identifies the founding OWNER user.
	OwnerUserID uuid.UUID `json:"owner_user_id"`
	// CreatedAt records when creation committed in UTC.
	CreatedAt time.Time `json:"created_at"`
}

// TenantMemberAddedV1 is the thin CloudEvents payload emitted when a member joins a Tenant.
type TenantMemberAddedV1 struct {
	// TenantID identifies the tenant joined.
	TenantID uuid.UUID `json:"tenant_id"`
	// UserID identifies the joined member.
	UserID uuid.UUID `json:"user_id"`
	// Role is the assigned tenant role.
	Role Role `json:"role"`
	// JoinedAt records when membership took effect in UTC.
	JoinedAt time.Time `json:"joined_at"`
}

// TenantAuditRecordedV1 is the tenant-scoped CloudEvents payload emitted by IAM for audit log ingestion.
type TenantAuditRecordedV1 struct {
	// TenantID identifies the audited tenant.
	TenantID uuid.UUID `json:"tenant_id"`
	// ActorType classifies the acting principal.
	ActorType string `json:"actor_type"`
	// ActorID identifies the acting principal.
	ActorID uuid.UUID `json:"actor_id"`
	// Action is the stable dotted action name recorded in the audit log.
	Action string `json:"action"`
	// TargetType identifies the mutated resource category.
	TargetType string `json:"target_type"`
	// TargetID identifies the mutated resource.
	TargetID string `json:"target_id"`
	// Metadata carries structured non-secret context about the action.
	Metadata map[string]any `json:"metadata,omitempty"`
	// RequestID correlates the audited action with the originating HTTP or RPC request identifier.
	RequestID string `json:"request_id,omitempty"`
	// TraceID correlates the audited action with the distributed OpenTelemetry trace identifier.
	TraceID string `json:"trace_id,omitempty"`
	// OccurredAt records when the audited action committed in UTC.
	OccurredAt time.Time `json:"occurred_at"`
}

// SecurityAlertKind identifies a strongly-typed account security alert emitted by IAM.
type SecurityAlertKind string

// SecurityAlertV1 is the zero-PII global CloudEvents payload emitted on credential/account security changes.
type SecurityAlertV1 struct {
	// AlertID uniquely identifies this alert event for deduplication.
	AlertID uuid.UUID `json:"alert_id"`
	// UserID identifies the affected user account.
	UserID uuid.UUID `json:"user_id"`
	// Locale is the user preferred BCP-47 locale.
	Locale string `json:"locale"`
	// AlertKind classifies the security event.
	AlertKind SecurityAlertKind `json:"alert_kind"`
	// Provider names the OAuth provider for link/unlink alerts.
	Provider string `json:"provider,omitempty"`
	// NewEmailMasked holds a masked preview of the requested replacement email.
	NewEmailMasked string `json:"new_email_masked,omitempty"`
	// DeviceSummary holds the normalized browser and operating system summary for new-device sign-in alerts.
	DeviceSummary string `json:"device_summary,omitempty"`
	// IPMasked holds the privacy-masked client IP address for new-device sign-in alerts.
	IPMasked string `json:"ip_masked,omitempty"`
	// OccurredAt records when the security event occurred in UTC.
	OccurredAt time.Time `json:"occurred_at"`
}
