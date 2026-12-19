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
	// EventTeamCreatedV1 is emitted when a new team is created.
	EventTeamCreatedV1 = "iam.team.created.v1"
	// EventTeamDeletionScheduledV1 is emitted when team deletion grace begins.
	EventTeamDeletionScheduledV1 = "iam.team.deletion_scheduled.v1"
	// EventTeamRestoredV1 is emitted when a scheduled team deletion is cancelled.
	EventTeamRestoredV1 = "iam.team.restored.v1"
	// EventTeamDeletedV1 is emitted when a team is purged.
	EventTeamDeletedV1 = "iam.team.deleted.v1"
	// EventTeamOwnershipTransferredV1 is emitted when team ownership transfers between members.
	EventTeamOwnershipTransferredV1 = "iam.team.ownership_transferred.v1"
	// EventTeamMemberAddedV1 is emitted when a user joins a team.
	EventTeamMemberAddedV1 = "iam.team.member.added.v1"
	// EventTeamAuditRecordedV1 is emitted for customer-visible team audit events.
	EventTeamAuditRecordedV1 = "iam.team.audit.v1"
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
	// SecurityAlertTeamOwnershipTransferred notifies outgoing and incoming owners when an operator transferred team ownership.
	SecurityAlertTeamOwnershipTransferred SecurityAlertKind = "team_ownership_transferred"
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

// TeamDeletionScheduledV1 is the thin CloudEvents payload emitted when a Team enters deletion grace.
type TeamDeletionScheduledV1 struct {
	// TeamID identifies the team scheduled for deletion.
	TeamID uuid.UUID `json:"team_id"`
	// DeleteAfter records when the team becomes eligible for purge in UTC.
	DeleteAfter time.Time `json:"delete_after"`
	// ScheduledAt records when deletion was requested in UTC.
	ScheduledAt time.Time `json:"scheduled_at"`
}

// TeamRestoredV1 is the thin CloudEvents payload emitted when a scheduled Team deletion is cancelled.
type TeamRestoredV1 struct {
	// TeamID identifies the restored team.
	TeamID uuid.UUID `json:"team_id"`
	// RestoredAt records when restoration committed in UTC.
	RestoredAt time.Time `json:"restored_at"`
}

// TeamDeletedV1 is the thin CloudEvents payload emitted when a Team is deleted.
type TeamDeletedV1 struct {
	// TeamID identifies the deleted team.
	TeamID uuid.UUID `json:"team_id"`
	// DeletedAt records when deletion committed in UTC.
	DeletedAt time.Time `json:"deleted_at"`
}

// TeamOwnershipTransferredV1 is the thin CloudEvents payload emitted when Team ownership moves between users.
type TeamOwnershipTransferredV1 struct {
	// TeamID identifies the team whose ownership transferred.
	TeamID uuid.UUID `json:"team_id"`
	// FromOwnerUserID identifies the outgoing OWNER user.
	FromOwnerUserID uuid.UUID `json:"from_owner_user_id"`
	// ToOwnerUserID identifies the incoming OWNER user.
	ToOwnerUserID uuid.UUID `json:"to_owner_user_id"`
	// TransferredAt records when ownership transferred in UTC.
	TransferredAt time.Time `json:"transferred_at"`
}

// TeamCreatedV1 is the thin CloudEvents payload emitted when a new Team is created.
type TeamCreatedV1 struct {
	// TeamID identifies the newly created team.
	TeamID uuid.UUID `json:"team_id"`
	// Slug is the URL-safe team identifier.
	Slug string `json:"slug"`
	// DisplayName is the human-readable team name.
	DisplayName string `json:"display_name"`
	// OwnerUserID identifies the founding OWNER user.
	OwnerUserID uuid.UUID `json:"owner_user_id"`
	// CreatedAt records when creation committed in UTC.
	CreatedAt time.Time `json:"created_at"`
}

// TeamMemberAddedV1 is the thin CloudEvents payload emitted when a member joins a Team.
type TeamMemberAddedV1 struct {
	// TeamID identifies the team joined.
	TeamID uuid.UUID `json:"team_id"`
	// UserID identifies the joined member.
	UserID uuid.UUID `json:"user_id"`
	// Role is the assigned team role.
	Role Role `json:"role"`
	// JoinedAt records when membership took effect in UTC.
	JoinedAt time.Time `json:"joined_at"`
}

// TeamAuditRecordedV1 is the team-scoped CloudEvents payload emitted by IAM for audit log ingestion.
type TeamAuditRecordedV1 struct {
	// TeamID identifies the audited tenant team.
	TeamID uuid.UUID `json:"team_id"`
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
	// OccurredAt records when the security event occurred in UTC.
	OccurredAt time.Time `json:"occurred_at"`
}
