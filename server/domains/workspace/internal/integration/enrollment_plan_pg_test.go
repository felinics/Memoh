package integration_test

import (
	"context"
	"strings"
	"testing"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/v2/cli/clientdist"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

// Capture the SQL and bind parameters actually issued during enrollment.
type enrollmentTrace map[string]*sourceTrace

func (tr enrollmentTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if header, ok := strings.CutPrefix(query.SQL, "-- name: "); ok {
		name, _, _ := strings.Cut(header, " ")
		if q := tr[name]; q != nil {
			q.capture(query.SQL, query.Args)
		}
	}
	return ctx
}

func (enrollmentTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestEnrollmentQueriesUseTenantIndexes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	tenant, other := uuid.NewV7(), uuid.NewV7()
	admin := f.db.OpenSuperuser(t)
	_, err := admin.Exec(ctx, `WITH workspaces AS (
		INSERT INTO public.ws_workspaces (id, tenant_id, name, owner_scope)
		VALUES (uuidv7(), $1, 'target', 'tenant'), (uuidv7(), $2, 'other', 'tenant') RETURNING id, tenant_id
	)
	INSERT INTO public.ws_workspace_enrollments
		(id, tenant_id, token_sha256, token_prefix, environment, created_by_actor_id, expires_at, redeemed_at, workspace_id)
	SELECT uuidv7(), w.tenant_id, sha256(int4send(n)), 'mc_enr_test_ABCDEF', 'test', uuidv7(),
		now() - interval '26 hours', CASE WHEN n%2 = 0 THEN now() - interval '26 hours' END,
		CASE WHEN n%2 = 0 THEN w.id END
	FROM generate_series(1,100000) n JOIN workspaces w ON w.tenant_id = CASE WHEN n <= 800 THEN $1::uuid ELSE $2::uuid END`, tenant, other)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = admin.Exec(ctx, `VACUUM ANALYZE public.ws_workspace_enrollments`); err != nil {
		t.Fatal(err)
	}
	indexes := map[string][]string{
		"CountActiveEnrollments":  {"idx_ws_workspace_enrollments_pending"},
		"LockEnrollmentForRedeem": {"ws_workspace_enrollments_pkey"},
		"FindEnrollmentByDigest":  {"uq_ws_workspace_enrollments_token"},
		"PruneExpiredEnrollments": {"idx_ws_workspace_enrollments_pending", "idx_ws_workspace_enrollments_redeemed"},
	}
	trace := make(enrollmentTrace)
	for name := range indexes {
		trace[name] = &sourceTrace{}
	}
	cfg := f.pools.App.RawPool().Config()
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	role := db.NewPool(pool)
	if err = role.RegisterExtraResetGUCs("app.workspace_enrollment_sha256"); err != nil {
		t.Fatal(err)
	}
	svc := pairing.New(pairing.Dependencies{
		Base:    shared.New(shared.Deps{Members: f.tenants, TenantTx: role, Store: f.store}),
		Tenants: f.tenants, Environment: iampub.EnvTest, Limiter: redis.NewMemoryRateLimiter(),
		GlobalRead: role, PublicBaseURL: "https://example.org",
		ReleaseResolver: func(context.Context) (clientdist.InstallTarget, error) {
			return clientdist.InstallTarget{
				BaseURL:          "https://releases.example.test/cli",
				Version:          "2.3.4",
				POSIXScriptSHA:   strings.Repeat("a", 64),
				WindowsScriptSHA: strings.Repeat("b", 64),
			}, nil
		},
	})
	owner := authctxtest.WithCustomer(ctx, f.memberID, tenant, public.PermUse)
	issued, err := svc.CreateConnectToken(owner, tenant, "box", "", "", domain.OwnerScopeUser)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.RedeemWorkspaceEnrollment(ctx, issued.Token, "", domain.OwnerScopeUser, uuid.NewV7()); err != nil {
		t.Fatal(err)
	}
	for name, want := range indexes {
		plan := trace[name].sourcePlan(t, role, tenant, name)
		for _, index := range want {
			if !strings.Contains(plan, index) || strings.Contains(plan, "Seq Scan") {
				t.Fatalf("%s expected %s without a sequential scan:\n%s", name, index, plan)
			}
		}
	}
}
