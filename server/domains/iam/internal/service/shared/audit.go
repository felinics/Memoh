// Package shared provides thin cross-cutting primitives reused by IAM feature services.
package shared

import (
	"context"
	"strings"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

// Audit tokens persisted in iam_auth_security_events and tenant audit trails.
const (
	AuditTenantDeletionScheduled       = "iam.tenant.deletion_scheduled"
	AuditTenantRestore                 = "iam.tenant.restore"
	AuditTenantTransferOwnership       = "iam.tenant.transfer_ownership"
	AuditTenantTransferOwnershipForced = "iam.tenant.transfer_ownership_forced"
	AuditTenantUpdate                  = "iam.tenant.update"
	AuditTenantAvatarUpdated           = "iam.tenant.avatar_updated"
	AuditTenantAvatarDeleted           = "iam.tenant.avatar_deleted"
	AuditTenantKeyCreate               = "iam.tenant_key.create"
	AuditTenantKeyRotate               = "iam.tenant_key.rotate"
	AuditTenantKeyRevoke               = "iam.tenant_key.revoke"
	AuditPATCreate                     = "iam.pat.create"
	AuditPATRotate                     = "iam.pat.rotate"
	AuditPATRevoke                     = "iam.pat.revoke"
	AuditOAuthLink                     = "iam.oauth.link"
	AuditOAuthUnlink                   = "iam.oauth.unlink"
	AuditUserDeletedTombstone          = "iam.user.deleted_tombstone"
	AuditUserAvatarUpdated             = "iam.user.avatar_updated"
	AuditUserAvatarDeleted             = "iam.user.avatar_deleted"
	AuditUserEmailChanged              = "iam.user.email_changed"
	AuditUserEmailAdminChanged         = "iam.user.email_admin_changed"
	AuditUserEmailChangeCanceled       = "iam.user.email_change_canceled"
	AuditUserEmailChangeAborted        = "iam.user.email_change_aborted"
	AuditMemberRemovedOnAccountDelete  = "iam.member.removed_on_account_delete"
	AuditMemberUpdateRole              = "iam.member.update_role"
	AuditMemberRemove                  = "iam.member.remove"
	AuditMemberLeave                   = "iam.member.leave"
	AuditDeviceApprove                 = "iam.device.approve"
	AuditTOTPEnable                    = "iam.totp.enable"
	AuditTOTPDisable                   = "iam.totp.disable"
	AuditLoginMFAEnable                = "iam.login_mfa.enable"
	AuditLoginMFADisable               = "iam.login_mfa.disable"
	AuditRecoveryCodeConsume           = "iam.recovery_code.consume"
	AuditRecoveryCodeRegenerate        = "iam.recovery_code.regenerate"
	AuditMFAVerify                     = "iam.mfa.verify"
	AuditStepUpVerify                  = "iam.step_up.verify"
	AuditMFAReset                      = "iam.mfa.reset"
	AuditInvitationCreate              = "iam.invitation.create"
	AuditInvitationResend              = "iam.invitation.resend"
	AuditInvitationRevoke              = "iam.invitation.revoke"
	AuditInvitationDecline             = "iam.invitation.decline"
	AuditInvitationAccept              = "iam.invitation.accept"
	AuditPasskeyRegister               = "iam.passkey.register"       // #nosec G101 -- Audit vocabulary, not a credential.
	AuditPasskeyDelete                 = "iam.passkey.delete"         // #nosec G101 -- Audit vocabulary, not a credential.
	AuditPasskeyCloneDetected          = "iam.passkey.clone_detected" // #nosec G101 -- Audit vocabulary, not a credential.
	AuditOTPVerify                     = "iam.otp.verify"
	AuditPasswordRegister              = "iam.password.register"
	AuditPasswordLogin                 = "iam.password.login"
	AuditPasswordChange                = "iam.password.change"
	AuditPasswordReset                 = "iam.password.reset"
	AuditInstanceBootstrap             = "iam.instance.bootstrap"
	AuditSessionRevoke                 = "iam.session.revoke"
	AuditSessionRevokeOthers           = "iam.session.revoke_others"
	AuditSessionLogout                 = "iam.session.logout"
	AuditSessionAuthenticated          = "iam.session.authenticated"
	AuditSignupCompleted               = "iam.signup.completed"
	AuditNativeLoginApprove            = "iam.native_login.approve"
	AuditNativeLoginDeny               = "iam.native_login.deny"
	AuditNativeSessionCreated          = "iam.native_session.created"
	AuditNativeSessionTeamSwitch       = "iam.native_session.team_switch"
	AuditNativeSessionRevoke           = "iam.native_session.revoke"
	AuditEnrollmentClaim               = "iam.native_session.enrollment_claim"
	AuditEnrollmentReuse               = "iam.native_session.enrollment_reuse"
	AuditEnrollmentComplete            = "iam.native_session.enrollment_complete"

	SecurityActorCustomer    = "customer"
	SecurityActorAnonymous   = "anonymous"
	SecurityActorSystem      = "system"
	SecurityOutcomeSuccess   = "success"
	SecurityOutcomeFailure   = "failure"
	SecurityOutcomeDenied    = "denied"
	AuditTargetUser          = "USER"
	AuditTargetTenant        = "TENANT"
	AuditTargetSession       = "SESSION"
	AuditTargetInvitation    = "INVITATION"
	AuditTargetTenantAPIKey  = "TENANT_API_KEY" // #nosec G101 -- Audit vocabulary, not a credential.
	AuditTargetOAuthIdentity = "OAUTH_IDENTITY"
	AuditTargetTOTPFactor    = "TOTP_FACTOR"
	AuditTargetRecoveryCode  = "RECOVERY_CODE"
	AuditTargetPasskey       = "PASSKEY"
	AuditTargetDeviceAuth    = "DEVICE_AUTHORIZATION"
	AuditTargetNativeAuth    = "NATIVE_AUTHORIZATION"
	AuditTargetEmailChange   = "EMAIL_CHANGE"
	AuditTargetPAT           = "PERSONAL_ACCESS_TOKEN"
	AuditTargetOTPChallenge  = "OTP_CHALLENGE"
	AuditMetaRole            = "role"
)

// SecurityRecorder persists append-only auth security events and emits zero-PII security alerts.
type SecurityRecorder struct {
	store   *store.Store
	events  events.Publisher
	locale  *i18n.Matcher
	metrics *metrics.Recorder
	clock   Clock
}

type securityAlertContext struct {
	provider       string
	newEmailMasked string
	deviceSummary  string
	ipMasked       string
}

// NewSecurityRecorder constructs a SecurityRecorder.
func NewSecurityRecorder(
	st *store.Store,
	eventPub events.Publisher,
	locale *i18n.Matcher,
	rec *metrics.Recorder,
	clock Clock,
) *SecurityRecorder {
	if locale == nil {
		locale = i18n.DefaultMatcher()
	}
	return &SecurityRecorder{
		store:   st,
		events:  eventPub,
		locale:  locale,
		metrics: rec,
		clock:   clock,
	}
}

// RecordEvent appends an auth security event and increments the OTel counter.
// Missing RequestID, TraceID, IPMasked, and UserAgentSummary fields are backfilled
// from ctx while preserving any explicitly supplied field values untouched.
func (r *SecurityRecorder) RecordEvent(ctx context.Context, exec db.GlobalExec, evt domain.AuthSecurityEvent) error {
	if r == nil || r.store == nil {
		return nil
	}
	evt = enrichSecurityEvent(ctx, evt)
	if err := r.store.InsertAuthSecurityEvent(ctx, exec, evt); err != nil {
		return err
	}
	r.metrics.RecordAuthEvent(ctx, evt.Action, evt.Outcome)
	return nil
}

func enrichSecurityEvent(ctx context.Context, evt domain.AuthSecurityEvent) domain.AuthSecurityEvent {
	if evt.RequestID == "" {
		evt.RequestID = telemetry.RequestIDFromContext(ctx)
	}
	if evt.TraceID == "" {
		evt.TraceID = traceIDFromContext(ctx)
	}
	if (evt.IPMasked == "" || evt.UserAgentSummary == "") && canBackfillClientMeta(ctx, evt.ActorType) {
		cm := authctx.ClientMetaFromContext(ctx)
		if evt.IPMasked == "" && cm.ClientIP != "" {
			evt.IPMasked = authctx.MaskIP(cm.ClientIP)
		}
		if evt.UserAgentSummary == "" && cm.UserAgent != "" {
			evt.UserAgentSummary = authctx.SummarizeUserAgent(cm.UserAgent)
		}
	}
	return evt
}

func canBackfillClientMeta(ctx context.Context, actorType string) bool {
	if ctx == nil {
		return false
	}
	actor := strings.ToLower(strings.TrimSpace(actorType))
	if actor == "" || actor == SecurityActorSystem {
		return false
	}
	ac, ok := authctx.FromContext(ctx)
	if !ok {
		return isKnownInteractiveActor(actor)
	}
	switch ac.Plane {
	case authctx.PlaneStaff:
		return actor == string(authctx.PlaneStaff)
	case authctx.PlaneCustomer, authctx.PlaneMachine:
		return actor == SecurityActorCustomer || actor == string(authctx.PlaneMachine) || actor == SecurityActorAnonymous
	default:
		return false
	}
}

func isKnownInteractiveActor(actor string) bool {
	switch actor {
	case SecurityActorCustomer, string(authctx.PlaneMachine), string(authctx.PlaneStaff), SecurityActorAnonymous:
		return true
	default:
		return false
	}
}

// RecordTenantAudit publishes a TenantAuditRecordedV1 outbox event inside an active tenant transaction,
// resolving PlaneMachine credentials (PAT or tenant API key) to actor_type="machine" with the
// credential UUID as actor_id while keeping interactive customer sessions as actor_type="customer".
func (r *SecurityRecorder) RecordTenantAudit(ctx context.Context, tx db.Tx, tenant public.TenantID, actor public.UserID, action, targetType, targetID string, metadata map[string]any) error {
	if r == nil || r.events == nil {
		return nil
	}
	now := r.clock.Now()
	resolved := authctx.ResolveTenantAuditActor(ctx, actor.UUID())
	enrichedMeta := authctx.EnrichTenantAuditMetadata(metadata, resolved, public.FormatUserID)
	return r.events.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTenantAuditRecordedV1,
		Scope: events.ScopeTenant, TenantID: tenant.UUID(), Subject: tenant.String(), Time: now,
		Data: public.TenantAuditRecordedV1{
			TenantID: tenant.UUID(), ActorType: resolved.ActorType, ActorID: resolved.ActorID,
			Action: action, TargetType: targetType, TargetID: targetID, Metadata: enrichedMeta,
			RequestID: telemetry.RequestIDFromContext(ctx), TraceID: traceIDFromContext(ctx), OccurredAt: now,
		},
	})
}

func traceIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		return sc.TraceID().String()
	}
	return ""
}

// EmitFactorAlert records a customer security event and publishes a zero-PII SecurityAlertV1 outbox event.
func (r *SecurityRecorder) EmitFactorAlert(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	action, targetType, targetID string,
	kind public.SecurityAlertKind,
	provider, newEmailMasked string,
	now time.Time,
) error {
	return r.EmitSecurityAlert(ctx, tx, user, domain.AuthSecurityEvent{
		OccurredAt: now, ActorType: SecurityActorCustomer, ActorID: new(user.ID.UUID()),
		Action: action, TargetType: targetType, TargetID: targetID, Outcome: SecurityOutcomeSuccess,
	}, kind, provider, newEmailMasked)
}

// EmitSecurityAlert records evt (filling a fresh ID when unset) and publishes a zero-PII SecurityAlertV1
// outbox event for user in the same transaction, so audit rows and alerts never diverge.
func (r *SecurityRecorder) EmitSecurityAlert(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	evt domain.AuthSecurityEvent,
	kind public.SecurityAlertKind,
	provider, newEmailMasked string,
) error {
	if r == nil || r.events == nil {
		return NotConfigured("security alert event publisher")
	}
	if evt.ID == uuid.Nil() {
		evt.ID = uuid.NewV7()
	}
	if evt.OccurredAt.IsZero() {
		evt.OccurredAt = r.clock.Now()
	}
	if err := r.RecordEvent(ctx, tx, evt); err != nil {
		return err
	}
	return r.PublishSecurityAlert(ctx, tx, user, evt.ID, kind, provider, newEmailMasked, evt.OccurredAt)
}

// CanPublishAlerts reports whether the recorder has an event publisher configured to emit SecurityAlertV1 events.
func (r *SecurityRecorder) CanPublishAlerts() bool {
	return r != nil && r.events != nil
}

// PublishSecurityAlert publishes a zero-PII SecurityAlertV1 outbox event for user inside tx without
// inserting an additional auth security event row (for example when alerting multiple participants of one audit event).
func (r *SecurityRecorder) PublishSecurityAlert(
	ctx context.Context,
	tx db.GlobalTx,
	user public.User,
	alertID uuid.UUID,
	kind public.SecurityAlertKind,
	provider, newEmailMasked string,
	occurredAt time.Time,
) error {
	return r.publishSecurityAlert(ctx, tx, user, alertID, kind, securityAlertContext{
		provider:       provider,
		newEmailMasked: newEmailMasked,
	}, occurredAt)
}

// PublishDeviceLoginAlert publishes a zero-PII SecurityAlertNewDeviceLogin outbox event carrying the normalized
// device summary and masked IP inside tx without inserting a duplicate auth security event row.
func (r *SecurityRecorder) PublishDeviceLoginAlert(
	ctx context.Context,
	tx db.WriteTx,
	user public.User,
	alertID uuid.UUID,
	deviceSummary, ipMasked string,
	occurredAt time.Time,
) error {
	return r.publishSecurityAlert(ctx, tx, user, alertID, public.SecurityAlertNewDeviceLogin, securityAlertContext{
		deviceSummary: deviceSummary,
		ipMasked:      ipMasked,
	}, occurredAt)
}

func (r *SecurityRecorder) publishSecurityAlert(
	ctx context.Context,
	tx db.WriteTx,
	user public.User,
	alertID uuid.UUID,
	kind public.SecurityAlertKind,
	meta securityAlertContext,
	occurredAt time.Time,
) error {
	if r == nil || r.events == nil {
		return NotConfigured("security alert event publisher")
	}
	if alertID == uuid.Nil() {
		alertID = uuid.NewV7()
	}
	if occurredAt.IsZero() {
		occurredAt = r.clock.Now()
	}
	return r.events.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventSecurityAlertV1,
		Scope: events.ScopeGlobal, Subject: user.ID.UUID().String(), Time: occurredAt,
		Data: public.SecurityAlertV1{
			AlertID:        alertID,
			UserID:         user.ID.UUID(),
			Locale:         r.locale.Normalize(user.Locale),
			AlertKind:      kind,
			Provider:       meta.provider,
			NewEmailMasked: meta.newEmailMasked,
			DeviceSummary:  meta.deviceSummary,
			IPMasked:       meta.ipMasked,
			OccurredAt:     occurredAt,
		},
	})
}
