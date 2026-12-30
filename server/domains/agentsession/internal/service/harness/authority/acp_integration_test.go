package authority

import (
	"cmp"
	"context"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type acpSeed struct {
	scope            llm.OwnerScope
	otherOwner       bool
	providerProtocol llm.Protocol
	settingsProtocol llm.Protocol
	envID            string
	dir              string
	disabled         bool
	skipProvider     bool
}

type acpTurnFixture struct {
	tenant     uuid.UUID
	owner      store.TurnOwner
	sessionID  public.SessionID
	wsID       workspace.WorkspaceID
	providerID llm.ProviderID
	messageID  string
	key        store.TurnKey
	lease      store.TurnLease
	fence      domain.SessionFence
}

func (f acpTurnFixture) target() public.ACPOpenRequest {
	return public.ACPOpenRequest{
		TenantID: f.tenant, SessionID: f.sessionID, WorkspaceID: f.wsID,
		WorkerFence: f.lease.WorkerFence(), ExpectedProviderID: f.providerID.String(),
		ExpectedTurnClock: f.fence.TurnClock, ExpectedRevertClock: f.fence.RevertClock,
	}
}

func seedACPTurn(ctx context.Context, t *testing.T, pool db.TenantTransactor, st *store.Store, turns *store.TurnStore, spec acpSeed) acpTurnFixture {
	t.Helper()
	tenant := uuid.NewV7()
	owner := store.TurnOwner{ActorID: uuid.NewV7(), ConversationID: uuid.NewV7()}
	sessionID, err := turncontrol.SessionID(tenant, owner.ActorID, owner.ConversationID.String())
	if err != nil {
		t.Fatal(err)
	}
	wsID, err := workspace.ParseWorkspaceID(workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	scope := cmp.Or(spec.scope, llm.OwnerScopeTenant)
	provProto := cmp.Or(spec.providerProtocol, llm.ProtocolACP)
	settProto := cmp.Or(spec.settingsProtocol, llm.ProtocolACP)
	envID := cmp.Or(spec.envID, workspaceID)
	dir := cmp.Or(spec.dir, "project/sub")
	now := time.Now().UTC().Truncate(time.Microsecond)
	provID := llm.NewProviderID()
	var ownerUserID *uuid.UUID
	if scope == llm.OwnerScopeUser {
		uid := owner.ActorID
		if spec.otherOwner {
			uid = uuid.NewV7()
		}
		ownerUserID = &uid
	}
	prov := store.ProviderRecord{
		ID: provID, TenantID: tenant, OwnerScope: scope, OwnerUserID: ownerUserID,
		DisplayName: "prov-" + uuid.NewV4().String()[:8], Protocol: provProto,
		ConfigJSON: []byte(`{"environment_id":"` + envID + `","command":"codex-acp","args":["--stdio"]}`),
		ModelsJSON: []byte(`null`), AuthMode: llm.AuthModeNone, Enabled: !spec.disabled, CreatedAt: now, UpdatedAt: now,
	}
	if provProto != llm.ProtocolACP {
		prov.ConfigJSON = []byte(`{"base_url":"https://api.example.com/v1","default_model":"gpt-5"}`)
		prov.ModelsJSON = []byte(`[]`)
	}
	model := "default"
	if settProto != llm.ProtocolACP {
		model = "gpt-5"
	}
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: provID, Protocol: settProto, Model: model,
		Cwd: &domain.WorkspaceCwd{EnvironmentID: workspaceID, Path: dir},
	}
	key := store.TurnKey{TenantID: tenant, SessionID: sessionID}
	messageID := uuid.NewV7().String()
	if _, err = turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: messageID, Payload: `{}`}); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := turns.Acquire(ctx, key)
	if err != nil || !ok {
		t.Fatalf("acquire lease: ok=%t err=%v", ok, err)
	}
	worker := st.WithLease(lease.Token)
	if !spec.skipProvider {
		providerActor := uuid.Nil()
		if ownerUserID != nil {
			providerActor = *ownerUserID
		}
		// Insert user-scoped providers as their real owner to satisfy tenant-role RLS.
		if err = db.WithinTenantActorTx(ctx, pool, tenant, providerActor, nil, func(txCtx context.Context, tx db.Tx) error {
			_, createErr := worker.CreateProvider(txCtx, tx, prov)
			return createErr
		}); err != nil {
			t.Fatal(err)
		}
	}
	var fence domain.SessionFence
	if err = pool.WithinTenantTx(ctx, tenant, nil, func(txCtx context.Context, tx db.Tx) error {
		sess, _, sessErr := worker.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
			ID: sessionID, TenantID: tenant, ActorID: &owner.ActorID, ConversationID: &owner.ConversationID,
		}, []store.CommitInput{{Payload: settings}})
		if sessErr != nil {
			return sessErr
		}
		fence = sess.Fence()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := turns.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 || view.Pending[0].MessageID != messageID {
		t.Fatalf("inspect control: %+v, %v", view, err)
	}
	if _, err = turns.AckAndInspect(ctx, lease, view.Pending[0], -1); err != nil {
		t.Fatal(err)
	}
	return acpTurnFixture{
		tenant: tenant, owner: owner, sessionID: sessionID, wsID: wsID,
		providerID: provID, messageID: messageID, key: key, lease: lease, fence: fence,
	}
}

func assertNoACPOpenRequest(t *testing.T, got public.ACPOpenRequest, recheck func(context.Context) error) {
	t.Helper()
	if got.TenantID != uuid.Nil() || got.ActorID != uuid.Nil() || !got.SessionID.IsZero() ||
		!got.WorkspaceID.IsZero() || got.Directory != "" || got.Command != "" ||
		len(got.Args) != 0 || len(got.Env) != 0 || got.WorkerFence != "" ||
		got.ExpectedProviderID != "" || got.ExpectedTurnClock != 0 || got.ExpectedRevertClock != 0 ||
		recheck != nil {
		t.Fatalf("denied ResolveACP returned request or recheck: %+v, recheck=%v", got, recheck != nil)
	}
}

func TestResolveACPAuthorizationAndRecheck(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	// A single-connection pool ensures ResolveACP releases its read transaction before returning.
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 1)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	st := store.New()
	resolver := New(pool, st, turns)

	for _, tc := range []struct {
		name     string
		spec     acpSeed
		wantDir  string
		checkSeq bool
	}{
		{"tenant provider and commit_seq advance", acpSeed{dir: "project/sub"}, "project/sub", true},
		{"matching user-scoped provider", acpSeed{scope: llm.OwnerScopeUser, dir: "."}, ".", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			fix := seedACPTurn(ctx, t, pool, st, turns, tc.spec)
			forged := fix.target()
			forged.ActorID, forged.Directory, forged.Command = uuid.NewV7(), "/etc", "/bin/sh"
			forged.Args, forged.Env = []string{"-c", "id"}, []string{"FORGED=1"}

			resolveCtx, cancel := context.WithCancel(ctx)
			got, recheck, err := resolver.ResolveACP(resolveCtx, forged)
			cancel()
			if err != nil || recheck == nil {
				t.Fatalf("ResolveACP failed: err=%v recheck=%v", err, recheck != nil)
			}
			if got.TenantID != fix.tenant || got.ActorID != fix.owner.ActorID ||
				got.SessionID != fix.sessionID || got.WorkspaceID != fix.wsID ||
				got.Directory != tc.wantDir || got.Command != "codex-acp" ||
				!slices.Equal(got.Args, []string{"--stdio"}) || got.Env != nil ||
				got.WorkerFence != fix.lease.WorkerFence() || got.ExpectedProviderID != fix.providerID.String() ||
				got.ExpectedTurnClock != fix.fence.TurnClock || got.ExpectedRevertClock != fix.fence.RevertClock {
				t.Fatalf("unexpected resolved ACP request: %+v", got)
			}
			for range 2 {
				if checkErr := recheck(ctx); checkErr != nil {
					t.Fatalf("repeated recheck failed: %v", checkErr)
				}
			}
			if !tc.checkSeq {
				return
			}
			var before, after store.SessionBaseline
			readBaseline := func(dst *store.SessionBaseline) error {
				return pool.WithinTenantRead(ctx, fix.tenant, func(rCtx context.Context, r db.Reader) error {
					var readErr error
					*dst, readErr = st.GetSessionBaseline(rCtx, r, fix.tenant, fix.sessionID)
					return readErr
				})
			}
			if err = readBaseline(&before); err != nil {
				t.Fatal(err)
			}
			worker := st.WithLease(fix.lease.Token)
			if err = pool.WithinTenantTx(ctx, fix.tenant, nil, func(txCtx context.Context, tx db.Tx) error {
				_, appendErr := worker.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
					TenantID: fix.tenant, SessionID: fix.sessionID, Fence: fix.fence,
					Commits: []store.CommitInput{{Payload: domain.ProgressNotePayload{Message: "stream active"}}},
				})
				return appendErr
			}); err != nil {
				t.Fatal(err)
			}
			if err = readBaseline(&after); err != nil || after.CommitSeq <= before.CommitSeq {
				t.Fatalf("expected CommitSeq advance: before=%d after=%d err=%v", before.CommitSeq, after.CommitSeq, err)
			}
			if checkErr := recheck(ctx); checkErr != nil {
				t.Fatalf("recheck rejected normal CommitSeq advance: %v", checkErr)
			}
			gotAfter, checkAfter, afterErr := resolver.ResolveACP(ctx, fix.target())
			if afterErr != nil || checkAfter == nil || gotAfter.ExpectedTurnClock != fix.fence.TurnClock || gotAfter.ExpectedRevertClock != fix.fence.RevertClock {
				t.Fatalf("same-lease resolve failed after normal CommitSeq advance: got=%+v err=%v", gotAfter, afterErr)
			}
		})
	}
}

func TestResolveACPRejectionsAndInvalidatedLeases(t *testing.T) {
	dbtest.RequirePostgres(t)
	cluster := dbtest.OpenCluster(t, dbtest.ClusterSpec{Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		return db.MigrateUp(ctx, cfg, migrations.FS)
	}})
	pool := cluster.NewDatabase(t).OpenRolePool(t, dbtest.RoleAppTenant, 2)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	st := store.New()
	resolver := New(pool, st, turns)

	otherWS := workspace.NewWorkspaceID().String()
	for _, tc := range []struct {
		name   string
		spec   acpSeed
		mutate func(*public.ACPOpenRequest)
		kind   apperr.Kind
		code   string
	}{
		{"http settings", acpSeed{providerProtocol: llm.ProtocolResponses, settingsProtocol: llm.ProtocolResponses}, nil, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"acp settings referencing http provider", acpSeed{providerProtocol: llm.ProtocolResponses}, nil, apperr.KindPrecondition, public.CodeInvalidInput},
		{"wrong expected provider id", acpSeed{}, func(r *public.ACPOpenRequest) { r.ExpectedProviderID = llm.NewProviderID().String() }, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"wrong expected turn clock", acpSeed{}, func(r *public.ACPOpenRequest) { r.ExpectedTurnClock++ }, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"wrong expected revert clock", acpSeed{}, func(r *public.ACPOpenRequest) { r.ExpectedRevertClock++ }, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"negative expected turn clock", acpSeed{}, func(r *public.ACPOpenRequest) { r.ExpectedTurnClock = -1 }, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"negative expected revert clock", acpSeed{}, func(r *public.ACPOpenRequest) { r.ExpectedRevertClock = -1 }, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"missing provider", acpSeed{skipProvider: true}, nil, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"disabled provider", acpSeed{disabled: true}, nil, apperr.KindPrecondition, llm.CodeProviderDisabled},
		{"stale lease hides disabled provider state", acpSeed{disabled: true}, func(r *public.ACPOpenRequest) {
			r.WorkerFence = store.TurnLease{Token: uuid.NewV4().String()}.WorkerFence()
		}, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"user-scoped provider owned by another member", acpSeed{scope: llm.OwnerScopeUser, otherOwner: true}, nil, apperr.KindPermissionDenied, authctx.CodeForbidden},
		{"provider environment mismatch", acpSeed{envID: otherWS}, nil, apperr.KindPermissionDenied, authctx.CodeForbidden},
	} {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			ctx := t.Context()
			fix := seedACPTurn(ctx, t, pool, st, turns, tc.spec)
			req := fix.target()
			if tc.mutate != nil {
				tc.mutate(&req)
			}
			got, recheck, err := resolver.ResolveACP(ctx, req)
			requireAppErr(t, err, tc.kind, tc.code)
			assertNoACPOpenRequest(t, got, recheck)
		})
	}

	for _, scenario := range []string{"relinquished", "successor lease", "stop requested", "turn closed", "revert", "reopened turn"} {
		t.Run("lease/"+scenario, func(t *testing.T) {
			ctx := t.Context()
			fix := seedACPTurn(ctx, t, pool, st, turns, acpSeed{dir: "project"})
			req := fix.target()
			_, recheck, err := resolver.ResolveACP(ctx, req)
			if err != nil || recheck == nil {
				t.Fatalf("initial ResolveACP failed: err=%v", err)
			}
			worker := st.WithLease(fix.lease.Token)
			var nextReq public.ACPOpenRequest
			switch scenario {
			case "relinquished":
				_, err = turns.Relinquish(ctx, fix.lease, true)
			case "successor lease":
				if _, err = turns.Relinquish(ctx, fix.lease, true); err != nil {
					t.Fatal(err)
				}
				next, acquired, acquireErr := turns.Acquire(ctx, fix.key)
				if acquireErr != nil || !acquired {
					t.Fatalf("acquire successor lease: ok=%t err=%v", acquired, acquireErr)
				}
				err = pool.WithinTenantTx(ctx, fix.tenant, nil, func(txCtx context.Context, tx db.Tx) error {
					leased := st.WithLease(next.Token)
					baseline, bErr := leased.GetSessionBaseline(txCtx, tx, fix.tenant, fix.sessionID)
					if bErr != nil {
						return bErr
					}
					locked, lErr := leased.LockSessionStateMatchingBaseline(txCtx, tx, fix.tenant, fix.sessionID, baseline)
					if lErr != nil {
						return lErr
					}
					_, claimErr := leased.ClaimSessionLeaseLocked(txCtx, tx, locked.Session)
					return claimErr
				})
				nextReq = req
				nextReq.WorkerFence = next.WorkerFence()
			case "stop requested":
				err = turns.Cancel(ctx, fix.key, fix.messageID, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled})
			case "turn closed":
				err = pool.WithinTenantTx(ctx, fix.tenant, nil, func(txCtx context.Context, tx db.Tx) error {
					_, stopErr := worker.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: fix.tenant, SessionID: fix.sessionID, Fence: fix.fence})
					return stopErr
				})
			case "revert":
				err = pool.WithinTenantTx(ctx, fix.tenant, nil, func(txCtx context.Context, tx db.Tx) error {
					_, revertErr := worker.RevertTo(txCtx, tx, store.RevertToParams{TenantID: fix.tenant, SessionID: fix.sessionID, Fence: fix.fence, TargetCommitIndex: 1})
					return revertErr
				})
			case "reopened turn":
				var reopened domain.Session
				err = pool.WithinTenantTx(ctx, fix.tenant, nil, func(txCtx context.Context, tx db.Tx) error {
					if _, stopErr := worker.StopTurn(txCtx, tx, store.StopTurnParams{TenantID: fix.tenant, SessionID: fix.sessionID, Fence: fix.fence}); stopErr != nil {
						return stopErr
					}
					var beginErr error
					reopened, beginErr = worker.BeginTurn(txCtx, tx, store.BeginTurnParams{TenantID: fix.tenant, SessionID: fix.sessionID})
					return beginErr
				})
				nextReq = req
				nextReq.ExpectedTurnClock, nextReq.ExpectedRevertClock = reopened.TurnClock, reopened.RevertClock
			}
			if err != nil {
				t.Fatal(err)
			}
			requireDenied(t, recheck(ctx))
			got, nextCheck, err := resolver.ResolveACP(ctx, req)
			requireDenied(t, err)
			assertNoACPOpenRequest(t, got, nextCheck)
			if scenario == "successor lease" || scenario == "reopened turn" {
				gotNext, checkNext, nextErr := resolver.ResolveACP(ctx, nextReq)
				if nextErr != nil || checkNext == nil || gotNext.WorkerFence != nextReq.WorkerFence ||
					gotNext.ExpectedTurnClock != nextReq.ExpectedTurnClock || gotNext.ExpectedRevertClock != nextReq.ExpectedRevertClock ||
					checkNext(ctx) != nil {
					t.Fatalf("%s ResolveACP failed: got=%+v err=%v", scenario, gotNext, nextErr)
				}
			}
		})
	}
}
