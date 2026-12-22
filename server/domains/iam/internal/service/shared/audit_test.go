package shared

import (
	"context"
	"testing"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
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
	pub := &eventstest.FakePublisher{}
	rec := NewSecurityRecorder(nil, pub, nil, nil, NewClock(func() time.Time { return now }))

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

	autoEvt := enrichSecurityEvent(ctx, domain.AuthSecurityEvent{
		ID:         uuid.NewV7(),
		OccurredAt: now,
		ActorType:  SecurityActorCustomer,
		Action:     AuditPasswordLogin,
		TargetType: AuditTargetUser,
		TargetID:   "usr_1",
		Outcome:    SecurityOutcomeSuccess,
	})
	if autoEvt.RequestID != reqID || autoEvt.TraceID != traceID.String() {
		t.Fatalf("auto-populated event IDs = (%q, %q), want (%q, %q)", autoEvt.RequestID, autoEvt.TraceID, reqID, traceID.String())
	}

	explicitReq := "req_explicit_01"
	explicitTrace := "fedcba9876543210fedcba9876543210"
	explicitEvt := enrichSecurityEvent(ctx, domain.AuthSecurityEvent{
		ID:         uuid.NewV7(),
		OccurredAt: now,
		ActorType:  SecurityActorCustomer,
		Action:     AuditPasswordLogin,
		TargetType: AuditTargetUser,
		TargetID:   "usr_2",
		Outcome:    SecurityOutcomeSuccess,
		RequestID:  explicitReq,
		TraceID:    explicitTrace,
	})
	if explicitEvt.RequestID != explicitReq || explicitEvt.TraceID != explicitTrace {
		t.Fatalf("explicit event IDs overwritten = (%q, %q), want (%q, %q)", explicitEvt.RequestID, explicitEvt.TraceID, explicitReq, explicitTrace)
	}

	tenantID := public.NewTenantID()
	actorID := public.NewUserID()
	if auditErr := rec.RecordTenantAudit(ctx, dbtest.FakeTx(), tenantID, actorID, AuditTenantUpdate, AuditTargetTenant, tenantID.String(), nil); auditErr != nil {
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
	rec := NewSecurityRecorder(nil, pub, nil, nil, NewClock(func() time.Time { return now }))

	tenantID := public.NewTenantID()
	userID := public.NewUserID()
	patID := uuid.NewV7()
	keyID := uuid.NewV7()

	// 1. Interactive browser session emits actor_type="customer" with user UUID.
	sessCtx := authctxtest.WithCustomer(t.Context(), userID.UUID(), tenantID.UUID())
	if err := rec.RecordTenantAudit(sessCtx, dbtest.FakeTx(), tenantID, userID, AuditTenantUpdate, AuditTargetTenant, tenantID.String(), map[string]any{"field": "slug"}); err != nil {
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
	if err := rec.RecordTenantAudit(patCtx, dbtest.FakeTx(), tenantID, userID, AuditInvitationCreate, AuditTargetInvitation, "tinv_1", map[string]any{"delivery_mode": "EMAIL"}); err != nil {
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
	if err := rec.RecordTenantAudit(keyCtx, dbtest.FakeTx(), tenantID, public.UserIDFromUUID(keyID), AuditMemberUpdateRole, AuditTargetUser, userID.String(), nil); err != nil {
		t.Fatalf("RecordTenantAudit(tenant_api_key) failed: %v", err)
	}

	published := pub.Snapshot()
	if len(published) != 3 {
		t.Fatalf("got %d published events, want 3", len(published))
	}

	sessEvt, ok := published[0].Data.(public.TenantAuditRecordedV1)
	if !ok || sessEvt.ActorType != SecurityActorCustomer || sessEvt.ActorID != userID.UUID() || sessEvt.Metadata["credential_kind"] != nil {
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

func TestSecurityRecorderClientMetaBackfillPrecedenceAndGuards(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	liveMeta := authctx.ClientMeta{
		ClientIP:  "203.0.113.42",
		UserAgent: "LiveClient/1.0\r\n(macOS)",
	}
	const (
		wantIP = "203.0.113.0/24"
		wantUA = "LiveClient/1.0(macOS)"
	)

	userID := public.NewUserID()
	tenantID := public.NewTenantID()
	staffID := uuid.NewV7()

	customerCtx := authctx.WithClientMeta(authctxtest.WithCustomer(t.Context(), userID.UUID(), tenantID.UUID()), liveMeta)
	machineCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		ActorID:        userID.UUID(),
	}), liveMeta)
	staffCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneStaff,
		CredentialKind: authctx.CredentialStaffSession,
		ActorID:        staffID,
	}), liveMeta)
	anonCtx := authctx.WithClientMeta(t.Context(), liveMeta)
	explicitAnonCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{Plane: authctx.PlaneAnonymous}), liveMeta)
	unknownPlaneCtx := authctx.WithClientMeta(authctx.WithContext(t.Context(), authctx.AuthContext{Plane: authctx.Plane("future")}), liveMeta)

	cases := []struct {
		name   string
		ctx    context.Context
		evt    domain.AuthSecurityEvent
		wantIP string
		wantUA string
	}{
		{
			name:   "customer_ctx_backfills_customer_event",
			ctx:    customerCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorCustomer, Action: AuditSessionLogout},
			wantIP: wantIP,
			wantUA: wantUA,
		},
		{
			name:   "machine_ctx_backfills_customer_event",
			ctx:    machineCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorCustomer, Action: AuditPATRevoke},
			wantIP: wantIP,
			wantUA: wantUA,
		},
		{
			name:   "staff_ctx_backfills_staff_event",
			ctx:    staffCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "staff", Action: "iam.staff.pat.create"},
			wantIP: wantIP,
			wantUA: wantUA,
		},
		{
			name:   "staff_ctx_backfills_uppercase_staff_event",
			ctx:    staffCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "STAFF", Action: "iam.staff.device.approve"},
			wantIP: wantIP,
			wantUA: wantUA,
		},
		{
			name:   "anonymous_ctx_backfills_anonymous_customer_and_staff_events",
			ctx:    anonCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorAnonymous, Action: AuditOTPVerify},
			wantIP: wantIP,
			wantUA: wantUA,
		},
		{
			name:   "explicit_plane_anonymous_backfills_customer_login",
			ctx:    explicitAnonCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorCustomer, Action: AuditPasswordLogin},
			wantIP: wantIP,
			wantUA: wantUA,
		},
		{
			name: "explicit_ip_not_double_masked_while_empty_ua_backfilled",
			ctx:  customerCtx,
			evt: domain.AuthSecurityEvent{
				ActorType: SecurityActorCustomer,
				Action:    AuditDeviceApprove,
				IPMasked:  "198.51.100.0/24",
			},
			wantIP: "198.51.100.0/24",
			wantUA: wantUA,
		},
		{
			name: "explicit_ua_preserved_while_empty_ip_backfilled",
			ctx:  customerCtx,
			evt: domain.AuthSecurityEvent{
				ActorType:        SecurityActorCustomer,
				Action:           AuditPasswordLogin,
				UserAgentSummary: "ExplicitUA/9.9",
			},
			wantIP: wantIP,
			wantUA: "ExplicitUA/9.9",
		},
		{
			name: "explicit_both_preserved",
			ctx:  customerCtx,
			evt: domain.AuthSecurityEvent{
				ActorType:        SecurityActorCustomer,
				Action:           AuditPasswordLogin,
				IPMasked:         "198.51.100.0/24",
				UserAgentSummary: "ExplicitUA/9.9",
			},
			wantIP: "198.51.100.0/24",
			wantUA: "ExplicitUA/9.9",
		},
		{
			name:   "system_actor_lowercase_never_backfilled_on_staff_ctx",
			ctx:    staffCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorSystem, Action: AuditMFAReset},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "system_actor_uppercase_padded_never_backfilled_on_anon_ctx",
			ctx:    anonCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "  SYSTEM ", Action: AuditPasswordReset},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "cross_plane_staff_ctx_blocks_customer_event",
			ctx:    staffCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorCustomer, Action: AuditSessionRevoke},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "cross_plane_staff_ctx_blocks_machine_event",
			ctx:    staffCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "MACHINE", Action: AuditPATRevoke},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "cross_plane_customer_ctx_blocks_staff_event",
			ctx:    customerCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "staff", Action: "iam.staff.pat.revoke"},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "cross_plane_machine_ctx_blocks_staff_event",
			ctx:    machineCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "STAFF", Action: "iam.staff.device.deny"},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "empty_actor_type_blocked_on_anon_ctx",
			ctx:    anonCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "", Action: AuditPasswordLogin},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "whitespace_actor_type_blocked_on_customer_ctx",
			ctx:    customerCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "   ", Action: AuditSessionLogout},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "empty_actor_type_blocked_on_staff_ctx",
			ctx:    staffCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "", Action: "iam.staff.pat.create"},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "unknown_actor_type_blocked_on_anon_ctx",
			ctx:    anonCtx,
			evt:    domain.AuthSecurityEvent{ActorType: "batch_worker", Action: AuditPasswordReset},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "cross_plane_staff_ctx_blocks_anonymous_event",
			ctx:    staffCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorAnonymous, Action: AuditOTPVerify},
			wantIP: "",
			wantUA: "",
		},
		{
			name:   "customer_ctx_allows_anonymous_event",
			ctx:    customerCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorAnonymous, Action: AuditUserEmailChangeCanceled},
			wantIP: wantIP,
			wantUA: wantUA,
		},
		{
			name:   "machine_ctx_allows_anonymous_event",
			ctx:    machineCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorAnonymous, Action: AuditUserEmailChangeCanceled},
			wantIP: wantIP,
			wantUA: wantUA,
		},
		{
			name:   "unknown_plane_fails_closed",
			ctx:    unknownPlaneCtx,
			evt:    domain.AuthSecurityEvent{ActorType: SecurityActorCustomer, Action: AuditSessionLogout},
			wantIP: "",
			wantUA: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			evt := tc.evt
			evt.ID = uuid.NewV7()
			evt.OccurredAt = now
			evt.TargetType = AuditTargetUser
			evt.TargetID = userID.String()
			evt.Outcome = SecurityOutcomeSuccess

			got := enrichSecurityEvent(tc.ctx, evt)
			if got.IPMasked != tc.wantIP || got.UserAgentSummary != tc.wantUA {
				t.Fatalf("enriched client meta = (%q, %q), want (%q, %q)", got.IPMasked, got.UserAgentSummary, tc.wantIP, tc.wantUA)
			}
		})
	}
}
