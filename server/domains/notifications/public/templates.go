package public

import "github.com/felinics/memoh/v2/server/kernel/i18n"

// Supported versioned personal inbox template identifiers, locales, and security alert kinds.
const (
	// TemplateInboxSecurityAlertV1 renders the localized security alert personal inbox template.
	TemplateInboxSecurityAlertV1 = "inbox.security_alert.v1"
	// TemplateInboxSystemNoticeV1 renders the localized system notice personal inbox template.
	TemplateInboxSystemNoticeV1 = "inbox.system_notice.v1"

	// LocaleEnUS identifies US English template localization and canonical fallback.
	LocaleEnUS = i18n.LocaleEnUS
	// LocaleZhCN identifies Simplified Chinese template localization.
	LocaleZhCN = i18n.LocaleZhCN
	// LocaleZhHK identifies Traditional Chinese (Hong Kong) template localization.
	LocaleZhHK = i18n.LocaleZhHK
	// LocaleJaJP identifies Japanese template localization.
	LocaleJaJP = i18n.LocaleJaJP

	// SecurityAlertEmailChangeCollision warns when another account attempted to claim the user's address.
	SecurityAlertEmailChangeCollision SecurityAlertKind = "email_change_collision"
	// SecurityAlertEmailChangeRequested confirms an in-flight account address change request.
	SecurityAlertEmailChangeRequested SecurityAlertKind = "email_change_requested"
	// SecurityAlertEmailChanged confirms completion of an account address change.
	SecurityAlertEmailChanged SecurityAlertKind = "email_changed"
	// SecurityAlertOAuthLinked notifies that an external OAuth provider was linked.
	SecurityAlertOAuthLinked SecurityAlertKind = "oauth_linked"
	// SecurityAlertOAuthUnlinked notifies that an external OAuth provider was unlinked.
	SecurityAlertOAuthUnlinked SecurityAlertKind = "oauth_unlinked"
	// SecurityAlertPasskeyAdded notifies that a WebAuthn passkey was added.
	SecurityAlertPasskeyAdded SecurityAlertKind = "passkey_added"
	// SecurityAlertPasskeyRemoved notifies that a WebAuthn passkey was removed.
	SecurityAlertPasskeyRemoved SecurityAlertKind = "passkey_removed"
	// SecurityAlertTOTPEnabled notifies that TOTP two-factor authentication was enabled.
	SecurityAlertTOTPEnabled SecurityAlertKind = "totp_enabled"
	// SecurityAlertTOTPDisabled notifies that TOTP two-factor authentication was disabled.
	SecurityAlertTOTPDisabled SecurityAlertKind = "totp_disabled"
	// SecurityAlertRecoveryCodeUsed notifies that a backup recovery code was redeemed.
	SecurityAlertRecoveryCodeUsed SecurityAlertKind = "recovery_code_used"
	// SecurityAlertRecoveryCodeRegenerated notifies that backup recovery codes were regenerated.
	SecurityAlertRecoveryCodeRegenerated SecurityAlertKind = "recovery_code_regenerated"
	// SecurityAlertPasswordChanged notifies that the account local password was set or changed.
	SecurityAlertPasswordChanged SecurityAlertKind = "password_changed"
	// SecurityAlertPasswordReset notifies that an operator reset the account local password.
	SecurityAlertPasswordReset SecurityAlertKind = "password_reset"
	// SecurityAlertPasskeyCloned notifies that a passkey failed sign-count clone detection.
	SecurityAlertPasskeyCloned SecurityAlertKind = "passkey_cloned"
	// SecurityAlertMFAReset notifies that an operator removed every strong factor and recovery code.
	SecurityAlertMFAReset SecurityAlertKind = "mfa_reset"
	// SecurityAlertEmailAdminChanged notifies that an operator replaced the account email address.
	SecurityAlertEmailAdminChanged SecurityAlertKind = "email_admin_changed"
	// SecurityAlertTenantOwnershipTransferred notifies that an operator transferred tenant ownership.
	SecurityAlertTenantOwnershipTransferred SecurityAlertKind = "tenant_ownership_transferred"
	// SecurityAlertNewDeviceLogin notifies that a sign-in occurred from an unrecognized device or IP prefix.
	SecurityAlertNewDeviceLogin SecurityAlertKind = "new_device_login"
)

// SecurityAlertKind identifies a localized, strongly-typed account security alert variant.
type SecurityAlertKind string

// InboxTemplatePayload is an open-set interface for write-time localized personal inbox template payloads
// registered through notifications/spi.InboxTemplateRegistry.
type InboxTemplatePayload interface {
	// InboxTemplateID returns the registered personal inbox template identifier.
	InboxTemplateID() string
}

// SecurityAlertInboxPayload renders a localized security alert personal inbox item ("inbox.security_alert.v1").
type SecurityAlertInboxPayload struct {
	// AlertKind classifies the security event variant for localization.
	AlertKind SecurityAlertKind `json:"alert_kind"`
	// Provider names the OAuth provider for link/unlink alerts.
	Provider string `json:"provider,omitempty"`
	// NewEmailMasked holds the masked target address for address-change alerts.
	NewEmailMasked string `json:"new_email_masked,omitempty"`
	// DeviceSummary holds the normalized browser and operating system summary for new-device sign-in alerts.
	DeviceSummary string `json:"device_summary,omitempty"`
	// IPMasked holds the privacy-masked client IP address for new-device sign-in alerts.
	IPMasked string `json:"ip_masked,omitempty"`
	// OccurredAtUTC holds the UTC timestamp string rendered into the inbox message.
	OccurredAtUTC string `json:"occurred_at_utc"`
}

// SystemNoticeInboxPayload renders a localized system notice personal inbox item ("inbox.system_notice.v1").
type SystemNoticeInboxPayload struct {
	// Title is the rendered headline shown in the inbox item.
	Title string `json:"title"`
	// Body is the rendered message text shown in the inbox item.
	Body string `json:"body"`
}

// InboxTemplateID returns "inbox.security_alert.v1".
func (SecurityAlertInboxPayload) InboxTemplateID() string { return TemplateInboxSecurityAlertV1 }

// InboxTemplateID returns "inbox.system_notice.v1".
func (SystemNoticeInboxPayload) InboxTemplateID() string { return TemplateInboxSystemNoticeV1 }
