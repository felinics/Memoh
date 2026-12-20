package shared_test

import (
	"testing"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/iamtest"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/ports"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestSecurityRecorderPopulatesRequestAndTraceIDs(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	secRepo := iamtest.NewSecurityEventRepo()
	pub := &eventstest.FakePublisher{}
	rec := shared.NewSecurityRecorder(secRepo, pub, nil, nil, shared.NewClock(func() time.Time { return now }))

	reqID := telemetry.NewRequestID().String()
	traceID, err := trace.TraceIDFromHex("0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	spanID, err := trace.SpanIDFromHex("0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	ctx := telemetry.WithRequestID(t.Context(), reqID)
	ctx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	}))

	if recErr := rec.RecordEvent(ctx, nil, ports.AuthSecurityEvent{
		ID:         uuid.NewV7(),
		OccurredAt: now,
		ActorType:  shared.SecurityActorCustomer,
		Action:     shared.AuditPasswordLogin,
		TargetType: shared.AuditTargetUser,
		TargetID:   "usr_1",
		Outcome:    shared.SecurityOutcomeSuccess,
	}); recErr != nil {
		t.Fatal(recErr)
	}

	explicitReq := "req_explicit_01"
	explicitTrace := "fedcba9876543210fedcba9876543210"
	if recErr := rec.RecordEvent(ctx, nil, ports.AuthSecurityEvent{
		ID:         uuid.NewV7(),
		OccurredAt: now,
		ActorType:  shared.SecurityActorCustomer,
		Action:     shared.AuditPasswordLogin,
		TargetType: shared.AuditTargetUser,
		TargetID:   "usr_2",
		Outcome:    shared.SecurityOutcomeSuccess,
		RequestID:  explicitReq,
		TraceID:    explicitTrace,
	}); recErr != nil {
		t.Fatal(recErr)
	}

	evts := secRepo.Events()
	if len(evts) != 2 {
		t.Fatalf("got %d security events, want 2", len(evts))
	}
	if evts[0].RequestID != reqID || evts[0].TraceID != traceID.String() {
		t.Fatalf("auto-populated event IDs = (%q, %q), want (%q, %q)", evts[0].RequestID, evts[0].TraceID, reqID, traceID.String())
	}
	if evts[1].RequestID != explicitReq || evts[1].TraceID != explicitTrace {
		t.Fatalf("explicit event IDs overwritten = (%q, %q), want (%q, %q)", evts[1].RequestID, evts[1].TraceID, explicitReq, explicitTrace)
	}

	tenantID := public.NewTenantID()
	actorID := public.NewUserID()
	if auditErr := rec.RecordTenantAudit(ctx, dbtest.FakeTx(), tenantID, actorID, shared.AuditTenantUpdate, shared.AuditTargetTenant, tenantID.String(), nil); auditErr != nil {
		t.Fatal(auditErr)
	}
	published := pub.Snapshot()
	if len(published) != 1 {
		t.Fatalf("got %d published outbox events, want 1", len(published))
	}
	payload, ok := published[0].Data.(public.TenantAuditRecordedV1)
	if !ok {
		t.Fatalf("published payload type = %T, want TenantAuditRecordedV1", published[0].Data)
	}
	if payload.RequestID != reqID || payload.TraceID != traceID.String() {
		t.Fatalf("TenantAuditRecordedV1 IDs = (%q, %q), want (%q, %q)", payload.RequestID, payload.TraceID, reqID, traceID.String())
	}
	if payload.TargetType != "TENANT" {
		t.Fatalf("TenantAuditRecordedV1 TargetType = %q, want TENANT", payload.TargetType)
	}
}

func TestRecordTenantAuditResolvesMachineAndCustomerPrincipals(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	pub := &eventstest.FakePublisher{}
	rec := shared.NewSecurityRecorder(iamtest.NewSecurityEventRepo(), pub, nil, nil, shared.NewClock(func() time.Time { return now }))

	tenantID := public.NewTenantID()
	userID := public.NewUserID()
	patID := uuid.NewV7()
	keyID := uuid.NewV7()

	// 1. Interactive browser session emits actor_type="customer" with user UUID.
	sessCtx := authctxtest.WithCustomer(t.Context(), userID.UUID(), tenantID.UUID())
	if err := rec.RecordTenantAudit(sessCtx, dbtest.FakeTx(), tenantID, userID, shared.AuditTenantUpdate, shared.AuditTargetTenant, tenantID.String(), map[string]any{"field": "slug"}); err != nil {
		t.Fatalf("RecordTenantAudit(session) failed: %v", err)
	}

	// 2. PAT emits actor_type="machine" with PAT UUID + credential_kind="pat" + owner_user_id.
	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		CredentialID:   public.FormatPersonalAccessTokenID(patID),
		ActorID:        userID.UUID(),
		TenantID:       tenantID.UUID(),
	})
	if err := rec.RecordTenantAudit(patCtx, dbtest.FakeTx(), tenantID, userID, shared.AuditInvitationCreate, shared.AuditTargetInvitation, "tinv_1", map[string]any{"delivery_mode": "EMAIL"}); err != nil {
		t.Fatalf("RecordTenantAudit(pat) failed: %v", err)
	}

	// 3. Tenant API Key emits actor_type="machine" with key UUID + credential_kind="tenant_api_key".
	keyCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialTenantAPIKey,
		CredentialID:   public.FormatTenantAPIKeyID(keyID),
		ActorID:        keyID,
		TenantID:       tenantID.UUID(),
	})
	if err := rec.RecordTenantAudit(keyCtx, dbtest.FakeTx(), tenantID, public.UserIDFromUUID(keyID), shared.AuditMemberUpdateRole, shared.AuditTargetUser, userID.String(), nil); err != nil {
		t.Fatalf("RecordTenantAudit(tenant_api_key) failed: %v", err)
	}

	published := pub.Snapshot()
	if len(published) != 3 {
		t.Fatalf("got %d published events, want 3", len(published))
	}

	sessEvt, ok := published[0].Data.(public.TenantAuditRecordedV1)
	if !ok || sessEvt.ActorType != shared.SecurityActorCustomer || sessEvt.ActorID != userID.UUID() || sessEvt.Metadata["credential_kind"] != nil {
		t.Fatalf("unexpected session audit event: ok=%v evt=%+v", ok, sessEvt)
	}

	patEvt, ok := published[1].Data.(public.TenantAuditRecordedV1)
	if !ok || patEvt.ActorType != string(authctx.PlaneMachine) || patEvt.ActorID != patID ||
		patEvt.Metadata["credential_kind"] != string(authctx.CredentialPAT) ||
		patEvt.Metadata["owner_user_id"] != userID.String() ||
		patEvt.Metadata["delivery_mode"] != "EMAIL" {
		t.Fatalf("unexpected PAT audit event: ok=%v evt=%+v", ok, patEvt)
	}

	keyEvt, ok := published[2].Data.(public.TenantAuditRecordedV1)
	if !ok || keyEvt.ActorType != string(authctx.PlaneMachine) || keyEvt.ActorID != keyID ||
		keyEvt.Metadata["credential_kind"] != string(authctx.CredentialTenantAPIKey) ||
		keyEvt.Metadata["owner_user_id"] != nil {
		t.Fatalf("unexpected Tenant API Key audit event: ok=%v evt=%+v", ok, keyEvt)
	}
}
