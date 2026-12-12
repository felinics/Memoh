package authctx_test

import (
	"context"
	"errors"
	"maps"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type optsCapturingGlobalTransactor struct {
	inner      *dbtest.FakeGlobalTransactor
	seenOpts   []*db.TxOptions
	committed  int
	rolledBack int
}

type retryingGlobalTransactor struct {
	failCommitAttempts int
	attempts           int
	commitErr          error
}

func (g *optsCapturingGlobalTransactor) WithinGlobalRead(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(context.Context, db.GlobalReader) error,
) error {
	return g.inner.WithinGlobalRead(ctx, opts, fn)
}

func (g *optsCapturingGlobalTransactor) WithinGlobalTx(
	ctx context.Context,
	opts *db.TxOptions,
	fn func(context.Context, db.GlobalTx) error,
) error {
	g.seenOpts = append(g.seenOpts, opts)
	err := g.inner.WithinGlobalTx(ctx, opts, fn)
	if err != nil {
		g.rolledBack++
		return err
	}
	g.committed++
	return nil
}

func TestWithinAuditedGlobalTxWithOptsForwardsTxOptionsAndPreservesAtomicity(t *testing.T) {
	t.Parallel()

	staffCtx := authctxtest.WithStaff(t.Context(), uuid.Nil(), "ADMIN")
	validIn := authctx.AdminAuditInput{
		Action:     "iam.staff.flag.upsert",
		TargetType: "FLAG",
		TargetID:   "feature.beta",
		Reason:     "ticket #401",
	}

	// 1. Atomic TxAdminAuditor path forwards db.IsoSerializable on a pure db.GlobalTransactor and commits atomically.
	gtx := &optsCapturingGlobalTransactor{inner: &dbtest.FakeGlobalTransactor{}}
	aud := &authctxtest.FakeTxAdminAuditor{}
	isoOpts := &db.TxOptions{IsoLevel: db.IsoSerializable, MaxRetries: 5}

	var fnRan bool
	if err := authctx.WithinAuditedGlobalTxWithOpts(staffCtx, aud, gtx, isoOpts, validIn, func(context.Context, db.GlobalTx) error {
		fnRan = true
		return nil
	}); err != nil {
		t.Fatalf("WithinAuditedGlobalTxWithOpts happy path failed: %v", err)
	}
	if !fnRan || gtx.committed != 1 || gtx.rolledBack != 0 || aud.TxCalls() != 1 || aud.FailureCalls() != 0 {
		t.Fatalf("unexpected atomic state: fnRan=%v committed=%d rolledBack=%d record=%d fail=%d",
			fnRan, gtx.committed, gtx.rolledBack, aud.TxCalls(), aud.FailureCalls())
	}
	if len(gtx.seenOpts) != 1 || gtx.seenOpts[0] == nil || gtx.seenOpts[0].IsoLevel != db.IsoSerializable || gtx.seenOpts[0].MaxRetries != 5 {
		t.Fatalf("expected IsoSerializable/MaxRetries=5 forwarded to WithinGlobalTx, got %+v", gtx.seenOpts)
	}

	// 2. Audit persistence error rolls back the serializable transaction without invoking failure logger.
	auditErr := errors.New("audit insert failed")
	aud.TxErr = auditErr
	if err := authctx.WithinAuditedGlobalTxWithOpts(staffCtx, aud, gtx, isoOpts, validIn, func(context.Context, db.GlobalTx) error {
		return nil
	}); !errors.Is(err, auditErr) {
		t.Fatalf("expected auditErr, got %v", err)
	}
	if gtx.rolledBack != 1 || aud.FailureCalls() != 0 {
		t.Fatalf("expected rollback without failure logging: rolledBack=%d fail=%d", gtx.rolledBack, aud.FailureCalls())
	}
	aud.TxErr = nil

	// 3. Callback error rolls back the serializable transaction and calls best-effort failure audit outside tx.
	bizErr := errors.New("segment still referenced")
	if err := authctx.WithinAuditedGlobalTxWithOpts(staffCtx, aud, gtx, isoOpts, validIn, func(context.Context, db.GlobalTx) error {
		return bizErr
	}); !errors.Is(err, bizErr) {
		t.Fatalf("expected bizErr, got %v", err)
	}
	failRecs := aud.FailureRecords()
	if gtx.rolledBack != 2 || len(failRecs) != 1 || !errors.Is(failRecs[0].Cause, bizErr) {
		t.Fatalf("expected rollback with best-effort failure audit: rolledBack=%d failRecs=%+v",
			gtx.rolledBack, failRecs)
	}

	// 4. Legacy non-TxAdminAuditor fallback also forwards opts to WithinGlobalTx.
	legacyGtx := &optsCapturingGlobalTransactor{inner: &dbtest.FakeGlobalTransactor{}}
	legacyAud := &authctxtest.FakeAdminAuditor{}
	if err := authctx.WithinAuditedGlobalTxWithOpts(staffCtx, legacyAud, legacyGtx, isoOpts, validIn, func(context.Context, db.GlobalTx) error {
		return nil
	}); err != nil {
		t.Fatalf("legacy WithinAuditedGlobalTxWithOpts failed: %v", err)
	}
	if legacyAud.ScopeCalls() != 1 || len(legacyGtx.seenOpts) != 1 || legacyGtx.seenOpts[0] == nil || legacyGtx.seenOpts[0].IsoLevel != db.IsoSerializable {
		t.Fatalf("expected legacy fallback to forward IsoSerializable, got scope=%d opts=%+v", legacyAud.ScopeCalls(), legacyGtx.seenOpts)
	}

	// 5. WithinAuditedGlobalTx delegates with nil opts.
	nilOptsGtx := &optsCapturingGlobalTransactor{inner: &dbtest.FakeGlobalTransactor{}}
	if err := authctx.WithinAuditedGlobalTx(staffCtx, aud, nilOptsGtx, validIn, func(context.Context, db.GlobalTx) error {
		return nil
	}); err != nil {
		t.Fatalf("WithinAuditedGlobalTx with GlobalTransactor failed: %v", err)
	}
	if len(nilOptsGtx.seenOpts) != 1 || nilOptsGtx.seenOpts[0] != nil {
		t.Fatalf("expected WithinAuditedGlobalTx to pass nil opts, got %+v", nilOptsGtx.seenOpts)
	}
}

func (r *retryingGlobalTransactor) WithinGlobalRead(ctx context.Context, _ *db.TxOptions, fn func(context.Context, db.GlobalReader) error) error {
	return fn(ctx, dbtest.FakeGlobalReader())
}

func (r *retryingGlobalTransactor) WithinGlobalTx(ctx context.Context, _ *db.TxOptions, fn func(context.Context, db.GlobalTx) error) error {
	for {
		r.attempts++
		if err := fn(ctx, dbtest.FakeGlobalTx()); err != nil {
			return err
		}
		if r.attempts <= r.failCommitAttempts {
			if r.commitErr != nil {
				return r.commitErr
			}
			continue
		}
		return nil
	}
}

func TestStaffAuditCommitObserverFiresOnceAfterRetryAndNeverOnCommitFailure(t *testing.T) {
	t.Parallel()

	staffCtx := authctxtest.WithStaff(t.Context(), uuid.Nil(), "ADMIN")
	validIn := authctx.AdminAuditInput{
		Action:     "iam.staff.setting.update",
		TargetType: "SETTING",
		TargetID:   "setting-1",
		Reason:     "change request #555",
	}

	// 1. Retried commit invokes RecordStaffAuditGlobalTx twice, but RecordStaffAuditCommitted strictly once after commit.
	retrying := &retryingGlobalTransactor{failCommitAttempts: 1}
	obs := &authctxtest.FakeTxAdminAuditor{}
	if err := authctx.WithinAuditedGlobalTx(staffCtx, obs, retrying, validIn, func(context.Context, db.GlobalTx) error {
		return nil
	}); err != nil {
		t.Fatalf("WithinAuditedGlobalTx retry failed: %v", err)
	}
	committed := obs.CommittedReceipts()
	if retrying.attempts != 2 || obs.TxCalls() != 2 || len(committed) != 1 || !committed[0].Durable {
		t.Fatalf("expected 2 tx attempts and exactly 1 post-commit observer call, got attempts=%d record=%d committed=%+v",
			retrying.attempts, obs.TxCalls(), committed)
	}

	// 2. Terminal commit failure invokes RecordStaffAuditCommitted zero times.
	commitErr := errors.New("serialization failure exhausted")
	failing := &retryingGlobalTransactor{failCommitAttempts: 1, commitErr: commitErr}
	obsFail := &authctxtest.FakeTxAdminAuditor{}
	if err := authctx.WithinAuditedGlobalTx(staffCtx, obsFail, failing, validIn, func(context.Context, db.GlobalTx) error {
		return nil
	}); !errors.Is(err, commitErr) {
		t.Fatalf("expected commitErr, got %v", err)
	}
	if obsFail.TxCalls() != 1 || obsFail.CommitCalls() != 0 {
		t.Fatalf("observer must not fire on failed commit: record=%d committed=%+v", obsFail.TxCalls(), obsFail.CommittedReceipts())
	}
}

func TestAuditReasonAndInputViolations(t *testing.T) {
	t.Parallel()

	_, shortErr := authctx.RequireAuditReason("ab")
	_ = apperrtest.RequireError(t, shortErr, apperr.KindInvalidInput, authctx.CodeInvalidAuditReason)
	_ = apperrtest.RequireViolationWithParam(t, shortErr, "reason", apperr.ViolationMinLength, "min", "4")

	_, nulErr := authctx.RequireAuditReason("bad\x00reason")
	_ = apperrtest.RequireViolation(t, nulErr, "reason", apperr.ViolationInvalidCharacters)

	staffCtx := authctxtest.WithStaff(t.Context(), uuid.NewV7(), "ADMIN")
	missingErr := authctx.NewDefaultAdminAuditor().WithAdminAuditScope(staffCtx, authctx.AdminAuditInput{
		Reason: "valid reason",
	}, func(context.Context) error { return nil })
	_ = apperrtest.RequireViolations(t, missingErr, 3)
	_ = apperrtest.RequireViolation(t, missingErr, "action", apperr.ViolationRequired)
	_ = apperrtest.RequireViolation(t, missingErr, "target_type", apperr.ViolationRequired)
	_ = apperrtest.RequireViolation(t, missingErr, "target_id", apperr.ViolationRequired)
}

func TestIsDurableAdminAuditor(t *testing.T) {
	t.Parallel()

	if authctx.IsDurableAdminAuditor(nil) {
		t.Fatal("nil auditor must not be durable")
	}
	if authctx.IsDurableAdminAuditor(authctx.NewDefaultAdminAuditor()) {
		t.Fatal("default admin auditor must not be durable")
	}
	if authctx.IsDurableAdminAuditor(&authctxtest.FakeAdminAuditor{}) {
		t.Fatal("legacy FakeAdminAuditor must not report durable")
	}
	txAud := &authctxtest.FakeTxAdminAuditor{}
	if !authctx.IsDurableAdminAuditor(txAud) {
		t.Fatal("FakeTxAdminAuditor must report durable by default")
	}
	txAud.NotDurable = true
	if authctx.IsDurableAdminAuditor(txAud) {
		t.Fatal("FakeTxAdminAuditor{NotDurable: true} must report non-durable")
	}
}

func TestResolveTeamAuditActorAndEnrichMetadata(t *testing.T) {
	t.Parallel()

	fallbackUserID := uuid.NewV7()
	sessionUserID := uuid.NewV7()
	teamID := uuid.NewV7()
	keyID := uuid.NewV7()
	patID := uuid.NewV7()

	// 1. No AuthContext falls back to customer + fallbackActorID without touching metadata.
	origMeta := map[string]any{"k": "v"}
	noCtxActor := authctx.ResolveTeamAuditActor(t.Context(), fallbackUserID)
	if noCtxActor.ActorType != string(authctx.PlaneCustomer) || noCtxActor.ActorID != fallbackUserID || noCtxActor.CredentialKind != "" || noCtxActor.OwnerUserID != uuid.Nil() {
		t.Fatalf("unexpected fallback actor: %+v", noCtxActor)
	}
	if got := authctx.EnrichTeamAuditMetadata(origMeta, noCtxActor, nil); len(got) != 1 || got["k"] != "v" {
		t.Fatalf("customer metadata should remain unchanged: %+v", got)
	}

	// 2. Customer browser session preserves customer actor type and user UUID.
	custCtx := authctxtest.WithCustomer(t.Context(), sessionUserID, teamID)
	custActor := authctx.ResolveTeamAuditActor(custCtx, uuid.Nil())
	if custActor.ActorType != string(authctx.PlaneCustomer) || custActor.ActorID != sessionUserID || custActor.OwnerUserID != uuid.Nil() {
		t.Fatalf("unexpected customer session actor: %+v", custActor)
	}

	// 3. Team API Key emits machine actor with key UUID and credential_kind="team_api_key".
	keyCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialTeamAPIKey,
		CredentialID:   keyID.String(),
		ActorID:        keyID,
		TeamID:         teamID,
	})
	keyActor := authctx.ResolveTeamAuditActor(keyCtx, fallbackUserID)
	if keyActor.ActorType != string(authctx.PlaneMachine) || keyActor.ActorID != keyID ||
		keyActor.CredentialKind != authctx.CredentialTeamAPIKey || keyActor.OwnerUserID != uuid.Nil() {
		t.Fatalf("unexpected team API key actor: %+v", keyActor)
	}
	keyMeta := authctx.EnrichTeamAuditMetadata(origMeta, keyActor, nil)
	if keyMeta["credential_kind"] != string(authctx.CredentialTeamAPIKey) || keyMeta["k"] != "v" {
		t.Fatalf("unexpected team API key metadata: %+v", keyMeta)
	}
	if _, hasOwner := keyMeta["owner_user_id"]; hasOwner {
		t.Fatalf("team API key metadata must not include owner_user_id: %+v", keyMeta)
	}
	if _, mutated := origMeta["credential_kind"]; mutated {
		t.Fatalf("EnrichTeamAuditMetadata must not mutate caller metadata map: %+v", origMeta)
	}

	// 4. PAT emits machine actor with PAT UUID, credential_kind="pat", and formatted owner_user_id.
	patCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialPAT,
		CredentialID:   patID.String(),
		ActorID:        sessionUserID,
		TeamID:         teamID,
	})
	patActor := authctx.ResolveTeamAuditActor(patCtx, sessionUserID)
	if patActor.ActorType != string(authctx.PlaneMachine) || patActor.ActorID != patID ||
		patActor.CredentialKind != authctx.CredentialPAT || patActor.OwnerUserID != sessionUserID {
		t.Fatalf("unexpected PAT actor: %+v", patActor)
	}
	patMeta := authctx.EnrichTeamAuditMetadata(nil, patActor, func(u uuid.UUID) string { return "usr_" + u.String() })
	if patMeta["credential_kind"] != string(authctx.CredentialPAT) || patMeta["owner_user_id"] != "usr_"+sessionUserID.String() {
		t.Fatalf("unexpected PAT metadata: %+v", patMeta)
	}

	// 5. Machine AuthContext without CredentialID falls back to ac.ActorID.
	noCredIDCtx := authctxtest.WithMachine(t.Context(), keyID, teamID, authctx.CredentialTeamAPIKey)
	noCredActor := authctx.ResolveTeamAuditActor(noCredIDCtx, fallbackUserID)
	if noCredActor.ActorType != string(authctx.PlaneMachine) || noCredActor.ActorID != keyID || noCredActor.CredentialKind != authctx.CredentialTeamAPIKey {
		t.Fatalf("unexpected machine fallback actor: %+v", noCredActor)
	}
}

func TestEnrichStaffAuditMetadata(t *testing.T) {
	t.Parallel()

	if got := authctx.EnrichStaffAuditMetadata(authctx.AuthContext{}, nil); got != nil {
		t.Fatalf("expected nil metadata for empty AuthContext, got %+v", got)
	}

	credID := uuid.NewV7().String()
	ac := authctx.AuthContext{
		Plane:          authctx.PlaneStaff,
		CredentialKind: authctx.CredentialStaffServiceKey,
		CredentialID:   credID,
		ActorID:        uuid.NewV7(),
		ActOnBehalfOf:  "lark:ou_operator_1",
	}
	orig := map[string]any{"scope": "read"}
	enriched := authctx.EnrichStaffAuditMetadata(ac, orig)
	if _, mutated := orig["credential_kind"]; mutated {
		t.Fatalf("EnrichStaffAuditMetadata mutated input map: %+v", orig)
	}
	if enriched["credential_kind"] != string(authctx.CredentialStaffServiceKey) ||
		enriched["credential_id"] != credID ||
		enriched["act_on_behalf_of"] != "lark:ou_operator_1" ||
		enriched["scope"] != "read" {
		t.Fatalf("unexpected enriched metadata: %+v", enriched)
	}

	bg := authctx.AuthContext{
		Plane:          authctx.PlaneStaff,
		CredentialKind: authctx.CredentialStaffSession,
		CredentialID:   "sess-not-machine",
		IsBreakGlass:   true,
	}
	bgMeta := authctx.EnrichStaffAuditMetadata(bg, nil)
	if bgMeta["credential_kind"] != string(authctx.CredentialStaffSession) ||
		bgMeta["is_break_glass"] != true {
		t.Fatalf("unexpected break-glass metadata: %+v", bgMeta)
	}
	if _, hasCredID := bgMeta["credential_id"]; hasCredID {
		t.Fatalf("interactive session should not emit machine credential_id: %+v", bgMeta)
	}
}

func TestEnrichStaffAuditMetadataOverridesSpoofedProvenance(t *testing.T) {
	t.Parallel()

	serviceKeyID := uuid.NewV7().String()
	spoofed := func() map[string]any {
		return map[string]any{
			"credential_kind":  string(authctx.CredentialStaffSession),
			"credential_id":    "spoofed-credential",
			"is_break_glass":   false,
			"act_on_behalf_of": "lark:ou_innocent",
			"scope":            "read",
		}
	}
	cases := []struct {
		name    string
		ac      authctx.AuthContext
		in      map[string]any
		want    map[string]any
		absent  []string
		wantNil bool
	}{
		{
			name: "service_key_overwrites_all_spoofed_keys",
			ac: authctx.AuthContext{
				Plane:          authctx.PlaneStaff,
				CredentialKind: authctx.CredentialStaffServiceKey,
				CredentialID:   serviceKeyID,
				ActorID:        uuid.NewV7(),
				ActOnBehalfOf:  "lark:ou_operator_1",
			},
			in: spoofed(),
			want: map[string]any{
				"credential_kind":  string(authctx.CredentialStaffServiceKey),
				"credential_id":    serviceKeyID,
				"act_on_behalf_of": "lark:ou_operator_1",
				"scope":            "read",
			},
			absent: []string{"is_break_glass"},
		},
		{
			name: "break_glass_overwrites_spoofed_false_and_strips_on_behalf_of",
			ac: authctx.AuthContext{
				Plane:          authctx.PlaneStaff,
				CredentialKind: authctx.CredentialStaffSession,
				CredentialID:   "sess-not-machine",
				ActorID:        uuid.NewV7(),
				IsBreakGlass:   true,
			},
			in: spoofed(),
			want: map[string]any{
				"credential_kind": string(authctx.CredentialStaffSession),
				"is_break_glass":  true,
				"scope":           "read",
			},
			absent: []string{"credential_id", "act_on_behalf_of"},
		},
		{
			name: "empty_auth_context_strips_spoofed_keys",
			ac:   authctx.AuthContext{},
			in:   spoofed(),
			want: map[string]any{
				"scope": "read",
			},
			absent: []string{"credential_kind", "credential_id", "is_break_glass", "act_on_behalf_of"},
		},
		{
			name: "spoofed_break_glass_true_removed_for_normal_session",
			ac: authctx.AuthContext{
				Plane:          authctx.PlaneStaff,
				CredentialKind: authctx.CredentialStaffSession,
				ActorID:        uuid.NewV7(),
			},
			in: map[string]any{"is_break_glass": true, "act_on_behalf_of": "lark:ou_x"},
			want: map[string]any{
				"credential_kind": string(authctx.CredentialStaffSession),
			},
			absent: []string{"is_break_glass", "act_on_behalf_of", "credential_id"},
		},
		{
			name:    "nil_metadata_without_provenance_stays_nil",
			ac:      authctx.AuthContext{},
			in:      nil,
			wantNil: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			before := maps.Clone(tc.in)
			got := authctx.EnrichStaffAuditMetadata(tc.ac, tc.in)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("EnrichStaffAuditMetadata() = %+v, want nil", got)
				}
				return
			}
			for k, v := range before {
				if tc.in[k] != v {
					t.Fatalf("EnrichStaffAuditMetadata mutated input key %q: got %v, want %v", k, tc.in[k], v)
				}
			}
			for k, want := range tc.want {
				if got[k] != want {
					t.Fatalf("metadata[%q] = %v, want %v (full: %+v)", k, got[k], want, got)
				}
			}
			for _, k := range tc.absent {
				if v, exists := got[k]; exists {
					t.Fatalf("metadata[%q] = %v, want key removed (full: %+v)", k, v, got)
				}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("metadata has %d keys, want %d (full: %+v)", len(got), len(tc.want), got)
			}
		})
	}
}
