// Package shared provides thin cross-cutting primitives reused by IAM feature services.
package shared

import (
	"context"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/metrics"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

// Audit tokens persisted in iam_auth_security_events and team audit trails.
const (
	AuditTeamDeletionScheduled        = "iam.team.deletion_scheduled"
	AuditTeamRestore                  = "iam.team.restore"
	AuditTeamTransferOwnership        = "iam.team.transfer_ownership"
	AuditTeamUpdate                   = "iam.team.update"
	AuditTeamKeyCreate                = "iam.team_key.create"
	AuditTeamKeyRotate                = "iam.team_key.rotate"
	AuditTeamKeyRevoke                = "iam.team_key.revoke"
	AuditPATCreate                    = "iam.pat.create"
	AuditPATRotate                    = "iam.pat.rotate"
	AuditPATRevoke                    = "iam.pat.revoke"
	AuditOAuthLink                    = "iam.oauth.link"
	AuditOAuthUnlink                  = "iam.oauth.unlink"
	AuditUserDeletedTombstone         = "iam.user.deleted_tombstone"
	AuditUserEmailChanged             = "iam.user.email_changed"
	AuditUserEmailChangeCanceled      = "iam.user.email_change_canceled"
	AuditUserEmailChangeAborted       = "iam.user.email_change_aborted"
	AuditMemberRemovedOnAccountDelete = "iam.member.removed_on_account_delete"
	AuditMemberUpdateRole             = "iam.member.update_role"
	AuditMemberRemove                 = "iam.member.remove"
	AuditMemberLeave                  = "iam.member.leave"
	AuditDeviceApprove                = "iam.device.approve"
	AuditTOTPEnable                   = "iam.totp.enable"
	AuditTOTPDisable                  = "iam.totp.disable"
	AuditInvitationCreate             = "iam.invitation.create"
	AuditInvitationResend             = "iam.invitation.resend"
	AuditInvitationRevoke             = "iam.invitation.revoke"
	AuditInvitationDecline            = "iam.invitation.decline"
	AuditInvitationAccept             = "iam.invitation.accept"
	AuditPasskeyRegister              = "iam.passkey.register"       // #nosec G101 -- Audit vocabulary, not a credential.
	AuditPasskeyDelete                = "iam.passkey.delete"         // #nosec G101 -- Audit vocabulary, not a credential.
	AuditPasskeyCloneDetected         = "iam.passkey.clone_detected" // #nosec G101 -- Audit vocabulary, not a credential.
	AuditOTPVerify                    = "iam.otp.verify"
	AuditPasswordRegister             = "iam.password.register"
	AuditPasswordLogin                = "iam.password.login"
	AuditPasswordChange               = "iam.password.change"
	AuditPasswordReset                = "iam.password.reset"
	AuditInstanceBootstrap            = "iam.instance.bootstrap"
	AuditSessionRevoke                = "iam.session.revoke"
	AuditSessionRevokeOthers          = "iam.session.revoke_others"
	AuditSessionLogout                = "iam.session.logout"
	AuditSessionAuthenticated         = "iam.session.authenticated"
	AuditSignupCompleted              = "iam.signup.completed"

	SecurityActorCustomer    = "customer"
	SecurityActorAnonymous   = "anonymous"
	SecurityActorSystem      = "system"
	SecurityOutcomeSuccess   = "success"
	SecurityOutcomeFailure   = "failure"
	SecurityOutcomeDenied    = "denied"
	AuditTargetUser          = "USER"
	AuditTargetTeam          = "TEAM"
	AuditTargetSession       = "SESSION"
	AuditTargetInvitation    = "INVITATION"
	AuditTargetTeamAPIKey    = "TEAM_API_KEY" // #nosec G101 -- Audit vocabulary, not a credential.
	AuditTargetOAuthIdentity = "OAUTH_IDENTITY"
	AuditTargetTOTPFactor    = "TOTP_FACTOR"
	AuditTargetPasskey       = "PASSKEY"
	AuditTargetDeviceAuth    = "DEVICE_AUTHORIZATION"
	AuditTargetEmailChange   = "EMAIL_CHANGE"
	AuditTargetPAT           = "PERSONAL_ACCESS_TOKEN"
	AuditTargetOTPChallenge  = "OTP_CHALLENGE"
	AuditMetaRole            = "role"
)

// SecurityRecorder persists append-only auth security events and emits zero-PII security alerts.
type SecurityRecorder struct {
	eventsRepo   ports.SecurityEventRepository
	events       events.Publisher
	globalEvents events.GlobalPublisher
	locale       *i18n.Matcher
	metrics      *metrics.Recorder
	clock        Clock
}

// NewSecurityRecorder constructs a SecurityRecorder.
func NewSecurityRecorder(
	eventsRepo ports.SecurityEventRepository,
	teamEvents events.Publisher,
	globalEvents events.GlobalPublisher,
	locale *i18n.Matcher,
	rec *metrics.Recorder,
	clock Clock,
) *SecurityRecorder {
	if locale == nil {
		locale = i18n.DefaultMatcher()
	}
	return &SecurityRecorder{
		eventsRepo:   eventsRepo,
		events:       teamEvents,
		globalEvents: globalEvents,
		locale:       locale,
		metrics:      rec,
		clock:        clock,
	}
}

// RecordEvent appends an auth security event and increments the OTel counter.
func (r *SecurityRecorder) RecordEvent(ctx context.Context, exec db.GlobalExec, evt ports.AuthSecurityEvent) error {
	if r == nil || r.eventsRepo == nil {
		return nil
	}
	if evt.RequestID == "" {
		evt.RequestID = telemetry.RequestIDFromContext(ctx)
	}
	if evt.TraceID == "" {
		evt.TraceID = traceIDFromContext(ctx)
	}
	if err := r.eventsRepo.InsertAuthSecurityEvent(ctx, exec, evt); err != nil {
		return err
	}
	r.metrics.RecordAuthEvent(ctx, evt.Action, evt.Outcome)
	return nil
}

// RecordTeamAudit publishes a TeamAuditRecordedV1 outbox event inside an active team transaction,
// resolving PlaneMachine credentials (PAT or team API key) to actor_type="machine" with the
// credential UUID as actor_id while keeping interactive customer sessions as actor_type="customer".
func (r *SecurityRecorder) RecordTeamAudit(ctx context.Context, tx db.Tx, team public.TeamID, actor public.UserID, action, targetType, targetID string, metadata map[string]any) error {
	if r == nil || r.events == nil {
		return nil
	}
	now := r.clock.Now()
	resolved := authctx.ResolveTeamAuditActor(ctx, actor.UUID())
	enrichedMeta := authctx.EnrichTeamAuditMetadata(metadata, resolved, public.FormatUserID)
	return r.events.PublishTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventTeamAuditRecordedV1,
		TeamID: team.UUID(), Subject: team.String(), Time: now,
		Data: public.TeamAuditRecordedV1{
			TeamID: team.UUID(), ActorType: resolved.ActorType, ActorID: resolved.ActorID,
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
	action, targetType string,
	id uuid.UUID,
	kind public.SecurityAlertKind,
	provider, newEmailMasked string,
	now time.Time,
) error {
	if r == nil || r.globalEvents == nil {
		return NotConfigured("security alert event publisher")
	}
	eventID := uuid.NewV7()
	if err := r.RecordEvent(ctx, tx, ports.AuthSecurityEvent{
		ID: eventID, OccurredAt: now, ActorType: SecurityActorCustomer, ActorID: new(user.ID.UUID()),
		Action: action, TargetType: targetType, TargetID: id.String(), Outcome: SecurityOutcomeSuccess,
	}); err != nil {
		return err
	}
	return r.globalEvents.PublishGlobalTx(ctx, tx, events.Envelope{
		ID: uuid.NewV7(), Source: public.EventSource, Type: public.EventSecurityAlertV1,
		Subject: user.ID.UUID().String(), Time: now,
		Data: public.SecurityAlertV1{
			AlertID:        eventID,
			UserID:         user.ID.UUID(),
			Locale:         r.locale.Normalize(user.Locale),
			AlertKind:      kind,
			Provider:       provider,
			NewEmailMasked: newEmailMasked,
			OccurredAt:     now,
		},
	})
}
