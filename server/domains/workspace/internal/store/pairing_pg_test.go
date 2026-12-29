package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

func newWorkspacePairingTestDB(t *testing.T) (*dbtest.TestDatabase, dbtest.RolePools) {
	t.Helper()
	dbtest.RequirePostgres(t)

	ctx := t.Context()
	testDB := wsStoreCluster.NewEmptyDatabase(t)

	migConnCfg, err := pgx.ParseConfig(testDB.Migrator)
	mustSucceed(t, err)
	sqlDB := stdlib.OpenDB(*migConnCfg)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	mustSucceed(t, err)
	for _, ver := range []int64{20261225204635, 20261228153800, 20261229090000, 20261229180000, 20261229180001, 20261229180002} {
		_, applyErr := provider.ApplyVersion(ctx, ver, true)
		mustSucceed(t, applyErr)
	}
	return testDB, testDB.OpenRolePools(t)
}

func testPairingDigest(label string) []byte {
	sum := sha256.Sum256([]byte(label))
	return sum[:]
}

func TestPairingLifecycleAndCrossTenantIsolation(t *testing.T) {
	t.Parallel()
	_, pools := newWorkspacePairingTestDB(t)
	ctx := t.Context()
	s := New()

	tenantA, tenantB := uuid.NewV7(), uuid.NewV7()
	wsA := public.NewWorkspaceID()
	now := time.Now().UTC().Truncate(time.Microsecond)

	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := s.InsertWorkspace(txCtx, tx, domain.Registration{
			OwnerScope: domain.OwnerScopeTenant,
			ID:         wsA, TenantID: tenantA, Name: "Paired Machine", CreatedAt: now,
		})
		return err
	}))

	id1, id2, id3 := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	proof1, code1 := testPairingDigest("proof-1"), testPairingDigest("code-1")
	proof2, code2 := testPairingDigest("proof-2"), testPairingDigest("code-2")
	proof3, code3 := testPairingDigest("proof-3"), testPairingDigest("code-3")
	tok1, tok2 := testPairingDigest("tok-1"), testPairingDigest("tok-2")

	var created Pairing
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		var err error
		created, err = s.CreatePairing(txCtx, tx, Pairing{
			ID: id1, TenantID: tenantA, ProofSHA256: proof1, CodeSHA256: code1, Environment: "live",
		})
		if err != nil {
			return err
		}
		if created.Status != PairingStatusPending || created.WorkspaceID != uuid.Nil() || len(created.TokenSHA256) != 0 || created.TokenPrefix != "" {
			t.Fatalf("unexpected created pairing: %+v", created)
		}
		dbNow, clockErr := s.q.GetPairingDBClock(txCtx, raw.UnwrapTx(tx))
		if clockErr != nil {
			return clockErr
		}
		ttl := created.ExpiresAt.Sub(dbNow)
		if ttl < 9*time.Minute || ttl > 10*time.Minute+5*time.Second {
			t.Fatalf("unexpected pairing TTL %v (expires_at=%v, db_now=%v)", ttl, created.ExpiresAt, dbNow)
		}
		return nil
	}))

	// Duplicate proof and code must conflict within the same tenant.
	dupProofErr := pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := s.CreatePairing(txCtx, tx, Pairing{
			ID: uuid.NewV7(), TenantID: tenantA, ProofSHA256: proof1, CodeSHA256: testPairingDigest("code-dup"), Environment: "live",
		})
		return err
	})
	_ = apperrtest.RequireCode(t, dupProofErr, public.CodeConflict)

	// Global uniqueness prevents cross-tenant collisions on proof_sha256 and code_sha256.
	for _, tc := range []struct {
		name  string
		proof []byte
		code  []byte
	}{
		{"duplicate proof across tenant", proof1, testPairingDigest("code-foreign")},
		{"duplicate code across tenant", testPairingDigest("proof-foreign"), code1},
	} {
		err := pools.App.WithinTenantTx(ctx, tenantB, nil, func(txCtx context.Context, tx db.Tx) error {
			_, createErr := s.CreatePairing(txCtx, tx, Pairing{
				ID: uuid.NewV7(), TenantID: tenantB, ProofSHA256: tc.proof, CodeSHA256: tc.code, Environment: "live",
			})
			return createErr
		})
		_ = apperrtest.RequireCode(t, err, public.CodeConflict)
	}

	// Tenant B cannot lock tenant A's pairing by ID or code.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantB, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := s.LockPairing(txCtx, tx, tenantA, id1)
		_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
		_, err = s.LockPairingByCode(txCtx, tx, tenantA, code1)
		_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
		return nil
	}))

	// Approving before token binding fails and rolls back; binding rejects bad prefix and double-bind.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		locked, err := s.LockPairingByCode(txCtx, tx, tenantA, code1)
		if err != nil {
			return err
		}
		if locked.ID != id1 || !bytes.Equal(locked.ProofSHA256, proof1) {
			t.Fatalf("LockPairingByCode returned unexpected row: %+v", locked)
		}
		_, approveErr := s.ResolvePairing(txCtx, tx, Pairing{
			ID: id1, TenantID: tenantA, Status: PairingStatusApproved, WorkspaceID: wsA.UUID(),
		})
		_ = apperrtest.RequireCode(t, approveErr, public.CodeConflict)
		return nil
	}))

	badPrefixErr := pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := s.BindPairing(txCtx, tx, Pairing{
			ID: id1, TenantID: tenantA, TokenSHA256: tok1, TokenPrefix: "mc_wk_test_ABCDEF",
		})
		return err
	})
	_ = apperrtest.RequireError(t, badPrefixErr, apperr.KindInvalidInput, public.CodeInvalidInput)

	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		bound, err := s.BindPairing(txCtx, tx, Pairing{
			ID: id1, TenantID: tenantA, TokenSHA256: tok1, TokenPrefix: "mc_wk_live_ABCDEF",
		})
		if err != nil {
			return err
		}
		if bound.TokenPrefix != "mc_wk_live_ABCDEF" || !bytes.Equal(bound.TokenSHA256, tok1) || bound.Status != PairingStatusPending {
			t.Fatalf("unexpected bound pairing: %+v", bound)
		}
		_, rebindErr := s.BindPairing(txCtx, tx, Pairing{
			ID: id1, TenantID: tenantA, TokenSHA256: tok2, TokenPrefix: "mc_wk_live_GHIJKL",
		})
		_ = apperrtest.RequireCode(t, rebindErr, public.CodeConflict)
		return nil
	}))

	// Reusing the same token digest on another pairing conflicts.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		if _, err := s.CreatePairing(txCtx, tx, Pairing{
			ID: id2, TenantID: tenantA, ProofSHA256: proof2, CodeSHA256: code2, Environment: "live",
		}); err != nil {
			return err
		}
		if _, err := s.CreatePairing(txCtx, tx, Pairing{
			ID: id3, TenantID: tenantA, ProofSHA256: proof3, CodeSHA256: code3, Environment: "live",
		}); err != nil {
			return err
		}
		return nil
	}))
	dupTokenErr := pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := s.BindPairing(txCtx, tx, Pairing{
			ID: id2, TenantID: tenantA, TokenSHA256: tok1, TokenPrefix: "mc_wk_live_ABCDEF",
		})
		return err
	})
	_ = apperrtest.RequireCode(t, dupTokenErr, public.CodeConflict)

	// Approving with a non-existent workspace fails with not found.
	missingWSErr := pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := s.ResolvePairing(txCtx, tx, Pairing{
			ID: id1, TenantID: tenantA, Status: PairingStatusApproved, WorkspaceID: uuid.NewV7(),
		})
		return err
	})
	_ = apperrtest.RequireCode(t, missingWSErr, public.CodeNotFound)

	// Approve id1, deny id2 (after binding), cancel id3 (unbound). Further transitions fail.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		approved, err := s.ResolvePairing(txCtx, tx, Pairing{
			ID: id1, TenantID: tenantA, Status: PairingStatusApproved, WorkspaceID: wsA.UUID(),
		})
		if err != nil {
			return err
		}
		if approved.Status != PairingStatusApproved || approved.WorkspaceID != wsA.UUID() {
			t.Fatalf("unexpected approved pairing: %+v", approved)
		}
		_, againErr := s.ResolvePairing(txCtx, tx, Pairing{
			ID: id1, TenantID: tenantA, Status: PairingStatusDenied,
		})
		_ = apperrtest.RequireCode(t, againErr, public.CodeConflict)

		if _, err = s.BindPairing(txCtx, tx, Pairing{
			ID: id2, TenantID: tenantA, TokenSHA256: tok2, TokenPrefix: "mc_wk_live_GHIJKL",
		}); err != nil {
			return err
		}
		denied, err := s.ResolvePairing(txCtx, tx, Pairing{
			ID: id2, TenantID: tenantA, Status: PairingStatusDenied,
		})
		if err != nil || denied.Status != PairingStatusDenied || denied.WorkspaceID != uuid.Nil() {
			t.Fatalf("unexpected denied pairing: (%+v, %v)", denied, err)
		}
		cancelled, err := s.ResolvePairing(txCtx, tx, Pairing{
			ID: id3, TenantID: tenantA, Status: PairingStatusCancelled,
		})
		if err != nil || cancelled.Status != PairingStatusCancelled || cancelled.WorkspaceID != uuid.Nil() {
			t.Fatalf("unexpected cancelled pairing: (%+v, %v)", cancelled, err)
		}
		return nil
	}))
}

func TestPairingInFlightCapAndBoundedPrune(t *testing.T) {
	t.Parallel()
	testDB, pools := newWorkspacePairingTestDB(t)
	ctx := t.Context()
	s := New()

	tenantA, tenantB := uuid.NewV7(), uuid.NewV7()
	seededIDs := make([]uuid.UUID, 0, maxActivePairings)
	for i := range maxActivePairings - 2 {
		id := uuid.NewV7()
		seededIDs = append(seededIDs, id)
		err := pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
			_, createErr := s.CreatePairing(txCtx, tx, Pairing{
				ID: id, TenantID: tenantA,
				ProofSHA256: testPairingDigest(fmt.Sprintf("cap-proof-%d", i)),
				CodeSHA256:  testPairingDigest(fmt.Sprintf("cap-code-%d", i)),
				Environment: "live",
			})
			return createErr
		})
		mustSucceed(t, err)
	}

	// Race 6 concurrent creates for the final 2 slots to verify per-tenant serialization.
	var admitted, exhausted atomic.Int32
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			err := pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
				_, createErr := s.CreatePairing(txCtx, tx, Pairing{
					ID: uuid.NewV7(), TenantID: tenantA,
					ProofSHA256: testPairingDigest(fmt.Sprintf("race-proof-%d", idx)),
					CodeSHA256:  testPairingDigest(fmt.Sprintf("race-code-%d", idx)),
					Environment: "live",
				})
				return createErr
			})
			if err == nil {
				admitted.Add(1)
				return
			}
			if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindResourceExhausted {
				exhausted.Add(1)
				return
			}
			t.Errorf("concurrent CreatePairing[%d] unexpected error: %v", idx, err)
		}(i)
	}
	wg.Wait()
	if admitted.Load() != 2 || exhausted.Load() != 4 {
		t.Fatalf("concurrent cap race admitted=%d exhausted=%d, want 2 and 4", admitted.Load(), exhausted.Load())
	}

	// Tenant B stays unaffected by tenant A hitting its 100 in-flight limit.
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantB, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := s.CreatePairing(txCtx, tx, Pairing{
			ID: uuid.NewV7(), TenantID: tenantB,
			ProofSHA256: testPairingDigest("tenant-b-proof"),
			CodeSHA256:  testPairingDigest("tenant-b-code"),
			Environment: "live",
		})
		return err
	}))

	// Age 30 pending and 30 cancelled rows past the 24h retention window; the next write prunes at most 50.
	admin := testDB.OpenSuperuser(t)
	_, err := admin.Exec(ctx, `UPDATE public.ws_workspace_pairings SET expires_at = clock_timestamp() - interval '25 hours' WHERE id = ANY($1::uuid[])`, seededIDs[:30])
	mustSucceed(t, err)
	_, err = admin.Exec(ctx, `UPDATE public.ws_workspace_pairings SET status = 'cancelled', resolved_at = clock_timestamp() - interval '25 hours' WHERE id = ANY($1::uuid[])`, seededIDs[30:60])
	mustSucceed(t, err)

	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
		_, createErr := s.CreatePairing(txCtx, tx, Pairing{
			ID: uuid.NewV7(), TenantID: tenantA,
			ProofSHA256: testPairingDigest("after-prune-proof"),
			CodeSHA256:  testPairingDigest("after-prune-code"),
			Environment: "live",
		})
		return createErr
	}))

	var remainingAged int
	mustSucceed(t, admin.QueryRow(ctx, `SELECT count(*) FROM public.ws_workspace_pairings WHERE id = ANY($1::uuid[])`, seededIDs[:60]).Scan(&remainingAged))
	if remainingAged != 60-pairingPruneBatchLimit {
		t.Fatalf("remaining aged rows after one bounded prune = %d, want %d", remainingAged, 60-pairingPruneBatchLimit)
	}
}

func TestPairingExpiryAndReceiptWindows(t *testing.T) {
	t.Parallel()
	testDB, pools := newWorkspacePairingTestDB(t)
	ctx := t.Context()
	s := New()
	admin := testDB.OpenSuperuser(t)

	tenant := uuid.NewV7()
	ws := public.NewWorkspaceID()
	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		_, err := s.InsertWorkspace(txCtx, tx, domain.Registration{
			OwnerScope: domain.OwnerScopeTenant,
			ID:         ws, TenantID: tenant, Name: "Receipt WS", CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		})
		return err
	}))

	idExpired := uuid.NewV7()
	idTooOldPending := uuid.NewV7()
	idOldApproved := uuid.NewV7()
	idRetainedApproved := uuid.NewV7()
	idLockWait := uuid.NewV7()

	codeExpired := testPairingDigest("exp-code")
	codeTooOldPending := testPairingDigest("old-pending-code")
	codeOldApproved := testPairingDigest("old-approved-code")
	codeRetainedApproved := testPairingDigest("retained-approved-code")

	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		for _, item := range []struct {
			id    uuid.UUID
			proof []byte
			code  []byte
		}{
			{idExpired, testPairingDigest("exp-proof"), codeExpired},
			{idTooOldPending, testPairingDigest("old-pending-proof"), codeTooOldPending},
			{idOldApproved, testPairingDigest("old-approved-proof"), codeOldApproved},
			{idRetainedApproved, testPairingDigest("retained-approved-proof"), codeRetainedApproved},
			{idLockWait, testPairingDigest("lock-wait-proof"), testPairingDigest("lock-wait-code")},
		} {
			if _, err := s.CreatePairing(txCtx, tx, Pairing{
				ID: item.id, TenantID: tenant, ProofSHA256: item.proof, CodeSHA256: item.code, Environment: "live",
			}); err != nil {
				return err
			}
		}
		for i, id := range []uuid.UUID{idOldApproved, idRetainedApproved} {
			if _, err := s.BindPairing(txCtx, tx, Pairing{
				ID: id, TenantID: tenant,
				TokenSHA256: testPairingDigest(fmt.Sprintf("approved-tok-%d", i)),
				TokenPrefix: "mc_wk_live_ABCDEF",
			}); err != nil {
				return err
			}
			if _, err := s.ResolvePairing(txCtx, tx, Pairing{
				ID: id, TenantID: tenant, Status: PairingStatusApproved, WorkspaceID: ws.UUID(),
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	_, err := admin.Exec(ctx, `UPDATE public.ws_workspace_pairings SET expires_at = clock_timestamp() - interval '1 second' WHERE id = $1`, idExpired)
	mustSucceed(t, err)
	_, err = admin.Exec(ctx, `UPDATE public.ws_workspace_pairings SET expires_at = clock_timestamp() - interval '24 hours 1 second' WHERE id = $1`, idTooOldPending)
	mustSucceed(t, err)
	_, err = admin.Exec(ctx, `UPDATE public.ws_workspace_pairings SET resolved_at = clock_timestamp() - interval '24 hours 1 second' WHERE id = $1`, idOldApproved)
	mustSucceed(t, err)
	_, err = admin.Exec(ctx, `UPDATE public.ws_workspace_pairings SET expires_at = clock_timestamp() - interval '25 hours', resolved_at = clock_timestamp() - interval '10 minutes' WHERE id = $1`, idRetainedApproved)
	mustSucceed(t, err)

	mustSucceed(t, pools.App.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		exp, lockErr := s.LockPairing(txCtx, tx, tenant, idExpired)
		if lockErr != nil || exp.Status != PairingStatusExpired {
			t.Fatalf("LockPairing(expired) = (%+v, %v), want expired", exp, lockErr)
		}
		expByCode, codeErr := s.LockPairingByCode(txCtx, tx, tenant, codeExpired)
		if codeErr != nil || expByCode.Status != PairingStatusExpired {
			t.Fatalf("LockPairingByCode(expired) = (%+v, %v), want expired", expByCode, codeErr)
		}
		_, bindErr := s.BindPairing(txCtx, tx, Pairing{
			ID: idExpired, TenantID: tenant, TokenSHA256: testPairingDigest("exp-tok"), TokenPrefix: "mc_wk_live_ABCDEF",
		})
		_ = apperrtest.RequireCode(t, bindErr, public.CodeConflict)
		_, resErr := s.ResolvePairing(txCtx, tx, Pairing{
			ID: idExpired, TenantID: tenant, Status: PairingStatusCancelled,
		})
		_ = apperrtest.RequireCode(t, resErr, public.CodeConflict)

		for _, tc := range []struct {
			name string
			id   uuid.UUID
			code []byte
		}{
			{"pending past 24h", idTooOldPending, codeTooOldPending},
			{"approved past 24h", idOldApproved, codeOldApproved},
		} {
			_, err1 := s.LockPairing(txCtx, tx, tenant, tc.id)
			_ = apperrtest.RequireCode(t, err1, public.CodeNotFound)
			_, err2 := s.LockPairingByCode(txCtx, tx, tenant, tc.code)
			_ = apperrtest.RequireCode(t, err2, public.CodeNotFound)
		}

		retained, retErr := s.LockPairingByCode(txCtx, tx, tenant, codeRetainedApproved)
		if retErr != nil || retained.Status != PairingStatusApproved || retained.WorkspaceID != ws.UUID() {
			t.Fatalf("retained approved receipt = (%+v, %v), want approved with workspace", retained, retErr)
		}
		return nil
	}))

	// Expiry calculation must not mutate the persisted status column.
	var persistedStatus string
	mustSucceed(t, admin.QueryRow(ctx, `SELECT status FROM public.ws_workspace_pairings WHERE id = $1`, idExpired).Scan(&persistedStatus))
	if persistedStatus != PairingStatusPending {
		t.Fatalf("expired pairing persisted status = %q, want %q", persistedStatus, PairingStatusPending)
	}

	// Verify post-lock DB clock reads fresh time after waiting on a row lock.
	_, err = admin.Exec(ctx, `UPDATE public.ws_workspace_pairings SET expires_at = clock_timestamp() + interval '400 milliseconds' WHERE id = $1`, idLockWait)
	mustSucceed(t, err)

	holderReady := make(chan struct{})
	releaseHolder := make(chan struct{})
	var holderErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		holderErr = pools.App.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			if _, lockErr := s.LockPairing(txCtx, tx, tenant, idLockWait); lockErr != nil {
				return lockErr
			}
			close(holderReady)
			<-releaseHolder
			return nil
		})
	})
	<-holderReady

	waiterResult := make(chan string, 1)
	waiterErrCh := make(chan error, 1)
	wg.Go(func() {
		wErr := pools.App.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			got, lockErr := s.LockPairing(txCtx, tx, tenant, idLockWait)
			if lockErr != nil {
				return lockErr
			}
			waiterResult <- got.Status
			return nil
		})
		waiterErrCh <- wErr
	})
	time.Sleep(600 * time.Millisecond)
	close(releaseHolder)
	wg.Wait()

	mustSucceed(t, holderErr)
	mustSucceed(t, <-waiterErrCh)
	if status := <-waiterResult; status != PairingStatusExpired {
		t.Fatalf("post-lock waiter saw status %q, want %q", status, PairingStatusExpired)
	}
}

func TestPairingQueryExplainUnderTenantRole(t *testing.T) {
	t.Parallel()
	testDB, pools := newWorkspacePairingTestDB(t)
	ctx := t.Context()
	admin := testDB.OpenSuperuser(t)

	tenantA, tenantB := uuid.NewV7(), uuid.NewV7()
	sampleID := uuid.NewV7()
	sampleCode := testPairingDigest("explain-sample-code")

	_, err := admin.Exec(ctx, `
		INSERT INTO public.ws_workspace_pairings (id, tenant_id, proof_sha256, code_sha256, environment, expires_at, resolved_at, status)
		SELECT
			CASE WHEN g = 1 THEN $3::uuid ELSE uuidv7() END,
			CASE WHEN g <= 800 THEN $1::uuid ELSE $2::uuid END,
			sha256(('p-' || g::text)::bytea),
			CASE WHEN g = 1 THEN $4::bytea ELSE sha256(('c-' || g::text)::bytea) END,
			'live',
			CASE
				WHEN g % 4 = 0 THEN clock_timestamp() - interval '30 hours'
				WHEN g % 4 = 1 THEN clock_timestamp() + interval '10 minutes'
				ELSE clock_timestamp() - interval '28 hours'
			END,
			CASE WHEN g % 4 IN (2, 3) THEN clock_timestamp() - interval '26 hours' ELSE NULL END,
			CASE WHEN g % 4 IN (2, 3) THEN 'cancelled' ELSE 'pending' END
		FROM generate_series(1, 1600) AS g`,
		tenantA, tenantB, sampleID, sampleCode,
	)
	mustSucceed(t, err)
	_, err = admin.Exec(ctx, `VACUUM ANALYZE public.ws_workspace_pairings`)
	mustSucceed(t, err)

	explainUnderTenant := func(query string, args ...any) string {
		t.Helper()
		var lines []string
		mustSucceed(t, pools.App.WithinTenantTx(ctx, tenantA, nil, func(txCtx context.Context, tx db.Tx) error {
			rows, qErr := raw.UnwrapTx(tx).Query(txCtx, "EXPLAIN (FORMAT TEXT)\n"+query, args...)
			if qErr != nil {
				return qErr
			}
			defer rows.Close()
			for rows.Next() {
				var line string
				if sErr := rows.Scan(&line); sErr != nil {
					return sErr
				}
				lines = append(lines, line)
			}
			return rows.Err()
		}))
		return strings.Join(lines, "\n")
	}

	now := time.Now().UTC()
	cutoff := now.Add(-pairingReceiptWindow)

	for _, tc := range []struct {
		name       string
		query      string
		args       []any
		wantIndex  []string
		forbidText string
	}{
		{
			name: "CountActivePairings",
			query: `SELECT count(*)::bigint FROM public.ws_workspace_pairings
				WHERE tenant_id = $1 AND status = 'pending' AND expires_at > $2::timestamptz`,
			args:       []any{tenantA, now},
			wantIndex:  []string{"idx_ws_workspace_pairings_pending"},
			forbidText: "Seq Scan",
		},
		{
			name: "LockPairing",
			query: `SELECT id, tenant_id, proof_sha256, code_sha256, environment, token_sha256, token_prefix, expires_at, resolved_at, status, workspace_id
				FROM public.ws_workspace_pairings WHERE tenant_id = $1 AND id = $2 FOR UPDATE`,
			args:       []any{tenantA, sampleID},
			wantIndex:  []string{"ws_workspace_pairings_pkey"},
			forbidText: "Seq Scan",
		},
		{
			name: "LockPairingByCode",
			query: `SELECT id, tenant_id, proof_sha256, code_sha256, environment, token_sha256, token_prefix, expires_at, resolved_at, status, workspace_id
				FROM public.ws_workspace_pairings WHERE tenant_id = $1 AND code_sha256 = $2 FOR UPDATE`,
			args:       []any{tenantA, sampleCode},
			wantIndex:  []string{"uq_ws_workspace_pairings_code"},
			forbidText: "Seq Scan",
		},
		{
			name: "PruneExpiredPairings",
			query: `DELETE FROM public.ws_workspace_pairings AS target
				WHERE target.tenant_id = $1
				  AND target.id = ANY(ARRAY(
				      SELECT expired_pending.id FROM (
				          SELECT p1.id FROM public.ws_workspace_pairings AS p1
				          WHERE p1.tenant_id = $1 AND p1.status = 'pending' AND p1.expires_at <= $3::timestamptz
				          ORDER BY p1.expires_at ASC, p1.id ASC LIMIT $2::int
				      ) AS expired_pending
				      UNION
				      SELECT expired_resolved.id FROM (
				          SELECT p2.id FROM public.ws_workspace_pairings AS p2
				          WHERE p2.tenant_id = $1 AND p2.resolved_at IS NOT NULL AND p2.resolved_at <= $3::timestamptz
				          ORDER BY p2.resolved_at ASC, p2.id ASC LIMIT $2::int
				      ) AS expired_resolved
				      LIMIT $2::int
				  ))`,
			args:       []any{tenantA, int32(pairingPruneBatchLimit), cutoff},
			wantIndex:  []string{"idx_ws_workspace_pairings_pending", "idx_ws_workspace_pairings_resolved"},
			forbidText: "Seq Scan",
		},
	} {
		plan := explainUnderTenant(tc.query, tc.args...)
		if strings.Contains(plan, tc.forbidText) {
			t.Fatalf("%s plan contains %q:\n%s", tc.name, tc.forbidText, plan)
		}
		for _, idx := range tc.wantIndex {
			if !strings.Contains(plan, idx) {
				t.Fatalf("%s plan did not use expected index %q:\n%s", tc.name, idx, plan)
			}
		}
	}
}
