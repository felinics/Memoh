package e2e_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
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

	iamauthzv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/e2e/harness"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

type bootstrappedTeam struct {
	User          iampub.User
	Team          iampub.Team
	SessionCookie string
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
	assertPureOSSDatabaseHasZeroCloudTables(t, mainMig.DSN)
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
	ext := bootstrap.Extension{
		RegisterEventSubscribers: func(reg *events.SubscriberRegistry) {
			reg.Register(events.Subscriber{
				Name:       "test.oss_audit_capture",
				EventTypes: []string{iampub.EventTeamAuditRecordedV1},
				HandleTx: func(_ context.Context, _ db.Tx, evt events.StoredEvent) error {
					mu.Lock()
					deliveredEvents = append(deliveredEvents, evt)
					mu.Unlock()
					return nil
				},
			})
		},
	}
	ext.IAM.Mailer = harness.NewMemoryMailer()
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

	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		asm.PublicRouter,
		cfg.Edge,
		bootstrap.NewPublicAuthenticator(cfg, asm.IAM.CredentialResolver()),
		nil,
	))
	pubSrv.Start()

	pubIAMClient := harness.NewPublicClients(pubSrv.Client(), pubSrv.URL)

	// Provision Team A & Team B end-to-end over real HTTP + EdgeMiddleware + ConnectRPC CreateTeam!
	teamARes := provisionTeamViaConnectRPC(t, pool, pubSrv.URL, pubIAMClient, "alice@alpha.example.com", "Alice Alpha", "team-alpha", "Alpha Team")

	// Duplicate slug must return Connect CodeAlreadyExists + structured ErrorDetail iam.team_slug_taken!
	dupUser := insertTestUser(t, pool, "other@alpha.example.com", "Other User")
	dupCookie := harness.IssueCustomerSessionCookie(t, pool, dupUser.ID, iampub.LocalSessionCookieName)
	_, dupErr := pubIAMClient.CreateTeam(customerContext(ctx, dupCookie, pubSrv.URL, ""), &iamv1.CreateTeamRequest{
		Slug:        "team-alpha",
		DisplayName: "Duplicate Team",
	})
	harness.AssertCode(t, dupErr, connect.CodeAlreadyExists, iampub.CodeTeamSlugTaken)

	teamBRes := provisionTeamViaConnectRPC(t, pool, pubSrv.URL, pubIAMClient, "bob@bravo.example.com", "Bob Bravo", "team-bravo", "Bravo Team")

	assertWorkerNoInheritAndWithinSystemRead(t, cfg.IAM, pool, workerPool)

	// CreateTeam publishes iam.team.created.v1, which has 0 OSS subscribers: PublishTx performs zero DB writes and enqueues 0 river_job rows.
	var zeroSubJobs int
	if err := pool.RawPool().QueryRow(ctx, `SELECT count(*) FROM river_job WHERE kind LIKE 'kernel.domain_event%'`).Scan(&zeroSubJobs); err != nil {
		t.Fatalf("query river_job after 0-subscriber CreateTeam: %v", err)
	}
	if zeroSubJobs != 0 {
		t.Fatalf("expected 0 River domain event jobs for 0-subscriber CreateTeam, got %d", zeroSubJobs)
	}

	// Emit real iam.team.audit.v1 domain events for both teams via IAM writes and drain direct DeliverEventJobArgs on workerPool (role_worker).
	keyCtxA, keyInfoA := connect.NewClientContext(ctx)
	keyRespA, keyErr := pubIAMClient.CreateTeamAPIKey(customerContext(keyCtxA, teamARes.SessionCookie, pubSrv.URL, teamARes.Team.ID.String()), &iamv1.CreateTeamAPIKeyRequest{
		Name: "alpha-audit-seed", Scopes: []string{string(iampub.PermTeamRead)},
	})
	if keyErr != nil {
		t.Fatalf("CreateTeamAPIKey(Team A) failed: %v", keyErr)
	}
	auditTraceIDA := strings.TrimSpace(keyInfoA.ResponseHeader().Get("X-Trace-Id"))
	keyCtxB, keyInfoB := connect.NewClientContext(ctx)
	keyRespB, keyErr := pubIAMClient.CreateTeamAPIKey(customerContext(keyCtxB, teamBRes.SessionCookie, pubSrv.URL, teamBRes.Team.ID.String()), &iamv1.CreateTeamAPIKeyRequest{
		Name: "bravo-audit-seed", Scopes: []string{string(iampub.PermTeamRead)},
	})
	if keyErr != nil {
		t.Fatalf("CreateTeamAPIKey(Team B) failed: %v", keyErr)
	}
	auditTraceIDB := strings.TrimSpace(keyInfoB.ResponseHeader().Get("X-Trace-Id"))

	assertRiverDomainEventsDrainCleanly(t, workerPool, asm.Workers)

	mu.Lock()
	gotDelivered := len(deliveredEvents)
	mu.Unlock()
	if gotDelivered < 2 {
		t.Fatalf("expected >=2 delivered iam.team.audit.v1 events from CreateTeamAPIKey, got %d", gotDelivered)
	}

	// Verify global domain event transactional outbox enqueueing, idempotent HandleGlobalTx delivery via sys_event_inbox,
	// 0-subscriber zero-write behavior, and fail-closed tenant table RLS for bare role_app_tenant.
	assertGlobalEventPublishDeliveryAndTenantRLSIsolation(t, pool, enqueuer, asm.Publisher)

	assertForceRLSCrossTeamIsolation(t, pubSrv.URL, pubIAMClient, pool, teamARes, teamBRes)

	assertAdminROCrossTeamReadAndWriteDenial(t, adminROPool)

	assertHostAdminLifelineAndInternalAccess(
		t, cfg, asm, pool, adminROPool, adminRWPool, pubSrv,
		pubIAMClient,
		teamARes, teamBRes, keyRespA.GetRawKey(), keyRespB.GetRawKey(),
	)

	assertEndToEndOTelSpansAndRiverLinks(t, adminROPool, prov, auditTraceIDA, auditTraceIDB)

	// Reapply migrations against existing data to confirm full idempotency.
	if err := bootstrap.RunMigrations(ctx, mainMig); err != nil {
		t.Fatalf("second RunMigrations failed (not idempotent): %v", err)
	}
}

func customerContext(ctx context.Context, sessionCookie, origin, teamID string) context.Context {
	info, ok := connect.CallInfoForClientContext(ctx)
	if !ok {
		ctx, info = connect.NewClientContext(ctx)
	}
	info.RequestHeader().Set("Cookie", sessionCookie)
	info.RequestHeader().Set("Origin", origin)
	return harness.TeamContext(ctx, teamID)
}

func insertTestUser(t *testing.T, pool *db.Pool, email, displayName string) iampub.User {
	t.Helper()
	ctx := t.Context()
	uid := iampub.NewUserID()
	now := time.Now().UTC().Truncate(time.Microsecond)
	normalized := strings.ToLower(strings.TrimSpace(email))
	if _, err := pool.RawPool().Exec(
		ctx,
		`INSERT INTO iam_users (id, email, email_normalized, display_name, status, locale, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, 'ACTIVE', 'en-US', $5, $5)`,
		uid.UUID(), email, normalized, displayName, now,
	); err != nil {
		t.Fatalf("insert test iam_users(%s): %v", email, err)
	}
	return iampub.User{
		ID:              uid,
		Email:           email,
		EmailNormalized: normalized,
		DisplayName:     displayName,
		Status:          iampub.UserActive,
		Locale:          "en-US",
		CreatedAt:       now,
	}
}

func provisionTeamViaConnectRPC(
	t *testing.T,
	pool *db.Pool,
	pubURL string,
	client harness.PublicClients,
	email, userDisplayName, teamSlug, teamDisplayName string,
) bootstrappedTeam {
	t.Helper()

	user := insertTestUser(t, pool, email, userDisplayName)
	cookieName := iampub.LocalSessionCookieName
	if strings.HasPrefix(pubURL, "https://") {
		cookieName = iampub.HostSessionCookieName
	}
	sessionCookie := harness.IssueCustomerSessionCookie(t, pool, user.ID, cookieName)
	resp, err := client.CreateTeam(customerContext(t.Context(), sessionCookie, pubURL, ""), &iamv1.CreateTeamRequest{
		Slug:        teamSlug,
		DisplayName: teamDisplayName,
	})
	if err != nil {
		t.Fatalf("ConnectRPC CreateTeam(%s) failed: %v", teamSlug, err)
	}

	teamMsg := resp.GetMembership().GetTeam()
	teamID, err := iampub.ParseTeamID(teamMsg.GetId())
	if err != nil {
		t.Fatalf("ParseTeamID(%q): %v", teamMsg.GetId(), err)
	}

	return bootstrappedTeam{
		User:          user,
		SessionCookie: sessionCookie,
		Team: iampub.Team{
			ID:          teamID,
			Slug:        teamMsg.GetSlug(),
			DisplayName: teamMsg.GetDisplayName(),
			CreatedBy:   user.ID,
			CreatedAt:   teamMsg.GetCreatedAt().AsTime(),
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
	if err := workerPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM iam_teams`).Scan(&bareCount); err != nil {
		t.Fatalf("bare role_worker count on iam_teams: %v", err)
	}
	if bareCount != 0 {
		t.Fatalf("expected 0 bare rows on iam_teams for role_worker (WITH INHERIT FALSE), got %d", bareCount)
	}

	// role_app_tenant must NOT be permitted to escalate via WithinSystemRead.
	if err := tenantPool.WithinSystemRead(ctx, func(context.Context, db.GlobalReader) error { return nil }); err == nil {
		t.Fatal("role_app_tenant must be denied SET LOCAL ROLE role_system_ro in WithinSystemRead")
	}

	// role_worker WithinSystemRead activates role_system_ro and reads across both teams cleanly.
	var teams []iampub.Team
	if err := workerPool.WithinSystemRead(ctx, func(txCtx context.Context, r db.GlobalReader) error {
		mod := iam.New(iamCfg, iam.Dependencies{GlobalReader: r})
		var searchErr error
		teams, searchErr = mod.SearchTeamsAdmin(txCtx, "team-", 10)
		return searchErr
	}); err != nil {
		t.Fatalf("role_worker WithinSystemRead failed: %v", err)
	}
	if len(teams) < 2 {
		t.Fatalf("expected >=2 teams visible inside role_worker WithinSystemRead, got %d", len(teams))
	}
}

func assertPureOSSDatabaseHasZeroCloudTables(t *testing.T, migratorDSN config.Secret) {
	t.Helper()
	ctx := t.Context()

	conn, err := pgx.Connect(ctx, migratorDSN.ExposeSecret())
	if err != nil {
		t.Fatalf("connect migrator: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()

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

func assertForceRLSCrossTeamIsolation(
	t *testing.T,
	pubURL string,
	pubIAMClient harness.PublicClients,
	tenantPool *db.Pool,
	teamA bootstrappedTeam,
	teamB bootstrappedTeam,
) {
	t.Helper()
	ctx := t.Context()

	teamAUUID := teamA.Team.ID.UUID()
	teamBUUID := teamB.Team.ID.UUID()

	// Verify WithinTeamRead enforces non-nil TeamID and rejects nested transactions.
	if err := tenantPool.WithinTeamRead(ctx, uuid.Nil(), func(context.Context, db.Reader) error { return nil }); !errors.Is(err, db.ErrInvalidTeamID) {
		t.Fatalf("expected ErrInvalidTeamID, got %v", err)
	}
	err := tenantPool.WithinTeamRead(ctx, teamAUUID, func(innerCtx context.Context, _ db.Reader) error {
		return tenantPool.WithinTeamRead(innerCtx, teamBUUID, func(context.Context, db.Reader) error {
			return nil
		})
	})
	if !errors.Is(err, db.ErrNestedTx) {
		t.Fatalf("expected ErrNestedTx on nested WithinTeamRead, got %v", err)
	}

	// Verify unscoped queries as role_app_tenant return 0 rows (fail-closed FORCE RLS when app.team_id is unset).
	for _, check := range []struct{ table, sql string }{
		{"iam_teams", "SELECT count(*) FROM iam_teams"},
		{"iam_team_members", "SELECT count(*) FROM iam_team_members"},
	} {
		var count int
		if qErr := tenantPool.RawPool().QueryRow(ctx, check.sql).Scan(&count); qErr != nil {
			t.Fatalf("unscoped count on %s failed: %v", check.table, qErr)
		}
		if count != 0 {
			t.Fatalf("expected 0 visible rows on %s without app.team_id set, got %d", check.table, count)
		}
	}

	// Verify Team A RLS scope sees ONLY Team A rows across iam_teams and iam_team_members.
	assertSingleTeamVisibleInRLSScope(t, tenantPool, teamAUUID, teamBUUID)
	assertSingleTeamVisibleInRLSScope(t, tenantPool, teamBUUID, teamAUUID)

	// Verify full HTTP + EdgeMiddleware + ConnectRPC + WithinTeamRead isolation for Customer A vs Customer B!
	teamRespA, err := pubIAMClient.GetCurrentTeam(customerContext(ctx, teamA.SessionCookie, pubURL, teamA.Team.ID.String()), &iamv1.GetCurrentTeamRequest{})
	if err != nil || teamRespA.GetTeam().GetId() != teamA.Team.ID.String() || teamRespA.GetTeam().GetSlug() != "team-alpha" {
		t.Fatalf("GetCurrentTeam(Team A) unexpected result: %+v, err=%v", teamRespA, err)
	}

	teamRespB, err := pubIAMClient.GetCurrentTeam(customerContext(ctx, teamB.SessionCookie, pubURL, teamB.Team.ID.String()), &iamv1.GetCurrentTeamRequest{})
	if err != nil || teamRespB.GetTeam().GetId() != teamB.Team.ID.String() || teamRespB.GetTeam().GetSlug() != "team-bravo" {
		t.Fatalf("GetCurrentTeam(Team B) unexpected result: %+v, err=%v", teamRespB, err)
	}

	// Verify Team A invitation write + cross-team isolation over ConnectRPC.
	invResp, err := pubIAMClient.CreateTeamInvitation(customerContext(ctx, teamA.SessionCookie, pubURL, teamA.Team.ID.String()), &iamv1.CreateTeamInvitationRequest{
		Email: teamB.User.Email,
		Role:  string(iampub.RoleMember),
	})
	if err != nil || invResp.GetInvitation().GetTeamId() != teamA.Team.ID.String() {
		t.Fatalf("ConnectRPC CreateTeamInvitation failed: resp=%+v err=%v", invResp, err)
	}
	listBInv, err := pubIAMClient.ListTeamInvitations(customerContext(ctx, teamB.SessionCookie, pubURL, teamB.Team.ID.String()), &iamv1.ListTeamInvitationsRequest{})
	if err != nil || len(listBInv.GetItems()) != 0 {
		t.Fatalf("Team B unexpectedly saw Team A invitations: resp=%+v err=%v", listBInv, err)
	}
}

func assertSingleTeamVisibleInRLSScope(
	t *testing.T,
	tenantPool *db.Pool,
	activeTeam uuid.UUID,
	otherTeam uuid.UUID,
) {
	t.Helper()
	ctx := t.Context()

	roTx, err := tenantPool.RawPool().BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatalf("begin read-only tx: %v", err)
	}
	defer func() { _ = roTx.Rollback(ctx) }()

	if _, err := roTx.Exec(ctx, "SELECT set_config('app.team_id', $1, true)", activeTeam.String()); err != nil {
		t.Fatalf("set_config app.team_id: %v", err)
	}

	queries := []struct {
		name string
		sql  string
	}{
		{name: "iam_teams", sql: "SELECT id FROM iam_teams"},
		{name: "iam_team_members", sql: "SELECT team_id FROM iam_team_members"},
	}

	for _, q := range queries {
		rows, qErr := roTx.Query(ctx, q.sql)
		if qErr != nil {
			t.Fatalf("query %s under team %s: %v", q.name, activeTeam, qErr)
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
			t.Fatalf("expected >=1 row in %s for active team %s, got 0", q.name, activeTeam)
		}
		for _, gotID := range ids {
			if gotID == otherTeam {
				t.Fatalf("CROSS-TEAM RLS BREACH in %s: active team %s saw row belonging to %s", q.name, activeTeam, otherTeam)
			}
			if gotID != activeTeam {
				t.Fatalf("unexpected team ID %s in %s when active team is %s", gotID, q.name, activeTeam)
			}
		}
	}
}

func assertAdminROCrossTeamReadAndWriteDenial(
	t *testing.T,
	adminROPool *db.Pool,
) {
	t.Helper()
	ctx := t.Context()

	// role_admin_ro sees both User A and User B as well as both Team A and Team B under FORCE RLS.
	var userCount, teamCount int
	if err := adminROPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM iam_users`).Scan(&userCount); err != nil {
		t.Fatalf("role_admin_ro count iam_users: %v", err)
	}
	if userCount < 2 {
		t.Fatalf("expected at least 2 users visible to role_admin_ro, got %d", userCount)
	}
	if err := adminROPool.RawPool().QueryRow(ctx, `SELECT count(*) FROM iam_teams`).Scan(&teamCount); err != nil {
		t.Fatalf("role_admin_ro count iam_teams: %v", err)
	}
	if teamCount < 2 {
		t.Fatalf("expected at least 2 teams visible to role_admin_ro, got %d", teamCount)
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
	if err := workerClient.Start(ctx); err != nil {
		t.Fatalf("workerClient.Start: %v", err)
	}
	defer func() { _ = workerClient.Stop(ctx) }()

	harness.Eventually(t, "direct domain event deliver drain", func() bool {
		var fanoutTotal, deliverDone, deliverPending int
		qErr := workerPool.RawPool().QueryRow(
			ctx,
			`SELECT
			   count(*) FILTER (WHERE kind = 'kernel.domain_event_fanout'),
			   count(*) FILTER (WHERE queue = $1 AND kind = $2 AND state = 'completed'),
			   count(*) FILTER (WHERE kind = $2 AND state NOT IN ('completed', 'discarded', 'cancelled'))
			 FROM river_job`,
			bootstrap.DomainEventsQueue,
			(events.DeliverEventJobArgs{}).Kind(),
		).Scan(&fanoutTotal, &deliverDone, &deliverPending)
		if qErr != nil {
			t.Fatalf("query river_job completion: %v", qErr)
		}
		if fanoutTotal != 0 {
			t.Fatalf("expected 0 obsolete kernel.domain_event_fanout jobs, got %d", fanoutTotal)
		}
		return deliverDone >= 2 && deliverPending == 0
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
		events.DeliverEventJobKind,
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
		t.Fatalf("expected >=2 river_job %s rows with args and metadata W3C traceparent populated, got %v", events.DeliverEventJobKind, traceParents)
	}
	if !sawArgsTraceA || !sawArgsTraceB || !sawMetaTraceA || !sawMetaTraceB {
		t.Fatalf("expected river_job args/metadata traceparent to contain CreateTeamAPIKey traces %q and %q (args=%v/%v meta=%v/%v)",
			traceIDA, traceIDB, sawArgsTraceA, sawArgsTraceB, sawMetaTraceA, sawMetaTraceB)
	}

	// Verify exported OTel spans include HTTP edge, ConnectRPC, DB WithinTeamTx, and linked River consumer spans.
	spans := prov.Spans()
	if len(spans) == 0 {
		t.Fatal("expected non-empty exported OpenTelemetry spans")
	}

	var (
		edgeSpanCnt     int
		dupConnectSpan  bool
		hasTeamTxSpan   bool
		linkedTraceIDs  = make(map[string]bool)
		consumerSpanCnt int
		fanoutSpanCnt   int
	)

	wantCreateTeamSpan := "POST " + iamv1connect.TeamServiceCreateTeamProcedure
	for _, sp := range spans {
		for _, attr := range sp.Attributes {
			if string(attr.Key) == "db.query.text" || string(attr.Key) == "db.statement" {
				t.Fatalf("privacy violation: exported span %q leaked raw SQL attribute %q", sp.Name, attr.Key)
			}
		}

		switch {
		case sp.Name == wantCreateTeamSpan:
			if sp.SpanKind == trace.SpanKindServer {
				edgeSpanCnt++
			}
		case !strings.HasPrefix(sp.Name, "POST ") && strings.Contains(sp.Name, ".TeamService/"):
			if sp.SpanKind == trace.SpanKindServer {
				dupConnectSpan = true
			}
		case sp.Name == "db.WithinTeamTx":
			hasTeamTxSpan = true
		case sp.Name == "river.work/kernel.domain_event_fanout":
			fanoutSpanCnt++
		case sp.Name == "river.work/kernel.domain_event_deliver":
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
		t.Errorf("expected >=2 otelhttp server spans %q, got %d", wantCreateTeamSpan, edgeSpanCnt)
	}
	if dupConnectSpan {
		t.Error("expected 0 duplicate otelconnect SpanKindServer spans on :18080")
	}
	if !hasTeamTxSpan {
		t.Error("expected kernel/db span 'db.WithinTeamTx'")
	}
	if fanoutSpanCnt != 0 {
		t.Errorf("expected 0 obsolete River consumer spans 'river.work/kernel.domain_event_fanout', got %d", fanoutSpanCnt)
	}
	if consumerSpanCnt < 2 {
		t.Errorf("expected >=2 River consumer spans 'river.work/kernel.domain_event_deliver', got %d", consumerSpanCnt)
	}
	if !linkedTraceIDs[traceIDA] || !linkedTraceIDs[traceIDB] {
		t.Errorf("expected River consumer spans to link back to CreateTeamAPIKey traces %q and %q, got linked traces %v", traceIDA, traceIDB, linkedTraceIDs)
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

	globalPub, ok := publisher.(events.GlobalPublisher)
	if !ok {
		t.Fatalf("expected asm.Publisher to implement events.GlobalPublisher, got %T", publisher)
	}

	// 1. Bare role_app_tenant connection outside WithinTeam* must see 0 tenant rows under fail-closed FORCE RLS.
	for _, check := range []struct{ table, sql string }{
		{"iam_teams", "SELECT count(*) FROM iam_teams"},
		{"iam_team_members", "SELECT count(*) FROM iam_team_members"},
	} {
		var bareCount int
		if err := pool.RawPool().QueryRow(ctx, check.sql).Scan(&bareCount); err != nil {
			t.Fatalf("bare %s query: %v", check.table, err)
		}
		if bareCount != 0 {
			t.Fatalf("bare role_app_tenant saw %d %s rows, want 0", bareCount, check.table)
		}
	}

	// 2. PublishGlobalTx with 0 matching subscribers writes 0 rows into public.river_job.
	unsubEventID := uuid.NewV7()
	if err := pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return globalPub.PublishGlobalTx(txCtx, tx, events.Envelope{
			ID:      unsubEventID,
			Source:  "domains/widgets",
			Type:    "widgets.global_unsubscribed.v1",
			Subject: "unsubscribed-1",
			Data:    map[string]string{"tier": "standard"},
		})
	}); err != nil {
		t.Fatalf("WithinGlobalTx 0-subscriber PublishGlobalTx failed: %v", err)
	}
	var unsubJobs int
	if err := pool.RawPool().QueryRow(
		ctx,
		`SELECT count(*) FROM public.river_job WHERE kind = $1 AND args->>'event_id' = $2`,
		events.DeliverEventJobKind,
		unsubEventID.String(),
	).Scan(&unsubJobs); err != nil {
		t.Fatalf("query river_job for 0-subscriber global event: %v", err)
	}
	if unsubJobs != 0 {
		t.Fatalf("expected 0 river_job rows for 0-subscriber PublishGlobalTx, got %d", unsubJobs)
	}

	// 3. PublishGlobalTx with a registered global subscriber atomically enqueues DeliverEventJobArgs into river_job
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
		HandleGlobalTx: func(_ context.Context, _ db.GlobalTx, evt events.StoredEvent) error {
			mu.Lock()
			handledCalls++
			handledEvents = append(handledEvents, evt)
			mu.Unlock()
			return nil
		},
	})
	subscribedPub := events.NewTxPublisher(enqueuer, globalReg)

	rolledBackID := uuid.NewV7()
	sentinelRollbackErr := errors.New("intentional global tx rollback")
	if err := pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		if pubErr := subscribedPub.PublishGlobalTx(txCtx, tx, events.Envelope{
			ID:      rolledBackID,
			Source:  "domains/widgets",
			Type:    globalEventType,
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
		events.DeliverEventJobKind,
		rolledBackID.String(),
	).Scan(&rolledBackJobs); err != nil {
		t.Fatalf("query river_job after rolled-back PublishGlobalTx: %v", err)
	}
	if rolledBackJobs != 0 {
		t.Fatalf("expected 0 river_job rows after rolled-back PublishGlobalTx, got %d", rolledBackJobs)
	}

	globalEventID := uuid.NewV7()
	if err := pool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		return subscribedPub.PublishGlobalTx(txCtx, tx, events.Envelope{
			ID:      globalEventID,
			Source:  "domains/widgets",
			Type:    globalEventType,
			Subject: "reconcile-1",
			Data:    map[string]string{"tier": "standard"},
		})
	}); err != nil {
		t.Fatalf("WithinGlobalTx subscribed PublishGlobalTx failed: %v", err)
	}

	var rawArgs []byte
	if err := pool.RawPool().QueryRow(
		ctx,
		`SELECT args FROM public.river_job WHERE kind = $1 AND args->>'event_id' = $2`,
		events.DeliverEventJobKind,
		globalEventID.String(),
	).Scan(&rawArgs); err != nil {
		t.Fatalf("load DeliverEventJobArgs from river_job: %v", err)
	}
	var deliverArgs events.DeliverEventJobArgs
	if err := json.Unmarshal(rawArgs, &deliverArgs); err != nil {
		t.Fatalf("unmarshal DeliverEventJobArgs: %v", err)
	}
	if deliverArgs.ConsumerName != globalConsumer ||
		deliverArgs.EventID != globalEventID ||
		deliverArgs.EventType != globalEventType ||
		deliverArgs.TeamID != uuid.Nil() ||
		deliverArgs.Subject != "reconcile-1" ||
		len(deliverArgs.Payload) == 0 {
		t.Fatalf("unexpected DeliverEventJobArgs persisted in river_job: %+v", deliverArgs)
	}

	// 4. DeliverSubscriberEvent executes HandleGlobalTx idempotently via public.sys_event_inbox.
	ranFirst, err := events.DeliverSubscriberEvent(ctx, pool, globalReg, deliverArgs)
	if err != nil || !ranFirst {
		t.Fatalf("first DeliverSubscriberEvent(HandleGlobalTx) = (%v, %v), want (true, nil)", ranFirst, err)
	}
	ranSecond, err := events.DeliverSubscriberEvent(ctx, pool, globalReg, deliverArgs)
	if err != nil || ranSecond {
		t.Fatalf("duplicate DeliverSubscriberEvent(HandleGlobalTx) = (%v, %v), want (false, nil)", ranSecond, err)
	}
	mu.Lock()
	gotCalls := handledCalls
	var gotEvt events.StoredEvent
	if len(handledEvents) > 0 {
		gotEvt = handledEvents[0]
	}
	mu.Unlock()
	if gotCalls != 1 || gotEvt.ID != globalEventID || gotEvt.Type != globalEventType || gotEvt.TeamID != uuid.Nil() || gotEvt.Subject != "reconcile-1" {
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
	_, _ = globalTx.Exec(ctx, "SELECT set_config('app.global_tx', 'on', true), set_config('app.team_id', '', true)")
	var visibleTeams int
	if qErr := globalTx.QueryRow(ctx, `SELECT count(*) FROM iam_teams`).Scan(&visibleTeams); qErr != nil {
		_ = globalTx.Rollback(ctx)
		t.Fatalf("query tenant iam_teams in global scope: %v", qErr)
	}
	_ = globalTx.Rollback(ctx)
	if visibleTeams != 0 {
		t.Fatalf("expected 0 iam_teams rows visible under app.global_tx='on', got %d", visibleTeams)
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
	teamA bootstrappedTeam,
	teamB bootstrappedTeam,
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
		TeamId:              teamA.Team.ID.String(),
		RequiredPermissions: []string{string(iampub.PermTeamRead)},
	})
	if err != nil || !resResp.GetValid() || !resResp.GetAllowed() || resResp.GetTeamId() != teamA.Team.ID.String() {
		t.Fatalf("AuthzService.ResolveAccess(Team A) failed: resp=%+v err=%v", resResp, err)
	}
	if !strings.Contains(internalLogBuf.String(), iamauthzv1connect.AuthzServiceResolveAccessProcedure) {
		t.Fatalf("expected WideEvent log on :19090 InternalEdgeMiddleware, got %q", internalLogBuf.String())
	}

	crossCtx, crossInfo := connect.NewClientContext(intCtx)
	crossInfo.RequestHeader().Set("X-Memoh-Internal-Token", cfg.InternalRPC.SharedSecret.ExposeSecret())
	crossResp, err := internalClient.ResolveAccess(crossCtx, &iamauthzv1.ResolveAccessRequest{
		BearerToken: rawKeyA,
		TeamId:      teamB.Team.ID.String(),
	})
	if err != nil || crossResp.GetAllowed() || crossResp.GetTeamId() != "" {
		t.Fatalf("expected confused-deputy denial for Key A on Team B, got %+v err=%v", crossResp, err)
	}

	hostAdmin := asm.IAM.HostAdminAdapter()
	now := time.Now().UTC()

	// Suspend Team B via HostAdminAdapter on role_admin_rw WithinGlobalTx.
	var suspendedTeam iampub.Team
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var sErr error
		suspendedTeam, _, sErr = hostAdmin.SuspendTeamTx(txCtx, tx, teamB.Team.ID, now)
		return sErr
	}); txErr != nil || suspendedTeam.Status != iampub.TeamActive || !suspendedTeam.IsSuspended() {
		t.Fatalf("HostAdminAdapter.SuspendTeamTx failed: team=%+v err=%v", suspendedTeam, txErr)
	}

	// Suspended Team B retains lifeline read (GetCurrentTeam) while data-plane ResolveAccess fails for key B.
	if lifelineResp, lifelineErr := pubIAMClient.GetCurrentTeam(customerContext(ctx, teamB.SessionCookie, pubSrv.URL, teamB.Team.ID.String()), &iamv1.GetCurrentTeamRequest{}); lifelineErr != nil || lifelineResp.GetTeam().GetStatus() != string(iampub.TeamActive) || !lifelineResp.GetTeam().GetSuspended() {
		t.Fatalf("expected GetCurrentTeam lifeline on suspended Team B, got resp=%+v err=%v", lifelineResp, lifelineErr)
	}
	suspKeyCtx, suspKeyInfo := connect.NewClientContext(intCtx)
	suspKeyInfo.RequestHeader().Set("X-Memoh-Internal-Token", cfg.InternalRPC.SharedSecret.ExposeSecret())
	suspKeyResp, err := internalClient.ResolveAccess(suspKeyCtx, &iamauthzv1.ResolveAccessRequest{BearerToken: rawKeyB, TeamId: teamB.Team.ID.String()})
	if err != nil || suspKeyResp.GetValid() || suspKeyResp.GetAllowed() {
		t.Fatalf("expected suspended team API key B to fail ResolveAccess, got %+v err=%v", suspKeyResp, err)
	}

	var unsuspendedTeam iampub.Team
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var uErr error
		unsuspendedTeam, uErr = hostAdmin.UnsuspendTeamTx(txCtx, tx, teamB.Team.ID, now)
		return uErr
	}); txErr != nil || unsuspendedTeam.Status != iampub.TeamActive || unsuspendedTeam.IsSuspended() {
		t.Fatalf("HostAdminAdapter.UnsuspendTeamTx failed: team=%+v err=%v", unsuspendedTeam, txErr)
	}

	// HostAdminAdapter user moderation: SuspendUserTx, UnsuspendUserTx, RevokeUserSessionsTx.
	var suspendedUser iampub.User
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		var sErr error
		suspendedUser, _, sErr = hostAdmin.SuspendUserTx(txCtx, tx, teamB.User.ID, now)
		return sErr
	}); txErr != nil || suspendedUser.Status != iampub.UserSuspended {
		t.Fatalf("HostAdminAdapter.SuspendUserTx failed: user=%+v err=%v", suspendedUser, txErr)
	}
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, uErr := hostAdmin.UnsuspendUserTx(txCtx, tx, teamB.User.ID, now)
		return uErr
	}); txErr != nil {
		t.Fatalf("HostAdminAdapter.UnsuspendUserTx failed: %v", txErr)
	}
	if txErr := adminRWPool.WithinGlobalTx(ctx, nil, func(txCtx context.Context, tx db.GlobalTx) error {
		_, rErr := hostAdmin.RevokeUserSessionsTx(txCtx, tx, teamB.User.ID, now)
		return rErr
	}); txErr != nil {
		t.Fatalf("HostAdminAdapter.RevokeUserSessionsTx failed: %v", txErr)
	}

	// Verify iam_auth_security_events immutability trigger!
	if _, insSecErr := pool.RawPool().Exec(
		ctx,
		`INSERT INTO iam_auth_security_events (id, actor_type, action, target_type, target_id, outcome)
		 VALUES ($1, 'customer', 'iam.session.login', 'user', $2, 'success')`,
		uuid.NewV7(), teamA.User.ID.String(),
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
