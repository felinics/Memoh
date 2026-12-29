package e2e_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsingressv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1/eventsingressv1connect"
	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type pgEventSubModule func(*events.SubscriberRegistry)

type bootstrappedTenant struct {
	User          iampub.User
	Tenant        iampub.Tenant
	SessionCookie string
}

func (fn pgEventSubModule) RegisterEventSubscribers(reg *events.SubscriberRegistry) {
	fn(reg)
}

func TestPostgres18ForceRLSOSSCoreAndOTelIntegration(t *testing.T) {
	ctx := t.Context()

	// Install the tracer provider before wiring the pools, RPC handlers, and workers.
	prov := telemetrytest.NewProviders(t)
	allowlistTP := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(telemetry.NewAllowlistExporter(prov.SpanExporter)),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	t.Cleanup(func() { _ = allowlistTP.Shutdown(context.WithoutCancel(ctx)) })
	prov.TracerProvider = allowlistTP
	prov.InstallGlobal(t)
	prevProp := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(prevProp) })

	stack := harness.StartEmpty(t)
	mainMig := stack.Migrator

	cfg := stack.API
	cfg.Env = "test"
	cfg.Edge.AllowLocalPlainHTTP = true
	cfg.InternalRPC.SharedSecret = config.NewSecret(bootstrap.DevInternalRPCSharedSecret)
	cfg.IAM.OTPPepper = config.NewSecret("dev-otp-pepper-16chars-minimum")

	if err := cfg.Validate(); err != nil {
		t.Fatalf("APIConfig.Validate failed: %v", err)
	}

	// Exercise concurrent RunMigrations against a fresh PG18 database to verify Goose session
	// advisory locking (SetMaxOpenConns(1) + lock.NewPostgresSessionLocker()) and River schema
	// migration advisory locking serialize cleanly without race errors.
	const concurrentMigrators = 6
	migErrs := make(chan error, concurrentMigrators)
	var migWG sync.WaitGroup
	for range concurrentMigrators {
		migWG.Go(func() {
			migErrs <- bootstrap.RunMigrations(ctx, mainMig)
		})
	}
	migWG.Wait()
	close(migErrs)
	for migErr := range migErrs {
		if migErr != nil {
			t.Fatalf("concurrent RunMigrations (primary OLTP + river) failed: %v", migErr)
		}
	}
	assertPureOSSDatabaseHasZeroCloudTables(t, stack.DB)
	harness.AssertZeroRedundantBTreeIndexes(t, mainMig.DSN.ExposeSecret(), "public")

	pools := stack.DB.OpenRolePools(t)
	pool := pools.App
	adminROPool := pools.AdminRO
	adminRWPool := pools.AdminRW
	workerPool := pools.Worker

	assertZeroSuperuserAndBypassRLS(t, adminROPool)

	enqueuer, err := jobs.NewEnqueuer(pool)
	if err != nil {
		t.Fatalf("NewEnqueuer(pool): %v", err)
	}

	var mu sync.Mutex
	var deliveredEvents []events.StoredEvent
	mailer := harness.NewMemoryMailer()
	ext := bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			var ov bootstrap.Overlay
			ov.IAM.Mailer = mailer
			ov.Modules = []any{pgEventSubModule(func(reg *events.SubscriberRegistry) {
				reg.Register(events.Subscriber{
					Name:       "test.oss_audit_capture",
					EventTypes: []string{iampub.EventTenantAuditRecordedV1},
					Handler: events.TxHandler(func(_ context.Context, _ db.Tx, evt events.StoredEvent) error {
						mu.Lock()
						deliveredEvents = append(deliveredEvents, evt)
						mu.Unlock()
						return nil
					}),
				})
			})}
			return ov
		},
	}
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{
		Pool:         pool,
		WorkerPool:   workerPool,
		SystemReader: workerPool,
		Limiter:      redistest.NewFakeRateLimiter(true),
		Enqueuer:     enqueuer,
	}, ext)
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })
	workerEnqueuer, err := jobs.NewEnqueuer(workerPool)
	if err != nil {
		t.Fatalf("NewEnqueuer(workerPool): %v", err)
	}
	workerAsm, err := bootstrap.AssembleWorkersWithExtension(bootstrap.InfraDeps{
		Pool:            workerPool,
		WorkerPool:      workerPool,
		SystemReader:    workerPool,
		Limiter:         redistest.NewFakeRateLimiter(true),
		Enqueuer:        workerEnqueuer,
		BreakerRegistry: asm.BreakerRegistry,
		IAM:             &cfg.IAM,
		Notifications:   &cfg.Notifications,
	}, ext)
	if err != nil {
		t.Fatalf("AssembleWorkersWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = workerAsm.Close() })

	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		iam.NewPublicAuthenticator(iam.PublicAuthConfig{
			SessionCookieName: cfg.IAM.SessionCookieName,
			TenantHeader:      cfg.Edge.TenantHeader,
			SingleTenant:      cfg.IAM.Tenancy.Mode == iampub.TenancyModeSingle,
		}, asm.IAM.CredentialResolver()),
		nil,
	))
	pubSrv.Start()

	pubIAMClient := harness.NewPublicClients(pubSrv.Client(), pubSrv.URL)

	// Provision Tenant A & Tenant B end-to-end over real HTTP + EdgeMiddleware + ConnectRPC CreateTenant!
	tenantARes := provisionTenantViaConnectRPC(t, pool, pubSrv.URL, pubIAMClient, "alice@alpha.example.com", "Alice Alpha", "tenant-alpha", "Alpha Tenant")

	// Duplicate slug must return Connect CodeAlreadyExists + structured ErrorDetail iam.tenant_slug_taken!
	dupUser := insertTestUser(t, pool, "other@alpha.example.com", "Other User")
	dupCookie := harness.IssueCustomerSessionCookie(t, pool, dupUser.ID, iampub.LocalSessionCookieName)
	_, dupErr := pubIAMClient.CreateTenant(customerContext(ctx, dupCookie, pubSrv.URL, ""), &iamv1.CreateTenantRequest{
		Slug:        "tenant-alpha",
		DisplayName: "Duplicate Tenant",
	})
	harness.AssertCode(t, dupErr, connect.CodeAlreadyExists, iampub.CodeTenantSlugTaken)

	tenantBRes := provisionTenantViaConnectRPC(t, pool, pubSrv.URL, pubIAMClient, "bob@bravo.example.com", "Bob Bravo", "tenant-bravo", "Bravo Tenant")

	assertWorkerNoInheritAndWithinSystemRead(t, cfg.IAM, pool, workerPool)

	// CreateTenant publishes iam.tenant.created.v1 via the 1-to-1 subscriber-agnostic outbox:
	// PublishTx enqueues 1 canonical OutboxEventJobArgs per event and 0 direct DeliverEventJobArgs.
	var deliverJobsBeforeRelay int
	if err := pool.RawPool().QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind = $1`, events.DeliverEventJobKind).Scan(&deliverJobsBeforeRelay); err != nil {
		t.Fatalf("query river_job after CreateTenant: %v", err)
	}
	if deliverJobsBeforeRelay != 0 {
		t.Fatalf("expected 0 direct DeliverEventJobArgs before relay, got %d", deliverJobsBeforeRelay)
	}
	var outboxJobs int
	if err := pool.RawPool().QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind = $1`, events.OutboxEventJobKind).Scan(&outboxJobs); err != nil {
		t.Fatalf("query outbox river_job after CreateTenant: %v", err)
	}
	if outboxJobs < 2 {
		t.Fatalf("expected >=2 canonical OutboxEventJobArgs from 2 CreateTenant calls, got %d", outboxJobs)
	}

	// Emit real iam.tenant.audit.v1 domain events for both tenants via IAM writes and drain via workerPool (role_worker).
	keyCtxA, keyInfoA := connect.NewClientContext(ctx)
	keyRespA, keyErr := pubIAMClient.CreateTenantAPIKey(customerContext(keyCtxA, tenantARes.SessionCookie, pubSrv.URL, tenantARes.Tenant.ID.String()), &iamv1.CreateTenantAPIKeyRequest{
		Name: "alpha-audit-seed", Scopes: []string{string(iampub.PermTenantRead)},
	})
	if keyErr != nil {
		t.Fatalf("CreateTenantAPIKey(Tenant A) failed: %v", keyErr)
	}
	auditTraceIDA := strings.TrimSpace(keyInfoA.ResponseHeader().Get("X-Trace-Id"))
	keyCtxB, keyInfoB := connect.NewClientContext(ctx)
	keyRespB, keyErr := pubIAMClient.CreateTenantAPIKey(customerContext(keyCtxB, tenantBRes.SessionCookie, pubSrv.URL, tenantBRes.Tenant.ID.String()), &iamv1.CreateTenantAPIKeyRequest{
		Name: "bravo-audit-seed", Scopes: []string{string(iampub.PermTenantRead)},
	})
	if keyErr != nil {
		t.Fatalf("CreateTenantAPIKey(Tenant B) failed: %v", keyErr)
	}
	auditTraceIDB := strings.TrimSpace(keyInfoB.ResponseHeader().Get("X-Trace-Id"))

	assertRiverDomainEventsDrainCleanly(t, workerPool, workerAsm.Registry)

	mu.Lock()
	gotDelivered := len(deliveredEvents)
	mu.Unlock()
	if gotDelivered < 2 {
		t.Fatalf("expected >=2 delivered iam.tenant.audit.v1 events from CreateTenantAPIKey, got %d", gotDelivered)
	}

	// Verify global domain event transactional outbox enqueueing, idempotent HandleGlobalTx delivery via sys_event_inbox,
	// 0-subscriber zero-write behavior, and fail-closed tenant table RLS for bare role_app_tenant.
	assertGlobalEventPublishDeliveryAndTenantRLSIsolation(t, pool, enqueuer, asm.Publisher)

	assertForceRLSCrossTenantIsolation(t, pubSrv.URL, pubIAMClient, pool, tenantARes, tenantBRes)

	assertAdminROCrossTenantReadAndWriteDenial(t, adminROPool)

	assertHostAdminLifelineAndInternalAccess(
		t, cfg, asm, pool, adminROPool, adminRWPool, pubSrv,
		pubIAMClient,
		tenantARes, tenantBRes, keyRespA.GetRawKey(), keyRespB.GetRawKey(),
	)

	assertEndToEndOTelSpansAndRiverLinks(t, adminROPool, prov, auditTraceIDA, auditTraceIDB)

	// Reapply migrations against existing data to confirm full idempotency.
	if err := bootstrap.RunMigrations(ctx, mainMig); err != nil {
		t.Fatalf("second RunMigrations failed (not idempotent): %v", err)
	}
}

func customerContext(ctx context.Context, sessionCookie, origin, tenantID string) context.Context {
	info, ok := connect.CallInfoForClientContext(ctx)
	if !ok {
		ctx, info = connect.NewClientContext(ctx)
	}
	info.RequestHeader().Set("Cookie", sessionCookie)
	info.RequestHeader().Set("Origin", origin)
	return harness.TenantContext(ctx, tenantID)
}

func insertTestUser(t *testing.T, pool *db.Pool, email, displayName string) iampub.User {
	t.Helper()
	ctx := t.Context()
	uid := iampub.NewUserID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	normalized := strings.ToLower(strings.TrimSpace(email))
	handle := strings.ReplaceAll(uid.UUID().String(), "-", "")
	if _, err := pool.RawPool().Exec(
		ctx,
		`INSERT INTO iam_users (id, email, email_normalized, display_name, handle, status, locale, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, 'ACTIVE', 'en-US', $6, $6)`,
		uid.UUID(), email, normalized, displayName, handle, now,
	); err != nil {
		t.Fatalf("insert test iam_users(%s): %v", email, err)
	}
	return iampub.User{
		ID:              uid,
		Email:           email,
		EmailNormalized: normalized,
		DisplayName:     displayName,
		Handle:          handle,
		Status:          iampub.UserActive,
		Locale:          "en-US",
		CreatedAt:       now,
	}
}

func provisionTenantViaConnectRPC(
	t *testing.T,
	pool *db.Pool,
	pubURL string,
	client harness.PublicClients,
	email, userDisplayName, tenantSlug, tenantDisplayName string,
) bootstrappedTenant {
	t.Helper()

	user := insertTestUser(t, pool, email, userDisplayName)
	cookieName := iampub.LocalSessionCookieName
	if strings.HasPrefix(pubURL, "https://") {
		cookieName = iampub.HostSessionCookieName
	}
	sessionCookie := harness.IssueCustomerSessionCookie(t, pool, user.ID, cookieName)
	resp, err := client.CreateTenant(customerContext(t.Context(), sessionCookie, pubURL, ""), &iamv1.CreateTenantRequest{
		Slug:        tenantSlug,
		DisplayName: tenantDisplayName,
	})
	if err != nil {
		t.Fatalf("ConnectRPC CreateTenant(%s) failed: %v", tenantSlug, err)
	}

	tenantMsg := resp.GetMembership().GetTenant()
	tenantID, err := iampub.ParseTenantID(tenantMsg.GetId())
	if err != nil {
		t.Fatalf("ParseTenantID(%q): %v", tenantMsg.GetId(), err)
	}

	return bootstrappedTenant{
		User:          user,
		SessionCookie: sessionCookie,
		Tenant: iampub.Tenant{
			ID:          tenantID,
			Slug:        tenantMsg.GetSlug(),
			DisplayName: tenantMsg.GetDisplayName(),
			CreatedBy:   user.ID,
			CreatedAt:   tenantMsg.GetCreatedAt().AsTime(),
		},
	}
}

func assertWorkerNoInheritAndWithinSystemRead(t *testing.T, iamCfg iam.Config, tenantPool, workerPool *db.Pool) {
	t.Helper()
	ctx := t.Context()

	// Verify role_worker has WITH INHERIT FALSE on role_system_ro in pg_auth_members.
	var inheritOpt bool
	if err := workerPool.RawPool().QueryRow(ctx, `
		SELECT m.inherit_option
		  FROM pg_auth_members m
		  JOIN pg_roles r ON r.oid = m.roleid
		  JOIN pg_roles member ON member.oid = m.member
		 WHERE r.rolname = 'role_system_ro'
		   AND member.rolname = 'role_worker'
	`).Scan(&inheritOpt); err != nil {
		t.Fatalf("query role_worker membership in role_system_ro: %v", err)
	}
	if inheritOpt {
		t.Fatal("role_worker MUST inherit role_system_ro WITH INHERIT FALSE")
	}

	// Bare query as role_worker without SET LOCAL ROLE role_system_ro must see 0 tenant rows under FORCE RLS.
	var bareCount int
	if err := workerPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM iam_tenants`).Scan(&bareCount); err != nil {
		t.Fatalf("bare role_worker count on iam_tenants: %v", err)
	}
	if bareCount != 0 {
		t.Fatalf("expected 0 bare rows on iam_tenants for role_worker (WITH INHERIT FALSE), got %d", bareCount)
	}

	// role_app_tenant must NOT be permitted to escalate via WithinSystemRead.
	if err := tenantPool.WithinSystemRead(ctx, func(context.Context, db.GlobalReader) error { return nil }); err == nil {
		t.Fatal("role_app_tenant must be denied SET LOCAL ROLE role_system_ro in WithinSystemRead")
	}

	// role_worker WithinSystemRead activates role_system_ro and reads across both tenants cleanly.
	var tenants []iampub.Tenant
	if err := workerPool.WithinSystemRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		mod := iam.New(iamCfg, iam.Dependencies{GlobalReader: r})
		var listErr error
		tenants, listErr = mod.ListTenantsBySlugsGlobal(txCtx, []string{"tenant-alpha", "tenant-bravo"})
		return listErr
	}); err != nil {
		t.Fatalf("role_worker WithinSystemRead failed: %v", err)
	}
	if len(tenants) < 2 {
		t.Fatalf("expected >=2 tenants visible inside role_worker WithinSystemRead, got %d", len(tenants))
	}
}

func assertPureOSSDatabaseHasZeroCloudTables(t *testing.T, testDB *dbtest.TestDatabase) {
	t.Helper()
	ctx := t.Context()
	conn := testDB.OpenMigrator(t)

	var cloudTables int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = 'cloud'`).Scan(&cloudTables); err != nil {
		t.Fatalf("query cloud schema tables: %v", err)
	}
	if cloudTables != 0 {
		t.Fatalf("expected 0 tables in cloud schema on pure OSS database, got %d", cloudTables)
	}

	var publicCloudTables int
	if err := conn.QueryRow(
		ctx,
		`SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = 'public'
		   AND (table_name LIKE 'bill\_%' ESCAPE '\'
		     OR table_name LIKE 'audit\_%' ESCAPE '\'
		     OR table_name LIKE 'ops\_%' ESCAPE '\'
		     OR table_name LIKE 'sup\_%' ESCAPE '\'
		     OR table_name IN ('sys_feature_flags', 'sys_flag_segments'))`,
	).Scan(&publicCloudTables); err != nil {
		t.Fatalf("query public cloud-only tables: %v", err)
	}
	if publicCloudTables != 0 {
		t.Fatalf("expected 0 Cloud-only tables in public schema on pure OSS database, got %d", publicCloudTables)
	}
}

func assertZeroSuperuserAndBypassRLS(t *testing.T, pool *db.Pool) {
	t.Helper()
	ctx := t.Context()

	requiredRoles := []string{
		"role_migrator",
		"role_app_tenant",
		"role_admin_ro",
		"role_admin_rw",
		"role_system_ro",
		"role_worker",
	}

	rows, err := pool.RawPool().Query(
		ctx,
		`SELECT rolname, rolsuper, rolbypassrls
		   FROM pg_roles
		  WHERE rolname = ANY($1::text[])
		  ORDER BY rolname`,
		requiredRoles,
	)
	if err != nil {
		t.Fatalf("query pg_roles: %v", err)
	}
	defer rows.Close()

	seen := make(map[string]bool, len(requiredRoles))
	for rows.Next() {
		var name string
		var isSuper, isBypassRLS bool
		if err := rows.Scan(&name, &isSuper, &isBypassRLS); err != nil {
			t.Fatalf("scan pg_roles: %v", err)
		}
		seen[name] = true
		if isSuper {
			t.Errorf("role %q MUST NOT have SUPERUSER", name)
		}
		if isBypassRLS {
			t.Errorf("role %q MUST NOT have BYPASSRLS", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate pg_roles: %v", err)
	}

	for _, want := range requiredRoles {
		if !seen[want] {
			t.Errorf("expected runtime role %q to exist in pg_roles", want)
		}
	}
}

func assertForceRLSCrossTenantIsolation(
	t *testing.T,
	pubURL string,
	pubIAMClient harness.PublicClients,
	tenantPool *db.Pool,
	tenantA bootstrappedTenant,
	tenantB bootstrappedTenant,
) {
	t.Helper()
	ctx := t.Context()

	tenantAUUID := tenantA.Tenant.ID.UUID()
	tenantBUUID := tenantB.Tenant.ID.UUID()

	// Verify WithinTenantRead enforces non-nil TenantID and rejects nested transactions.
	if err := tenantPool.WithinTenantRead(ctx, uuid.Nil(), func(context.Context, db.Reader) error { return nil }); !errors.Is(err, db.ErrInvalidTenantID) {
		t.Fatalf("expected ErrInvalidTenantID, got %v", err)
	}
	err := tenantPool.WithinTenantRead(ctx, tenantAUUID, func(innerCtx context.Context, _ db.Reader) error {
		return tenantPool.WithinTenantRead(innerCtx, tenantBUUID, func(context.Context, db.Reader) error {
			return nil
		})
	})
	if !errors.Is(err, db.ErrNestedTx) {
		t.Fatalf("expected ErrNestedTx on nested WithinTenantRead, got %v", err)
	}

	// Verify unscoped queries as role_app_tenant return 0 rows (fail-closed FORCE RLS when app.tenant_id is unset).
	for _, check := range []struct{ table, sql string }{
		{"iam_tenants", "SELECT count(*) FROM iam_tenants"},
		{"iam_tenant_members", "SELECT count(*) FROM iam_tenant_members"},
	} {
		var count int
		if qErr := tenantPool.RawPool().QueryRow(ctx, check.sql).Scan(&count); qErr != nil {
			t.Fatalf("unscoped count on %s failed: %v", check.table, qErr)
		}
		if count != 0 {
			t.Fatalf("expected 0 visible rows on %s without app.tenant_id set, got %d", check.table, count)
		}
	}

	// Verify Tenant A RLS scope sees ONLY Tenant A rows across iam_tenants and iam_tenant_members.
	assertSingleTenantVisibleInRLSScope(t, tenantPool, tenantAUUID, tenantBUUID)
	assertSingleTenantVisibleInRLSScope(t, tenantPool, tenantBUUID, tenantAUUID)

	// Verify full HTTP + EdgeMiddleware + ConnectRPC + WithinTenantRead isolation for Customer A vs Customer B!
	tenantRespA, err := pubIAMClient.GetCurrentTenant(customerContext(ctx, tenantA.SessionCookie, pubURL, tenantA.Tenant.ID.String()), &iamv1.GetCurrentTenantRequest{})
	if err != nil || tenantRespA.GetTenant().GetId() != tenantA.Tenant.ID.String() || tenantRespA.GetTenant().GetSlug() != "tenant-alpha" {
		t.Fatalf("GetCurrentTenant(Tenant A) unexpected result: %+v, err=%v", tenantRespA, err)
	}

	tenantRespB, err := pubIAMClient.GetCurrentTenant(customerContext(ctx, tenantB.SessionCookie, pubURL, tenantB.Tenant.ID.String()), &iamv1.GetCurrentTenantRequest{})
	if err != nil || tenantRespB.GetTenant().GetId() != tenantB.Tenant.ID.String() || tenantRespB.GetTenant().GetSlug() != "tenant-bravo" {
		t.Fatalf("GetCurrentTenant(Tenant B) unexpected result: %+v, err=%v", tenantRespB, err)
	}

	// Verify Tenant A invitation write + cross-tenant isolation over ConnectRPC.
	invResp, err := pubIAMClient.CreateTenantInvitation(customerContext(ctx, tenantA.SessionCookie, pubURL, tenantA.Tenant.ID.String()), &iamv1.CreateTenantInvitationRequest{
		Email: tenantB.User.Email,
		Role:  string(iampub.RoleMember),
	})
	if err != nil || invResp.GetInvitation().GetTenantId() != tenantA.Tenant.ID.String() {
		t.Fatalf("ConnectRPC CreateTenantInvitation failed: resp=%+v err=%v", invResp, err)
	}
	listBInv, err := pubIAMClient.ListTenantInvitations(customerContext(ctx, tenantB.SessionCookie, pubURL, tenantB.Tenant.ID.String()), &iamv1.ListTenantInvitationsRequest{})
	if err != nil || len(listBInv.GetItems()) != 0 {
		t.Fatalf("Tenant B unexpectedly saw Tenant A invitations: resp=%+v err=%v", listBInv, err)
	}
}

func assertSingleTenantVisibleInRLSScope(
	t *testing.T,
	tenantPool *db.Pool,
	activeTenant uuid.UUID,
	otherTenant uuid.UUID,
) {
	t.Helper()
	ctx := t.Context()

	roTx, err := tenantPool.RawPool().BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin read-only tx: %v", err)
	}
	defer func() { _ = roTx.Rollback(ctx) }()

	if _, err := roTx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", activeTenant.String()); err != nil {
		t.Fatalf("set_config app.tenant_id: %v", err)
	}

	queries := []struct {
		name string
		sql  string
	}{
		{name: "iam_tenants", sql: "SELECT id FROM iam_tenants"},
		{name: "iam_tenant_members", sql: "SELECT tenant_id FROM iam_tenant_members"},
	}

	for _, q := range queries {
		rows, qErr := roTx.Query(ctx, q.sql)
		if qErr != nil {
			t.Fatalf("query %s under tenant %s: %v", q.name, activeTenant, qErr)
		}
		var ids []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if scanErr := rows.Scan(&id); scanErr != nil {
				rows.Close()
				t.Fatalf("scan %s: %v", q.name, scanErr)
			}
			ids = append(ids, id)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			t.Fatalf("rows err %s: %v", q.name, rowsErr)
		}
		rows.Close()

		if len(ids) == 0 {
			t.Fatalf("expected >=1 row in %s for active tenant %s, got 0", q.name, activeTenant)
		}
		for _, gotID := range ids {
			if gotID == otherTenant {
				t.Fatalf("CROSS-TENANT RLS BREACH in %s: active tenant %s saw row belonging to %s", q.name, activeTenant, otherTenant)
			}
			if gotID != activeTenant {
				t.Fatalf("unexpected tenant ID %s in %s when active tenant is %s", gotID, q.name, activeTenant)
			}
		}
	}
}

func assertAdminROCrossTenantReadAndWriteDenial(
	t *testing.T,
	adminROPool *db.Pool,
) {
	t.Helper()
	ctx := t.Context()

	// role_admin_ro sees both User A and User B as well as both Tenant A and Tenant B under FORCE RLS.
	var userCount, tenantCount int
	if err := adminROPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM iam_users`).Scan(&userCount); err != nil {
		t.Fatalf("role_admin_ro count iam_users: %v", err)
	}
	if userCount < 2 {
		t.Fatalf("expected at least 2 users visible to role_admin_ro, got %d", userCount)
	}
	if err := adminROPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM iam_tenants`).Scan(&tenantCount); err != nil {
		t.Fatalf("role_admin_ro count iam_tenants: %v", err)
	}
	if tenantCount < 2 {
		t.Fatalf("expected at least 2 tenants visible to role_admin_ro, got %d", tenantCount)
	}

	// Attempting INSERT as role_admin_ro MUST fail with SQLSTATE 42501.
	_, insertErr := adminROPool.RawPool().Exec(
		ctx,
		`INSERT INTO iam_users (id, email, display_name) VALUES ($1, 'illegal@example.com', 'Illegal Write')`,
		uuid.NewV7(),
	)
	if insertErr == nil {
		t.Fatal("expected INSERT as role_admin_ro to fail with permission denied")
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](insertErr); !ok || pgErr.Code != "42501" {
		t.Fatalf("expected SQLSTATE 42501 for role_admin_ro INSERT, got %v", insertErr)
	}
}

func assertRiverDomainEventsDrainCleanly(
	t *testing.T,
	workerPool *db.Pool,
	workerReg *jobs.Registry,
) {
	t.Helper()
	ctx := t.Context()

	workerCfg := jobs.DefaultWorkerConfig()
	workerCfg.DrainTimeout = 5 * time.Second
	workerClient, err := jobs.NewWorkerClient(workerPool, workerReg, workerCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(workerPool): %v", err)
	}
	if startErr := workerClient.Start(ctx); startErr != nil {
		t.Fatalf("workerClient.Start: %v", startErr)
	}
	defer func() { _ = workerClient.Stop(ctx) }()

	harness.Eventually(t, "event relay outbox drain", func() bool {
		var fanoutTotal, relayDone, relayPending, deliverPending int
		qErr := workerPool.RawPool().QueryRow(
			ctx,
			`SELECT
			   count(*) FILTER (WHERE kind = 'kernel.domain_event_fanout'),
			   count(*) FILTER (WHERE queue = $1 AND kind = $2 AND state = 'completed'),
			   count(*) FILTER (WHERE kind = $2 AND state NOT IN ('completed', 'discarded', 'cancelled')),
			   count(*) FILTER (WHERE kind = $3 AND state NOT IN ('completed', 'discarded', 'cancelled'))
			 FROM river_job`,
			bootstrap.EventRelayQueue,
			events.OutboxEventJobKind,
			events.DeliverEventJobKind,
		).Scan(&fanoutTotal, &relayDone, &relayPending, &deliverPending)
		if qErr != nil {
			t.Fatalf("query river_job completion: %v", qErr)
		}
		if fanoutTotal != 0 {
			t.Fatalf("expected 0 obsolete kernel.domain_event_fanout jobs, got %d", fanoutTotal)
		}
		return relayDone >= 4 && relayPending == 0 && deliverPending == 0
	})
}

func assertEndToEndOTelSpansAndRiverLinks(
	t *testing.T,
	adminROPool *db.Pool,
	prov *telemetrytest.Providers,
	traceIDA string,
	traceIDB string,
) {
	t.Helper()
	ctx := t.Context()

	// Verify river_job persisted non-empty W3C traceparent values in both args and metadata matching the HTTP/ConnectRPC traces.
	rows, err := adminROPool.RawPool().Query(
		ctx,
		`SELECT args->>'traceparent', metadata->>'traceparent'
		   FROM public.river_job
		  WHERE kind = $1
		    AND coalesce(args->>'traceparent', '') <> ''
		    AND coalesce(metadata->>'traceparent', '') <> ''`,
		events.OutboxEventJobKind,
	)
	if err != nil {
		t.Fatalf("query river_job traceparent: %v", err)
	}
	defer rows.Close()

	var traceParents []string
	var sawArgsTraceA, sawArgsTraceB, sawMetaTraceA, sawMetaTraceB bool
	for rows.Next() {
		var argsTP, metaTP string
		if scanErr := rows.Scan(&argsTP, &metaTP); scanErr != nil {
			t.Fatalf("scan river_job traceparent: %v", scanErr)
		}
		traceParents = append(traceParents, argsTP)
		if traceIDA != "" && strings.Contains(argsTP, traceIDA) {
			sawArgsTraceA = true
		}
		if traceIDB != "" && strings.Contains(argsTP, traceIDB) {
			sawArgsTraceB = true
		}
		if traceIDA != "" && strings.Contains(metaTP, traceIDA) {
			sawMetaTraceA = true
		}
		if traceIDB != "" && strings.Contains(metaTP, traceIDB) {
			sawMetaTraceB = true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate river_job traceparents: %v", err)
	}
	if len(traceParents) < 2 {
		t.Fatalf("expected >=2 river_job %s rows with args and metadata W3C traceparent populated, got %v", events.OutboxEventJobKind, traceParents)
	}
	if !sawArgsTraceA || !sawArgsTraceB || !sawMetaTraceA || !sawMetaTraceB {
		t.Fatalf("expected river_job args/metadata traceparent to contain CreateTenantAPIKey traces %q and %q (args=%v/%v meta=%v/%v)",
			traceIDA, traceIDB, sawArgsTraceA, sawArgsTraceB, sawMetaTraceA, sawMetaTraceB)
	}

	// Verify exported OTel spans include HTTP edge, ConnectRPC, DB WithinTenantTx, and linked River consumer spans.
	spans := prov.Spans()
	if len(spans) == 0 {
		t.Fatal("expected non-empty exported OpenTelemetry spans")
	}

	var (
		edgeSpanCnt     int
		dupConnectSpan  bool
		hasTenantTxSpan bool
		linkedTraceIDs  = make(map[string]bool)
		consumerSpanCnt int
		fanoutSpanCnt   int
	)

	wantCreateTenantSpan := "POST " + iamv1connect.TenantServiceCreateTenantProcedure
	for _, sp := range spans {
		for _, attr := range sp.Attributes {
			if string(attr.Key) == "db.query.text" || string(attr.Key) == "db.statement" {
				t.Fatalf("privacy violation: exported span %q leaked raw SQL attribute %q", sp.Name, attr.Key)
			}
		}

		switch {
		case sp.Name == wantCreateTenantSpan:
			if sp.SpanKind == trace.SpanKindServer {
				edgeSpanCnt++
			}
		case !strings.HasPrefix(sp.Name, "POST ") && strings.Contains(sp.Name, ".TenantService/"):
			if sp.SpanKind == trace.SpanKindServer {
				dupConnectSpan = true
			}
		case sp.Name == "db.WithinTenantTx":
			hasTenantTxSpan = true
		case sp.Name == "river.work/kernel.domain_event_fanout":
			fanoutSpanCnt++
		case sp.Name == "river.work/kernel.event_relay":
			consumerSpanCnt++
			if sp.SpanKind != trace.SpanKindConsumer {
				t.Errorf("expected SpanKindConsumer on %s, got %v", sp.Name, sp.SpanKind)
			}
			for _, lnk := range sp.Links {
				if lnk.SpanContext.IsValid() {
					linkedTraceIDs[lnk.SpanContext.TraceID().String()] = true
				}
			}
		}
	}

	if edgeSpanCnt < 2 {
		t.Errorf("expected >=2 otelhttp server spans %q, got %d", wantCreateTenantSpan, edgeSpanCnt)
	}
	if dupConnectSpan {
		t.Error("expected 0 duplicate otelconnect SpanKindServer spans on :18080")
	}
	if !hasTenantTxSpan {
		t.Error("expected kernel/db span 'db.WithinTenantTx'")
	}
	if fanoutSpanCnt != 0 {
		t.Errorf("expected 0 obsolete River consumer spans 'river.work/kernel.domain_event_fanout', got %d", fanoutSpanCnt)
	}
	if consumerSpanCnt < 2 {
		t.Errorf("expected >=2 River consumer spans 'river.work/kernel.event_relay', got %d", consumerSpanCnt)
	}
	if !linkedTraceIDs[traceIDA] || !linkedTraceIDs[traceIDB] {
		t.Errorf("expected River consumer spans to link back to CreateTenantAPIKey traces %q and %q, got linked traces %v", traceIDA, traceIDB, linkedTraceIDs)
	}
}

func assertGlobalEventPublishDeliveryAndTenantRLSIsolation(
	t *testing.T,
	pool *db.Pool,
	enqueuer jobs.Enqueuer,
	publisher events.Publisher,
) {
	t.Helper()
	ctx := t.Context()

	// 1. Bare role_app_tenant connection outside WithinTenant* must see 0 tenant rows under fail-closed FORCE RLS.
	for _, check := range []struct{ table, sql string }{
		{"iam_tenants", "SELECT count(*) FROM iam_tenants"},
		{"iam_tenant_members", "SELECT count(*) FROM iam_tenant_members"},
	} {
		var bareCount int
		if err := pool.RawPool().QueryRow(ctx, check.sql).Scan(&bareCount); err != nil {
			t.Fatalf("bare %s query: %v", check.table, err)
		}
		if bareCount != 0 {
			t.Fatalf("bare role_app_tenant saw %d %s rows, want 0", bareCount, check.table)
		}
	}

	// 2. PublishTx with ScopeGlobal writes 1 canonical OutboxEventJobArgs row into public.river_job (0 DeliverEventJobArgs),
	//    and RelayWorker with 0 matching subscribers completes it as a no-op.
	unsubEventID := uuid.NewV7()
	if err := pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return publisher.PublishTx(txCtx, tx, events.Envelope{
			ID:      unsubEventID,
			Source:  "domains/widgets",
			Type:    "widgets.global_unsubscribed.v1",
			Scope:   events.ScopeGlobal,
			Subject: "unsubscribed-1",
			Data:    map[string]string{"tier": "standard"},
		})
	}); err != nil {
		t.Fatalf("WithinGlobalTx 0-subscriber PublishTx failed: %v", err)
	}
	var unsubOutboxJobs, unsubDeliverJobs int
	if err := pool.RawPool().QueryRow(
		ctx,
		`SELECT
		   count(*) FILTER (WHERE kind = $1),
		   count(*) FILTER (WHERE kind = $2)
		 FROM public.river_job
		 WHERE args->>'event_id' = $3`,
		events.OutboxEventJobKind,
		events.DeliverEventJobKind,
		unsubEventID.String(),
	).Scan(&unsubOutboxJobs, &unsubDeliverJobs); err != nil {
		t.Fatalf("query river_job for 0-subscriber global event: %v", err)
	}
	if unsubOutboxJobs != 1 || unsubDeliverJobs != 0 {
		t.Fatalf("expected (1 outbox, 0 deliver) river_job rows for 0-subscriber PublishTx, got (%d, %d)", unsubOutboxJobs, unsubDeliverJobs)
	}

	// 3. PublishTx atomically enqueues 1 OutboxEventJobArgs into river_job
	//    and rolls back cleanly if the surrounding transaction aborts.
	const globalEventType = "widgets.global_reconcile.v1"
	const globalConsumer = "test.widgets_global_reconcile"

	globalReg := events.NewSubscriberRegistry()
	var (
		mu            sync.Mutex
		handledCalls  int
		handledEvents []events.StoredEvent
	)
	globalReg.Register(events.Subscriber{
		Name:       globalConsumer,
		EventTypes: []string{globalEventType},
		Handler: events.GlobalTxHandler(func(_ context.Context, _ db.GlobalTx, evt events.StoredEvent) error {
			mu.Lock()
			handledCalls++
			handledEvents = append(handledEvents, evt)
			mu.Unlock()
			return nil
		}),
	})
	subscribedPub := events.NewTxPublisher(enqueuer)

	rolledBackID := uuid.NewV7()
	sentinelRollbackErr := errors.New("intentional global tx rollback")
	if err := pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if pubErr := subscribedPub.PublishTx(txCtx, tx, events.Envelope{
			ID:      rolledBackID,
			Source:  "domains/widgets",
			Type:    globalEventType,
			Scope:   events.ScopeGlobal,
			Subject: "rollback-1",
			Data:    map[string]string{"tier": "aborted"},
		}); pubErr != nil {
			return pubErr
		}
		return sentinelRollbackErr
	}); !errors.Is(err, sentinelRollbackErr) {
		t.Fatalf("expected rollback sentinel error, got %v", err)
	}
	var rolledBackJobs int
	if err := pool.RawPool().QueryRow(
		ctx,
		`SELECT count(*) FROM public.river_job WHERE kind = $1 AND args->>'event_id' = $2`,
		events.OutboxEventJobKind,
		rolledBackID.String(),
	).Scan(&rolledBackJobs); err != nil {
		t.Fatalf("query river_job after rolled-back PublishTx: %v", err)
	}
	if rolledBackJobs != 0 {
		t.Fatalf("expected 0 river_job rows after rolled-back PublishTx, got %d", rolledBackJobs)
	}

	globalEventID := uuid.NewV7()
	if err := pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return subscribedPub.PublishTx(txCtx, tx, events.Envelope{
			ID:      globalEventID,
			Source:  "domains/widgets",
			Type:    globalEventType,
			Scope:   events.ScopeGlobal,
			Subject: "reconcile-1",
			Data:    map[string]string{"tier": "standard"},
		})
	}); err != nil {
		t.Fatalf("WithinGlobalTx subscribed PublishTx failed: %v", err)
	}

	var rawArgs []byte
	if err := pool.RawPool().QueryRow(
		ctx,
		`SELECT args FROM public.river_job WHERE kind = $1 AND args->>'event_id' = $2`,
		events.OutboxEventJobKind,
		globalEventID.String(),
	).Scan(&rawArgs); err != nil {
		t.Fatalf("load OutboxEventJobArgs from river_job: %v", err)
	}
	var outboxArgs events.OutboxEventJobArgs
	if err := json.Unmarshal(rawArgs, &outboxArgs); err != nil {
		t.Fatalf("unmarshal OutboxEventJobArgs: %v", err)
	}
	if outboxArgs.EventID != globalEventID ||
		outboxArgs.EventType != globalEventType ||
		outboxArgs.Scope != events.ScopeGlobal ||
		outboxArgs.TenantID != uuid.Nil() ||
		outboxArgs.Subject != "reconcile-1" ||
		len(outboxArgs.Payload) == 0 {
		t.Fatalf("unexpected OutboxEventJobArgs persisted in river_job: %+v", outboxArgs)
	}

	// 4. DeliverSubscriberEvent executes GlobalTxHandler idempotently via public.sys_event_inbox.
	deliverArgs := events.DeliverEventJobArgs{
		ConsumerName: globalConsumer,
		EventID:      outboxArgs.EventID,
		Source:       outboxArgs.Source,
		EventType:    outboxArgs.EventType,
		Scope:        outboxArgs.Scope,
		TenantID:     outboxArgs.TenantID,
		Subject:      outboxArgs.Subject,
		OccurredAt:   outboxArgs.OccurredAt,
		TraceParent:  outboxArgs.TraceParent,
		TraceState:   outboxArgs.TraceState,
		RequestID:    outboxArgs.RequestID,
		Payload:      outboxArgs.Payload,
	}
	ranFirst, err := events.DeliverSubscriberEvent(ctx, pool, globalReg, deliverArgs)
	if err != nil || !ranFirst {
		t.Fatalf("first DeliverSubscriberEvent(GlobalTxHandler) = (%v, %v), want (true, nil)", ranFirst, err)
	}
	ranSecond, err := events.DeliverSubscriberEvent(ctx, pool, globalReg, deliverArgs)
	if err != nil || ranSecond {
		t.Fatalf("duplicate DeliverSubscriberEvent(GlobalTxHandler) = (%v, %v), want (false, nil)", ranSecond, err)
	}
	mu.Lock()
	gotCalls := handledCalls
	var gotEvt events.StoredEvent
	if len(handledEvents) > 0 {
		gotEvt = handledEvents[0]
	}
	mu.Unlock()
	if gotCalls != 1 || gotEvt.ID != globalEventID || gotEvt.Type != globalEventType || gotEvt.TenantID != uuid.Nil() || gotEvt.Subject != "reconcile-1" {
		t.Fatalf("unexpected HandleGlobalTx execution: calls=%d evt=%+v", gotCalls, gotEvt)
	}
	var payloadMap map[string]string
	if unmarshalErr := json.Unmarshal(gotEvt.Payload, &payloadMap); unmarshalErr != nil || payloadMap["tier"] != "standard" {
		t.Fatalf("unexpected HandleGlobalTx payload: %q (err=%v)", string(gotEvt.Payload), unmarshalErr)
	}
	var inboxRows int
	if err := pool.RawPool().QueryRow(
		ctx,
		`SELECT count(*) FROM public.sys_event_inbox WHERE consumer_name = $1 AND event_id = $2`,
		globalConsumer,
		globalEventID,
	).Scan(&inboxRows); err != nil {
		t.Fatalf("query sys_event_inbox for global consumer: %v", err)
	}
	if inboxRows != 1 {
		t.Fatalf("expected 1 sys_event_inbox row for global consumer, got %d", inboxRows)
	}

	// 5. WithinGlobalTx scope and bare role_app_tenant STILL observe 0 rows on tenant tables under FORCE RLS.
	globalTx, txErr := pool.RawPool().Begin(ctx)
	if txErr != nil {
		t.Fatalf("begin global tx: %v", txErr)
	}
	_, _ = globalTx.Exec(ctx, "SELECT set_config('app.global_tx', 'on', true), set_config('app.tenant_id', '', true)")
	var visibleTenants int
	if qErr := globalTx.QueryRow(ctx, `SELECT count(*) FROM iam_tenants`).Scan(&visibleTenants); qErr != nil {
		_ = globalTx.Rollback(ctx)
		t.Fatalf("query tenant iam_tenants in global scope: %v", qErr)
	}
	_ = globalTx.Rollback(ctx)
	if visibleTenants != 0 {
		t.Fatalf("expected 0 iam_tenants rows visible under app.global_tx='on', got %d", visibleTenants)
	}
}

func assertHostAdminLifelineAndInternalAccess(
	t *testing.T,
	cfg bootstrap.APIConfig,
	asm *bootstrap.Assembly,
	pool *db.Pool,
	adminROPool *db.Pool,
	adminRWPool *db.Pool,
	pubSrv *httptest.Server,
	pubIAMClient harness.PublicClients,
	tenantA bootstrappedTenant,
	tenantB bootstrappedTenant,
	rawKeyA string,
	rawKeyB string,
) {
	t.Helper()
	ctx := t.Context()

	// Verify :19090 AuthzService.ResolveAccess and WideEvent logging.
	var internalLogBuf bytes.Buffer
	internalLogger := slog.New(slog.NewJSONHandler(&internalLogBuf, nil))
	internalSrv := httptest.NewTestServer(t, httpkit.InternalEdgeMiddleware(asm.InternalRouter, internalLogger))
	internalSrv.Start()
	internalClient := iamauthzv1connect.NewAuthzServiceClient(rpckit.NewClient(internalSrv.Client(), internalSrv.URL))

	intCtx, cancelInt := context.WithTimeout(ctx, 5*time.Second)
	defer cancelInt()
	resCtx, resInfo := connect.NewClientContext(intCtx)
	resInfo.RequestHeader().Set("X-Memoh-Internal-Token", cfg.InternalRPC.SharedSecret.ExposeSecret())
	resResp, err := internalClient.ResolveAccess(resCtx, &iamauthzv1.ResolveAccessRequest{
		BearerToken:         rawKeyA,
		TenantId:            tenantA.Tenant.ID.String(),
		RequiredPermissions: []string{string(iampub.PermTenantRead)},
	})
	if err != nil || !resResp.GetValid() || !resResp.GetAllowed() || resResp.GetTenantId() != tenantA.Tenant.ID.String() {
		t.Fatalf("AuthzService.ResolveAccess(Tenant A) failed: resp=%+v err=%v", resResp, err)
	}
	if !strings.Contains(internalLogBuf.String(), iamauthzv1connect.AuthzServiceResolveAccessProcedure) {
		t.Fatalf("expected WideEvent log on :19090 InternalEdgeMiddleware, got %q", internalLogBuf.String())
	}

	crossCtx, crossInfo := connect.NewClientContext(intCtx)
	crossInfo.RequestHeader().Set("X-Memoh-Internal-Token", cfg.InternalRPC.SharedSecret.ExposeSecret())
	crossResp, err := internalClient.ResolveAccess(crossCtx, &iamauthzv1.ResolveAccessRequest{
		BearerToken: rawKeyA,
		TenantId:    tenantB.Tenant.ID.String(),
	})
	if err != nil || crossResp.GetAllowed() || crossResp.GetTenantId() != "" {
		t.Fatalf("expected confused-deputy denial for Key A on Tenant B, got %+v err=%v", crossResp, err)
	}

	hostAdmin := asm.IAM.HostAdminAdapter()
	now := time.Now().UTC()

	// Suspend Tenant B via HostAdminAdapter on role_admin_rw WithinGlobalTx.
	var suspendedTenant iampub.Tenant
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var sErr error
		suspendedTenant, _, sErr = hostAdmin.SuspendTenantTx(txCtx, tx, tenantB.Tenant.ID, now)
		return sErr
	}); txErr != nil || suspendedTenant.Status != iampub.TenantActive || !suspendedTenant.IsSuspended() {
		t.Fatalf("HostAdminAdapter.SuspendTenantTx failed: tenant=%+v err=%v", suspendedTenant, txErr)
	}

	// Suspended Tenant B retains lifeline read (GetCurrentTenant) while data-plane ResolveAccess fails for key B.
	if lifelineResp, lifelineErr := pubIAMClient.GetCurrentTenant(customerContext(ctx, tenantB.SessionCookie, pubSrv.URL, tenantB.Tenant.ID.String()), &iamv1.GetCurrentTenantRequest{}); lifelineErr != nil || lifelineResp.GetTenant().GetStatus() != string(iampub.TenantActive) || !lifelineResp.GetTenant().GetSuspended() {
		t.Fatalf("expected GetCurrentTenant lifeline on suspended Tenant B, got resp=%+v err=%v", lifelineResp, lifelineErr)
	}
	suspKeyCtx, suspKeyInfo := connect.NewClientContext(intCtx)
	suspKeyInfo.RequestHeader().Set("X-Memoh-Internal-Token", cfg.InternalRPC.SharedSecret.ExposeSecret())
	suspKeyResp, err := internalClient.ResolveAccess(suspKeyCtx, &iamauthzv1.ResolveAccessRequest{BearerToken: rawKeyB, TenantId: tenantB.Tenant.ID.String()})
	if err != nil || suspKeyResp.GetValid() || suspKeyResp.GetAllowed() {
		t.Fatalf("expected suspended tenant API key B to fail ResolveAccess, got %+v err=%v", suspKeyResp, err)
	}

	var unsuspendedTenant iampub.Tenant
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var uErr error
		unsuspendedTenant, uErr = hostAdmin.UnsuspendTenantTx(txCtx, tx, tenantB.Tenant.ID, now)
		return uErr
	}); txErr != nil || unsuspendedTenant.Status != iampub.TenantActive || unsuspendedTenant.IsSuspended() {
		t.Fatalf("HostAdminAdapter.UnsuspendTenantTx failed: tenant=%+v err=%v", unsuspendedTenant, txErr)
	}

	// HostAdminAdapter user moderation: SuspendUserTx, UnsuspendUserTx, RevokeUserSessionsTx.
	var suspendedUser iampub.User
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var sErr error
		suspendedUser, _, sErr = hostAdmin.SuspendUserTx(txCtx, tx, tenantB.User.ID, now)
		return sErr
	}); txErr != nil || suspendedUser.Status != iampub.UserSuspended {
		t.Fatalf("HostAdminAdapter.SuspendUserTx failed: user=%+v err=%v", suspendedUser, txErr)
	}
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, uErr := hostAdmin.UnsuspendUserTx(txCtx, tx, tenantB.User.ID, now)
		return uErr
	}); txErr != nil {
		t.Fatalf("HostAdminAdapter.UnsuspendUserTx failed: %v", txErr)
	}
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, rErr := hostAdmin.RevokeUserSessionsTx(txCtx, tx, tenantB.User.ID, now)
		return rErr
	}); txErr != nil {
		t.Fatalf("HostAdminAdapter.RevokeUserSessionsTx failed: %v", txErr)
	}

	// Verify iam_auth_security_events immutability trigger!
	if _, insSecErr := pool.RawPool().Exec(
		ctx,
		`INSERT INTO iam_auth_security_events (id, actor_type, action, target_type, target_id, outcome)
		 VALUES ($1, 'customer', 'iam.session.login', 'user', $2, 'success')`,
		uuid.NewV7(), tenantA.User.ID.String(),
	); insSecErr != nil {
		t.Fatalf("insert test iam_auth_security_events row: %v", insSecErr)
	}
	var secID uuid.UUID
	if scanErr := adminROPool.RawPool().QueryRow(ctx, `SELECT id FROM iam_auth_security_events LIMIT 1`).Scan(&secID); scanErr != nil {
		t.Fatalf("select iam_auth_security_events row: %v", scanErr)
	}
	if _, delSecErr := pool.RawPool().Exec(ctx, `UPDATE iam_auth_security_events SET reason = 'tampered' WHERE id = $1`, secID); delSecErr == nil {
		t.Fatal("expected UPDATE on iam_auth_security_events to be blocked by immutability trigger")
	}
}

func TestPostgres18EventIngressSixRoleLayerSeam(t *testing.T) {
	ctx := t.Context()

	stack := harness.StartEmpty(t)
	if err := bootstrap.RunMigrationsWithRiverOptions(ctx, stack.Migrator, app.IsolatedWorkerRiverMigrateOptions()); err != nil {
		t.Fatalf("RunMigrationsWithRiverOptions(IsolatedWorkerRiverMigrateOptions): %v", err)
	}

	pools := stack.DB.OpenRolePools(t)
	appPool := pools.App
	workerPool := pools.Worker
	adminROPool := pools.AdminRO

	// Verify role_app_tenant least-privilege EnqueuerRoles grant cannot DELETE from public.river_job.
	if _, delErr := appPool.RawPool().Exec(ctx, `DELETE FROM public.river_job WHERE id = -1`); delErr == nil {
		t.Fatal("expected role_app_tenant DELETE on public.river_job to fail under IsolatedWorkerRiverMigrateOptions")
	} else if pgErr, ok := errors.AsType[*pgconn.PgError](delErr); !ok || pgErr.Code != "42501" {
		t.Fatalf("expected SQLSTATE 42501 for role_app_tenant DELETE on river_job, got %v", delErr)
	}

	internalSecret := config.NewSecret(bootstrap.DevInternalRPCSharedSecret)
	agentPeerSecret := config.NewSecret("e2e-agent-peer-secret-2026")
	partnerPeerSecret := config.NewSecret("e2e-partner-peer-secret-2026")

	cfg := stack.API
	cfg.Env = "test"
	cfg.Edge.AllowLocalPlainHTTP = true
	cfg.InternalRPC.Enabled = true
	cfg.InternalRPC.SharedSecret = internalSecret
	cfg.IAM.LocalPassword.Enabled = true
	cfg.IAM.OTPPepper = config.NewSecret("dev-otp-pepper-16chars-minimum")
	cfg.Events.IngressPeers = []events.IngressPeerPolicy{
		{
			Name:                "agent-core",
			SharedSecret:        agentPeerSecret,
			AllowedSources:      []string{"agent-core"},
			AllowedTypePrefixes: []string{"agentcore."},
		},
		{
			Name:                "partner-core",
			SharedSecret:        partnerPeerSecret,
			AllowedSources:      []string{"partner-core"},
			AllowedTypePrefixes: []string{"partner."},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("APIConfig.Validate failed: %v", err)
	}

	// Wire API assembly strictly on role_app_tenant (appPool + jobs.NewEnqueuer(appPool)).
	appEnqueuer, err := jobs.NewEnqueuer(appPool)
	if err != nil {
		t.Fatalf("NewEnqueuer(appPool): %v", err)
	}
	apiAsm, err := bootstrap.Assemble(cfg, bootstrap.InfraDeps{
		Pool:     appPool,
		Limiter:  redistest.NewFakeRateLimiter(true),
		Enqueuer: appEnqueuer,
	})
	if err != nil {
		t.Fatalf("bootstrap.Assemble(appPool): %v", err)
	}
	t.Cleanup(func() { _ = apiAsm.Close() })

	internalSrv := httptest.NewTestServer(t, apiAsm.InternalRouter)
	internalSrv.Start()

	// Configure an outbound peer loop detector on WorkerAssembly matching the same event prefix.
	// Ingress events arrive with LocalOnly=true, so RelayWorker MUST NEVER forward them back out.
	var outboundLoopHits atomic.Int64
	loopDetectorSrv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		outboundLoopHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	loopDetectorSrv.Start()

	loopClientCfg := rpckit.DefaultClientConfig(loopDetectorSrv.URL)
	loopClientCfg.SharedSecret = internalSecret
	workerEventsCfg := events.DefaultConfig()
	workerEventsCfg.PeerName = "control-plane"
	workerEventsCfg.Peers = []events.OutboundPeerConfig{
		{
			Name:              "agent-core",
			Client:            loopClientCfg,
			PeerToken:         agentPeerSecret,
			EventTypePrefixes: []string{"agentcore."},
		},
	}
	if valErr := workerEventsCfg.Validate(); valErr != nil {
		t.Fatalf("workerEventsCfg.Validate: %v", valErr)
	}

	const (
		txConsumer             = "test.e2e_ingress_tx_consumer"
		effectConsumer         = "test.e2e_ingress_effect_consumer"
		boundaryTxConsumer     = "test.e2e_boundary_4096_tx_consumer"
		boundaryEffectConsumer = "test.e2e_boundary_4096_effect_consumer"
		multiKeyTxConsumer     = "test.e2e_publish_multikey_tx_consumer"
	)
	var (
		subMu                sync.Mutex
		txEvents             []events.StoredEvent
		effectEvents         []events.StoredEvent
		boundaryTxEvents     []events.StoredEvent
		boundaryEffectEvents []events.StoredEvent
		multiKeyEvents       []events.StoredEvent
		workerExt            = bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{pgEventSubModule(func(reg *events.SubscriberRegistry) {
						reg.Register(events.Subscriber{
							Name:       txConsumer,
							EventTypes: []string{"agentcore.run.completed.v1"},
							Handler: events.TxHandler(func(_ context.Context, _ db.Tx, evt events.StoredEvent) error {
								subMu.Lock()
								txEvents = append(txEvents, evt)
								subMu.Unlock()
								return nil
							}),
						})
						reg.Register(events.Subscriber{
							Name:       effectConsumer,
							EventTypes: []string{"agentcore.run.completed.v1"},
							Handler: events.EffectHandler(func(_ context.Context, evt events.StoredEvent) error {
								subMu.Lock()
								effectEvents = append(effectEvents, evt)
								subMu.Unlock()
								return nil
							}),
						})
						reg.Register(events.Subscriber{
							Name:       boundaryTxConsumer,
							EventTypes: []string{"agentcore.boundary.4096.v1"},
							Handler: events.TxHandler(func(_ context.Context, _ db.Tx, evt events.StoredEvent) error {
								subMu.Lock()
								boundaryTxEvents = append(boundaryTxEvents, evt)
								subMu.Unlock()
								return nil
							}),
						})
						reg.Register(events.Subscriber{
							Name:       boundaryEffectConsumer,
							EventTypes: []string{"agentcore.boundary.4096.v1"},
							Handler: events.EffectHandler(func(_ context.Context, evt events.StoredEvent) error {
								subMu.Lock()
								boundaryEffectEvents = append(boundaryEffectEvents, evt)
								subMu.Unlock()
								return nil
							}),
						})
						reg.Register(events.Subscriber{
							Name:       multiKeyTxConsumer,
							EventTypes: []string{"widgets.multikey.v1"},
							Handler: events.TxHandler(func(_ context.Context, _ db.Tx, evt events.StoredEvent) error {
								subMu.Lock()
								multiKeyEvents = append(multiKeyEvents, evt)
								subMu.Unlock()
								return nil
							}),
						})
					})},
				}
			},
		}
	)

	workerEnqueuer, err := jobs.NewEnqueuer(workerPool)
	if err != nil {
		t.Fatalf("NewEnqueuer(workerPool): %v", err)
	}
	workerAsm, err := bootstrap.AssembleWorkersWithExtension(bootstrap.InfraDeps{
		Pool:          workerPool,
		WorkerPool:    workerPool,
		SystemReader:  workerPool,
		Limiter:       redistest.NewFakeRateLimiter(true),
		Enqueuer:      workerEnqueuer,
		Events:        &workerEventsCfg,
		IAM:           &cfg.IAM,
		Notifications: &cfg.Notifications,
	}, workerExt)
	if err != nil {
		t.Fatalf("AssembleWorkersWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = workerAsm.Close() })

	workerCfg := jobs.DefaultWorkerConfig()
	workerCfg.LeaderElectionDisabled = true
	// Keep periodic RunOnStart maintenance scanners off so exact river_job counts reflect ingress traffic only.
	workerCfg.PeriodicSchedulerDisabled = true
	workerCfg.DrainTimeout = 5 * time.Second
	workerClient, err := jobs.NewWorkerClient(workerPool, workerAsm.Registry, workerCfg)
	if err != nil {
		t.Fatalf("NewWorkerClient(workerPool): %v", err)
	}
	if startErr := workerClient.Start(ctx); startErr != nil {
		t.Fatalf("workerClient.Start: %v", startErr)
	}
	defer func() { _ = workerClient.Stop(context.WithoutCancel(ctx)) }()

	cliCfg := rpckit.DefaultClientConfig(internalSrv.URL)
	cliCfg.SharedSecret = internalSecret
	agentTransport, err := events.NewConnectTransport(
		"agent-core",
		events.OutboundPeerConfig{
			Name:              "control-plane",
			Client:            cliCfg,
			PeerToken:         agentPeerSecret,
			EventTypePrefixes: []string{"agentcore."},
		},
		events.WithConnectHTTPClient(internalSrv.Client()),
	)
	if err != nil {
		t.Fatalf("NewConnectTransport: %v", err)
	}
	rawIngressClient := eventsingressv1connect.NewEventIngressServiceClient(
		rpckit.NewClientWithInterceptors(
			internalSrv.Client(),
			internalSrv.URL,
			[]connect.ClientInterceptor{rpckit.NewClientInterceptor(cliCfg)},
		),
	)

	// (3) Spoofed iam.user.deleted.v1 from agent-core fails closed with PermissionDenied and 0 river_job rows.
	spoofErr := agentTransport.Publish(ctx, events.StoredEvent{
		ID:         uuid.NewV7(),
		Source:     "agent-core",
		Type:       iampub.EventUserDeletedV1,
		Scope:      events.ScopeGlobal,
		OccurredAt: time.Now().UTC(),
		Payload:    []byte(`{"user_id":"spoof"}`),
	})
	if !events.IsTerminal(spoofErr) || connect.CodeOf(spoofErr) != connect.CodePermissionDenied {
		t.Fatalf("spoofed iam.user.deleted.v1 err = %v (code=%v), want Terminal PermissionDenied", spoofErr, connect.CodeOf(spoofErr))
	}
	var spoofJobs int
	if scanErr := adminROPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.river_job`).Scan(&spoofJobs); scanErr != nil {
		t.Fatalf("query river_job count after spoof rejection: %v", scanErr)
	}
	if spoofJobs != 0 {
		t.Fatalf("expected 0 river_job rows after spoofed ingress rejection, got %d", spoofJobs)
	}

	// (1) Authorized ConnectTransport.Publish -> :19090 Deliver (role_app_tenant real PG UniqueOpts insert)
	//     -> role_worker RelayWorker -> DeliverWorker -> sys_event_inbox with ZERO outbound re-relay loop.
	tenantID := uuid.NewV7()
	eventID := uuid.NewV7()
	occurredAt := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	validEvt := events.StoredEvent{
		ID:         eventID,
		Source:     "agent-core",
		Type:       "agentcore.run.completed.v1",
		Scope:      events.ScopeTenant,
		TenantID:   tenantID,
		Subject:    "run_e2e_1",
		OccurredAt: occurredAt,
		Payload:    []byte(`{"run_id":"run_e2e_1"}`),
	}
	if pubErr := agentTransport.Publish(ctx, validEvt); pubErr != nil {
		t.Fatalf("authorized ConnectTransport.Publish failed: %v", pubErr)
	}

	harness.Eventually(t, "6-role ingress event delivery to sys_event_inbox", func() bool {
		var relayDone, deliverDone, pendingJobs, peerJobs, inboxRows int
		if qErr := adminROPool.RawPool().QueryRow(ctx, `
			SELECT
			  count(*) FILTER (WHERE kind = $1 AND state = 'completed' AND args->>'event_id' = $4),
			  count(*) FILTER (WHERE kind = $2 AND state = 'completed' AND args->>'event_id' = $4),
			  count(*) FILTER (WHERE state NOT IN ('completed', 'discarded', 'cancelled')),
			  count(*) FILTER (WHERE kind = $3),
			  (SELECT count(*) FROM public.sys_event_inbox WHERE event_id = $5)
			FROM public.river_job`,
			events.OutboxEventJobKind,
			events.DeliverEventJobKind,
			events.PeerDeliverJobKind,
			eventID.String(),
			eventID,
		).Scan(&relayDone, &deliverDone, &pendingJobs, &peerJobs, &inboxRows); qErr != nil {
			t.Fatalf("query ingress delivery progress: %v", qErr)
		}
		if peerJobs != 0 {
			t.Fatalf("expected 0 PeerDeliverJobKind jobs for LocalOnly ingress event, got %d", peerJobs)
		}
		return relayDone == 1 && deliverDone == 2 && pendingJobs == 0 && inboxRows == 2
	})

	subMu.Lock()
	gotTxLen := len(txEvents)
	gotEffectLen := len(effectEvents)
	subMu.Unlock()
	if gotTxLen != 1 || gotEffectLen != 1 {
		t.Fatalf("expected each subscriber to execute exactly once, got tx=%d effect=%d", gotTxLen, gotEffectLen)
	}
	if hits := outboundLoopHits.Load(); hits != 0 {
		t.Fatalf("expected 0 outbound re-relay loop HTTP requests, got %d", hits)
	}

	// (2) Duplicate Deliver with the same (source, event_id) returns Deduplicated=true without double execution.
	dupCtx, dupInfo := connect.NewClientContext(ctx)
	dupInfo.RequestHeader().Set(events.HeaderEventPeer, "agent-core")
	dupInfo.RequestHeader().Set(events.HeaderEventPeerAuth, agentPeerSecret.ExposeSecret())
	dupResp, err := rawIngressClient.Deliver(dupCtx, &eventsingressv1.DeliverRequest{
		SpecVersion:     events.CloudEventsSpecVersion,
		EventId:         eventID.String(),
		Source:          "agent-core",
		EventType:       "agentcore.run.completed.v1",
		Scope:           eventsingressv1.EventScope_EVENT_SCOPE_TENANT,
		TenantId:        tenantID.String(),
		Subject:         "run_e2e_1",
		OccurredAt:      timestamppb.New(occurredAt),
		DataContentType: events.CloudEventsDataContentType,
		PayloadJson:     []byte(`{"run_id":"run_e2e_1"}`),
	})
	if err != nil {
		t.Fatalf("duplicate Deliver RPC failed: %v", err)
	}
	if !dupResp.GetDeduplicated() {
		t.Fatal("expected duplicate Deliver RPC to return Deduplicated=true")
	}

	// CloudEvents v1.0 (source, id) identity: a different authorized peer/source with the same event_id does NOT collide.
	otherCtx, otherInfo := connect.NewClientContext(ctx)
	otherInfo.RequestHeader().Set(events.HeaderEventPeer, "partner-core")
	otherInfo.RequestHeader().Set(events.HeaderEventPeerAuth, partnerPeerSecret.ExposeSecret())
	otherResp, err := rawIngressClient.Deliver(otherCtx, &eventsingressv1.DeliverRequest{
		SpecVersion:     events.CloudEventsSpecVersion,
		EventId:         eventID.String(),
		Source:          "partner-core",
		EventType:       "partner.sync.completed.v1",
		Scope:           eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL,
		OccurredAt:      timestamppb.New(occurredAt),
		DataContentType: events.CloudEventsDataContentType,
		PayloadJson:     []byte(`{"ok":true}`),
	})
	if err != nil {
		t.Fatalf("distinct-source Deliver RPC failed: %v", err)
	}
	if otherResp.GetDeduplicated() {
		t.Fatal("expected distinct-source Deliver with same event_id to return Deduplicated=false")
	}

	// Confirm duplicate delivery did not double-execute subscribers or enqueue extra agent-core outbox jobs.
	subMu.Lock()
	afterDupTxLen := len(txEvents)
	afterDupEffectLen := len(effectEvents)
	subMu.Unlock()
	if afterDupTxLen != 1 || afterDupEffectLen != 1 {
		t.Fatalf("duplicate Deliver double-executed subscribers: tx=%d effect=%d", afterDupTxLen, afterDupEffectLen)
	}
	var agentOutboxJobs int
	if qErr := adminROPool.RawPool().QueryRow(ctx, `
		SELECT count(*)
		  FROM public.river_job
		 WHERE kind = $1
		   AND args->>'source' = 'agent-core'
		   AND args->>'event_id' = $2`,
		events.OutboxEventJobKind,
		eventID.String(),
	).Scan(&agentOutboxJobs); qErr != nil {
		t.Fatalf("query agent-core outbox job count: %v", qErr)
	}
	if agentOutboxJobs != 1 {
		t.Fatalf("expected 1 agent-core outbox job after duplicate Deliver, got %d", agentOutboxJobs)
	}
	if hits := outboundLoopHits.Load(); hits != 0 {
		t.Fatalf("expected 0 outbound re-relay loop hits after duplicate Deliver, got %d", hits)
	}

	// (4) Untrimmed source/event_type whitespace bypass attempts fail closed with PermissionDenied and 0 river_job rows.
	var jobsBeforeWhitespace int
	if qErr := adminROPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.river_job`).Scan(&jobsBeforeWhitespace); qErr != nil {
		t.Fatalf("query river_job count before whitespace checks: %v", qErr)
	}
	for _, ws := range []struct {
		source    string
		eventType string
	}{
		{source: "agent-core", eventType: " agentcore.run.completed.v1"},
		{source: "agent-core", eventType: "agentcore.run.completed.v1 "},
		{source: " agent-core ", eventType: "agentcore.run.completed.v1"},
	} {
		wsCtx, wsInfo := connect.NewClientContext(ctx)
		wsInfo.RequestHeader().Set(events.HeaderEventPeer, "agent-core")
		wsInfo.RequestHeader().Set(events.HeaderEventPeerAuth, agentPeerSecret.ExposeSecret())
		_, wsErr := rawIngressClient.Deliver(wsCtx, &eventsingressv1.DeliverRequest{
			SpecVersion:     events.CloudEventsSpecVersion,
			EventId:         uuid.NewV7().String(),
			Source:          ws.source,
			EventType:       ws.eventType,
			Scope:           eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL,
			DataContentType: events.CloudEventsDataContentType,
			PayloadJson:     []byte(`{"ok":true}`),
		})
		if connect.CodeOf(wsErr) != connect.CodePermissionDenied {
			t.Fatalf("whitespace Deliver(%q, %q) code = %v (err=%v), want PermissionDenied", ws.source, ws.eventType, connect.CodeOf(wsErr), wsErr)
		}
	}
	var jobsAfterWhitespace int
	if qErr := adminROPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM public.river_job`).Scan(&jobsAfterWhitespace); qErr != nil {
		t.Fatalf("query river_job count after whitespace checks: %v", qErr)
	}
	if jobsAfterWhitespace != jobsBeforeWhitespace {
		t.Fatalf("whitespace Deliver enqueued %d river_job rows, want 0", jobsAfterWhitespace-jobsBeforeWhitespace)
	}

	// (5a) Exact 4096-byte compact JSON payload through :19090 Deliver -> PG18 river_job (jsonb expands to 4097 B)
	//      -> RelayWorker -> DeliverWorker -> sys_event_inbox must succeed with 0 cancelled jobs.
	exactEventID := uuid.NewV7()
	exactPayload := []byte(`{"p":"` + strings.Repeat("a", events.MaxPayloadBytes-8) + `"}`)
	if len(exactPayload) != events.MaxPayloadBytes {
		t.Fatalf("exactPayload len = %d, want %d", len(exactPayload), events.MaxPayloadBytes)
	}
	exactCtx, exactInfo := connect.NewClientContext(ctx)
	exactInfo.RequestHeader().Set(events.HeaderEventPeer, "agent-core")
	exactInfo.RequestHeader().Set(events.HeaderEventPeerAuth, agentPeerSecret.ExposeSecret())
	exactResp, err := rawIngressClient.Deliver(exactCtx, &eventsingressv1.DeliverRequest{
		SpecVersion:     events.CloudEventsSpecVersion,
		EventId:         exactEventID.String(),
		Source:          "agent-core",
		EventType:       "agentcore.boundary.4096.v1",
		Scope:           eventsingressv1.EventScope_EVENT_SCOPE_TENANT,
		TenantId:        tenantID.String(),
		Subject:         "boundary_4096",
		OccurredAt:      timestamppb.New(occurredAt),
		DataContentType: events.CloudEventsDataContentType,
		PayloadJson:     exactPayload,
	})
	if err != nil {
		t.Fatalf("exact 4096-byte Deliver RPC failed: %v", err)
	}
	if exactResp.GetDeduplicated() {
		t.Fatal("expected exact 4096-byte Deliver RPC to return Deduplicated=false")
	}

	harness.Eventually(t, "exact 4096-byte ingress event delivery through PG18 jsonb", func() bool {
		var relayDone, deliverDone, failedJobs, inboxRows int
		if qErr := adminROPool.RawPool().QueryRow(ctx, `
			SELECT
			  count(*) FILTER (WHERE kind = $1 AND state = 'completed' AND args->>'event_id' = $3),
			  count(*) FILTER (WHERE kind = $2 AND state = 'completed' AND args->>'event_id' = $3),
			  count(*) FILTER (WHERE state IN ('cancelled', 'discarded') AND args->>'event_id' = $3),
			  (SELECT count(*) FROM public.sys_event_inbox WHERE event_id = $4)
			FROM public.river_job`,
			events.OutboxEventJobKind,
			events.DeliverEventJobKind,
			exactEventID.String(),
			exactEventID,
		).Scan(&relayDone, &deliverDone, &failedJobs, &inboxRows); qErr != nil {
			t.Fatalf("query exact 4096-byte delivery progress: %v", qErr)
		}
		if failedJobs != 0 {
			t.Fatalf("exact 4096-byte event had %d cancelled/discarded river jobs, want 0", failedJobs)
		}
		return relayDone == 1 && deliverDone == 2 && inboxRows == 2
	})

	var exactJSONBTextLen int
	if qErr := adminROPool.RawPool().QueryRow(ctx, `
		SELECT octet_length((args->'payload')::text)
		  FROM public.river_job
		 WHERE kind = $1
		   AND args->>'event_id' = $2`,
		events.OutboxEventJobKind,
		exactEventID.String(),
	).Scan(&exactJSONBTextLen); qErr != nil {
		t.Fatalf("query exact 4096-byte jsonb payload length: %v", qErr)
	}
	if exactJSONBTextLen <= events.MaxPayloadBytes {
		t.Fatalf("expected PG18 jsonb to expand exact 4096-byte payload past %d bytes, got %d", events.MaxPayloadBytes, exactJSONBTextLen)
	}
	subMu.Lock()
	gotBoundaryTx := append([]events.StoredEvent(nil), boundaryTxEvents...)
	gotBoundaryEffect := append([]events.StoredEvent(nil), boundaryEffectEvents...)
	subMu.Unlock()
	if len(gotBoundaryTx) != 1 || len(gotBoundaryEffect) != 1 {
		t.Fatalf("expected exact 4096-byte subscribers to run once each, got tx=%d effect=%d", len(gotBoundaryTx), len(gotBoundaryEffect))
	}
	if string(gotBoundaryTx[0].Payload) != string(exactPayload) || string(gotBoundaryEffect[0].Payload) != string(exactPayload) {
		t.Fatalf("exact 4096-byte delivered payloads mismatch: txLen=%d effectLen=%d want=%d", len(gotBoundaryTx[0].Payload), len(gotBoundaryEffect[0].Payload), len(exactPayload))
	}
	if hits := outboundLoopHits.Load(); hits != 0 {
		t.Fatalf("expected 0 outbound re-relay loop hits after exact 4096-byte Deliver, got %d", hits)
	}

	// (5b) Multi-key compact JSON payload (~3901 B compact, > 4200 B after PG18 jsonb canonicalization)
	//      through PublishTx -> PG18 river_job (jsonb) -> RelayWorker -> subscriber sys_event_inbox must succeed.
	multiKeyData := make(map[string]string, 195)
	for i := range 195 {
		multiKeyData[fmt.Sprintf("k%03d", i)] = "0123456789"
	}
	multiKeyCompactBytes, err := json.Marshal(multiKeyData)
	if err != nil {
		t.Fatalf("json.Marshal(multiKeyData): %v", err)
	}
	if len(multiKeyCompactBytes) > events.MaxPayloadBytes {
		t.Fatalf("multiKeyCompactBytes len = %d, want <= %d", len(multiKeyCompactBytes), events.MaxPayloadBytes)
	}

	multiKeyEventID := uuid.NewV7()
	if txErr := appPool.WithinTenantTx(ctx, tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		return apiAsm.Publisher.PublishTx(txCtx, tx, events.Envelope{
			ID:       multiKeyEventID,
			Source:   "domains/widgets",
			Type:     "widgets.multikey.v1",
			Scope:    events.ScopeTenant,
			TenantID: tenantID,
			Subject:  "multikey_boundary",
			Data:     multiKeyData,
		})
	}); txErr != nil {
		t.Fatalf("PublishTx(multi-key boundary) failed: %v", txErr)
	}

	harness.Eventually(t, "multi-key PublishTx event delivery through PG18 jsonb", func() bool {
		var relayDone, failedJobs, inboxRows int
		if qErr := adminROPool.RawPool().QueryRow(ctx, `
			SELECT
			  count(*) FILTER (WHERE kind = $1 AND state = 'completed' AND args->>'event_id' = $2),
			  count(*) FILTER (WHERE state IN ('cancelled', 'discarded') AND args->>'event_id' = $2),
			  (SELECT count(*) FROM public.sys_event_inbox WHERE event_id = $3)
			FROM public.river_job`,
			events.OutboxEventJobKind,
			multiKeyEventID.String(),
			multiKeyEventID,
		).Scan(&relayDone, &failedJobs, &inboxRows); qErr != nil {
			t.Fatalf("query multi-key delivery progress: %v", qErr)
		}
		if failedJobs != 0 {
			t.Fatalf("multi-key PublishTx event had %d cancelled/discarded river jobs, want 0", failedJobs)
		}
		return relayDone == 1 && inboxRows == 1
	})

	var multiKeyJSONBTextLen int
	if qErr := adminROPool.RawPool().QueryRow(ctx, `
		SELECT octet_length((args->'payload')::text)
		  FROM public.river_job
		 WHERE kind = $1
		   AND args->>'event_id' = $2`,
		events.OutboxEventJobKind,
		multiKeyEventID.String(),
	).Scan(&multiKeyJSONBTextLen); qErr != nil {
		t.Fatalf("query multi-key jsonb payload length: %v", qErr)
	}
	if multiKeyJSONBTextLen <= events.MaxPayloadBytes {
		t.Fatalf("expected PG18 jsonb to expand multi-key payload past %d bytes, got %d", events.MaxPayloadBytes, multiKeyJSONBTextLen)
	}
	subMu.Lock()
	gotMultiKey := append([]events.StoredEvent(nil), multiKeyEvents...)
	subMu.Unlock()
	if len(gotMultiKey) != 1 {
		t.Fatalf("expected multi-key subscriber to run once, got %d", len(gotMultiKey))
	}
	if len(gotMultiKey[0].Payload) > events.MaxPayloadBytes {
		t.Fatalf("multi-key delivered payload len = %d, want <= %d", len(gotMultiKey[0].Payload), events.MaxPayloadBytes)
	}
	var decodedMultiKey map[string]string
	if unmarshalErr := json.Unmarshal(gotMultiKey[0].Payload, &decodedMultiKey); unmarshalErr != nil {
		t.Fatalf("json.Unmarshal(delivered multi-key payload): %v", unmarshalErr)
	}
	if len(decodedMultiKey) != len(multiKeyData) || decodedMultiKey["k000"] != "0123456789" || decodedMultiKey["k194"] != "0123456789" {
		t.Fatalf("decoded multi-key payload mismatch: len=%d k000=%q k194=%q", len(decodedMultiKey), decodedMultiKey["k000"], decodedMultiKey["k194"])
	}
}
