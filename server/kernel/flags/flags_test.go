package flags_test

import (
	"bytes"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

func TestStoreKillSwitchEvaluationStaticLockAndExemptions(t *testing.T) {
	t.Parallel()

	reg := flags.NewRegistry()
	reg.MustRegisterKillSwitches(
		flags.KillSwitchDefinition{
			Key:             "payments.outbound.paused",
			DefaultActive:   false,
			AllowExemptions: true,
			ClientVisible:   true,
			Description:     "Pause outbound checkouts",
		},
		flags.KillSwitchDefinition{
			Key:             "provider.primary.disabled",
			DefaultActive:   false,
			AllowExemptions: false,
			ClientVisible:   false,
			Description:     "Disable primary upstream",
		},
	)

	exemptTeam := uuid.NewV7()
	regularTeam := uuid.NewV7()

	store := flags.NewStoreWithRegistry(reg, []flags.KillSwitchRule{
		{
			Key:           "payments.outbound.paused",
			Active:        true,
			ExemptTeamIDs: []uuid.UUID{exemptTeam},
		},
	}, nil, nil)

	ctx := t.Context()
	if !store.IsKillSwitchActive(ctx, "payments.outbound.paused", regularTeam) {
		t.Fatal("expected active kill switch to return true for regular team")
	}
	if store.IsKillSwitchActive(ctx, "payments.outbound.paused", exemptTeam) {
		t.Fatal("expected exempt team to bypass manually active kill switch")
	}
	if !store.IsKillSwitchEffectivelyActive("payments.outbound.paused") {
		t.Fatal("expected global effective status to be true when active")
	}

	// Static config lock must override both DB active=false and team exemptions.
	if err := reg.SetKillSwitchForcedByConfig("payments.outbound.paused", true); err != nil {
		t.Fatalf("SetKillSwitchForcedByConfig failed: %v", err)
	}
	store.ReplaceSnapshot([]flags.KillSwitchRule{
		{
			Key:           "payments.outbound.paused",
			Active:        false,
			ExemptTeamIDs: []uuid.UUID{exemptTeam},
		},
	}, nil, nil)
	if !store.IsKillSwitchActive(ctx, "payments.outbound.paused", regularTeam) {
		t.Fatal("expected static config lock to force kill switch active even when DB active=false")
	}
	if !store.IsKillSwitchActive(ctx, "payments.outbound.paused", exemptTeam) {
		t.Fatal("expected static config lock to bypass exemptions")
	}
	if !store.IsKillSwitchEffectivelyActive("payments.outbound.paused") {
		t.Fatal("expected global effective status to reflect static config lock")
	}

	// Unregistered kill switch defaults to false, and static lock rejects unknown keys.
	if store.IsKillSwitchActive(ctx, "unknown.kill.switch", regularTeam) {
		t.Fatal("expected unregistered kill switch to evaluate false")
	}
	if err := reg.SetKillSwitchForcedByConfig("unknown.kill.switch", true); !errors.Is(err, flags.ErrUnknownFlagKey) {
		t.Fatalf("expected ErrUnknownFlagKey, got %v", err)
	}
}

func TestStoreReleaseMasterDisabledOverridesAllowlistAndRollout(t *testing.T) {
	t.Parallel()

	whitelistedTeam := uuid.NewV7()
	store := flags.NewStore(nil, []flags.ReleaseRule{
		{
			Key:            "llm.streaming",
			Scope:          flags.ScopeTeam,
			Enabled:        false,
			AllowTeamIDs:   []uuid.UUID{whitelistedTeam},
			RolloutBasisPt: flags.MaxRolloutBasisPoints,
		},
	})

	ctx := t.Context()
	if got := store.IsReleaseEnabled(ctx, "llm.streaming", whitelistedTeam, true); got {
		t.Fatalf("expected disabled release flag to return false even for whitelisted team and defaultVal=true")
	}
	if got := store.IsReleaseEnabled(ctx, "unknown.flag", whitelistedTeam, true); !got {
		t.Fatalf("expected missing flag key to fall back to defaultVal=true")
	}
	if got := store.IsReleaseEnabled(ctx, "unknown.flag", whitelistedTeam, false); got {
		t.Fatalf("expected missing flag key to fall back to defaultVal=false")
	}
}

func TestStoreReleaseAllowlistAndDeterministicBucketing(t *testing.T) {
	t.Parallel()

	allowedTeam := uuid.NewV7()
	otherTeam := uuid.NewV7()
	store := flags.NewStore(nil, []flags.ReleaseRule{
		{
			Key:            "exp.enterprise_ui",
			Scope:          flags.ScopeTeam,
			Enabled:        true,
			AllowTeamIDs:   []uuid.UUID{allowedTeam},
			RolloutBasisPt: 0,
		},
		{
			Key:            "exp.alpha_planner",
			Scope:          flags.ScopeTeam,
			Enabled:        true,
			RolloutBasisPt: 5000,
		},
		{
			Key:            "exp.beta_retriever",
			Scope:          flags.ScopeTeam,
			Enabled:        true,
			RolloutBasisPt: 5000,
		},
	})

	ctx := t.Context()
	if !store.IsReleaseEnabled(ctx, "exp.enterprise_ui", allowedTeam, false) {
		t.Fatal("expected whitelisted team to evaluate true when rollout_basis_pt=0")
	}
	if store.IsReleaseEnabled(ctx, "exp.enterprise_ui", otherTeam, true) {
		t.Fatal("expected non-whitelisted team to evaluate false when rollout_basis_pt=0")
	}

	const sampleTeams = 400
	alphaHits := 0
	differing := 0
	for range sampleTeams {
		teamID := uuid.NewV7()
		first := store.IsReleaseEnabled(ctx, "exp.alpha_planner", teamID, false)
		for range 5 {
			if again := store.IsReleaseEnabled(ctx, "exp.alpha_planner", teamID, false); again != first {
				t.Fatalf("non-deterministic rollout result for team %s", teamID)
			}
		}
		if first {
			alphaHits++
		}
		if first != store.IsReleaseEnabled(ctx, "exp.beta_retriever", teamID, false) {
			differing++
		}
	}
	if alphaHits < 140 || alphaHits > 260 {
		t.Fatalf("unexpected 50%% rollout count: got %d/%d", alphaHits, sampleTeams)
	}
	if differing == 0 || differing == sampleTeams {
		t.Fatalf("expected cross-flag independent bucketing, got differing=%d/%d", differing, sampleTeams)
	}
}

func TestRegistryValidationAndIsolation(t *testing.T) {
	t.Parallel()

	reg := flags.NewRegistry()
	if err := reg.RegisterKillSwitches(flags.KillSwitchDefinition{
		Key:             "iam.team_creation.paused",
		DefaultActive:   false,
		AllowExemptions: false,
		ClientVisible:   true,
	}); err != nil {
		t.Fatalf("RegisterKillSwitches failed: %v", err)
	}
	if err := reg.RegisterReleases(flags.ReleaseDefinition{
		Key:                 "ui.new_composer",
		Scope:               flags.ScopeUser,
		DefaultEnabled:      true,
		DefaultRolloutPt:    500,
		ClientVisible:       true,
		DefaultExpiresAfter: 30 * 24 * time.Hour,
	}); err != nil {
		t.Fatalf("RegisterReleases failed: %v", err)
	}

	// Cross-namespace duplicate key must be rejected.
	if err := reg.RegisterReleases(flags.ReleaseDefinition{
		Key:                 "iam.team_creation.paused",
		Scope:               flags.ScopeTeam,
		DefaultExpiresAfter: 24 * time.Hour,
	}); !errors.Is(err, flags.ErrInvalidFlagRule) {
		t.Fatalf("expected duplicate cross-kind key error, got %v", err)
	}

	// Release without positive DefaultExpiresAfter or invalid scope must fail.
	if err := reg.RegisterReleases(flags.ReleaseDefinition{
		Key:   "bad.release",
		Scope: flags.ScopeTeam,
	}); !errors.Is(err, flags.ErrInvalidFlagRule) {
		t.Fatalf("expected missing DefaultExpiresAfter error, got %v", err)
	}
	if err := reg.RegisterReleases(flags.ReleaseDefinition{
		Key:                 "bad.scope",
		Scope:               flags.Scope("GLOBAL"),
		DefaultExpiresAfter: 24 * time.Hour,
	}); !errors.Is(err, flags.ErrInvalidFlagRule) {
		t.Fatalf("expected GLOBAL scope to be rejected for release flags, got %v", err)
	}

	// Kill switch rejecting exemptions when AllowExemptions=false.
	if _, err := reg.ValidateKillSwitchRule(flags.KillSwitchRule{
		Key:           "iam.team_creation.paused",
		Active:        true,
		ExemptTeamIDs: []uuid.UUID{uuid.NewV7()},
	}); !errors.Is(err, flags.ErrInvalidFlagRule) {
		t.Fatalf("expected exemption rejection, got %v", err)
	}

	// Unregistered keys rejected in both validators.
	if _, err := reg.ValidateKillSwitchRule(flags.KillSwitchRule{Key: "wild.unknown.ks", Active: true}); !errors.Is(err, flags.ErrUnknownFlagKey) {
		t.Fatalf("expected ErrUnknownFlagKey for kill switch, got %v", err)
	}
	if _, err := reg.ValidateReleaseRule(flags.ReleaseRule{Key: "wild.unknown.rel", Scope: flags.ScopeTeam, Enabled: true}); !errors.Is(err, flags.ErrUnknownFlagKey) {
		t.Fatalf("expected ErrUnknownFlagKey for release, got %v", err)
	}

	// Release rule without expires_at fails with structured violation.
	if _, err := reg.ValidateReleaseRule(flags.ReleaseRule{
		Key:            "ui.new_composer",
		Scope:          flags.ScopeUser,
		Enabled:        true,
		RolloutBasisPt: 1000,
	}); !errors.Is(err, flags.ErrInvalidFlagRule) {
		t.Fatalf("expected ErrInvalidFlagRule for release without expires_at, got %v", err)
	} else if ve, ok := errors.AsType[*flags.ValidationError](err); !ok || len(ve.Violations) != 1 || ve.Violations[0].Field != "expires_at" || ve.Violations[0].Code != apperr.ViolationRequired {
		t.Fatalf("expected structured expires_at violation, got %+v", ve)
	}

	// Invalid segment key returns structured ValidationError.
	if _, err := flags.ValidateSegment(flags.Segment{Key: "BAD KEY!"}); !errors.Is(err, flags.ErrInvalidSegment) {
		t.Fatalf("expected ErrInvalidSegment, got %v", err)
	}
}

func TestStoreFourTierEvaluationClientVisibleAndTelemetry(t *testing.T) {
	t.Parallel()

	reg := flags.NewRegistry()
	reg.MustRegisterKillSwitches(
		flags.KillSwitchDefinition{
			Key:           "iam.team_creation.paused",
			DefaultActive: false,
			ClientVisible: true,
		},
		flags.KillSwitchDefinition{
			Key:           "internal.gate.disabled",
			DefaultActive: true,
			ClientVisible: false,
		},
	)
	reg.MustRegisterReleases(
		flags.ReleaseDefinition{
			Key:                 "exp.team_feature",
			Scope:               flags.ScopeTeam,
			DefaultEnabled:      false,
			ClientVisible:       true,
			DefaultExpiresAfter: 7 * 24 * time.Hour,
		},
		flags.ReleaseDefinition{
			Key:                 "exp.expired_release",
			Scope:               flags.ScopeTeam,
			DefaultEnabled:      true,
			DefaultRolloutPt:    flags.MaxRolloutBasisPoints,
			ClientVisible:       true,
			DefaultExpiresAfter: 24 * time.Hour,
		},
		flags.ReleaseDefinition{
			Key:                 "exp.server_only",
			Scope:               flags.ScopeTeam,
			DefaultEnabled:      true,
			DefaultRolloutPt:    flags.MaxRolloutBasisPoints,
			ClientVisible:       false,
			DefaultExpiresAfter: 24 * time.Hour,
		},
	)

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	future := now.Add(24 * time.Hour)
	past := now.Add(-1 * time.Hour)

	blockedUser := uuid.NewV7()
	allowedUser := uuid.NewV7()
	segmentTeam := uuid.NewV7()
	blockedTeam := uuid.NewV7()
	otherTeam := uuid.NewV7()

	store := flags.NewStoreWithRegistry(
		reg,
		[]flags.KillSwitchRule{
			{Key: "iam.team_creation.paused", Active: true},
			{Key: "internal.gate.disabled", Active: true},
		},
		[]flags.ReleaseRule{
			{
				Key:            "exp.team_feature",
				Scope:          flags.ScopeTeam,
				Enabled:        true,
				Segments:       []string{"internal"},
				AllowTeamIDs:   []uuid.UUID{blockedTeam},
				BlockTeamIDs:   []uuid.UUID{blockedTeam},
				AllowUserIDs:   []uuid.UUID{allowedUser},
				BlockUserIDs:   []uuid.UUID{blockedUser},
				RolloutBasisPt: 0,
				ExpiresAt:      &future,
			},
			{
				Key:            "exp.expired_release",
				Scope:          flags.ScopeTeam,
				Enabled:        true,
				RolloutBasisPt: flags.MaxRolloutBasisPoints,
				ExpiresAt:      &past,
			},
			{
				Key:            "exp.server_only",
				Scope:          flags.ScopeTeam,
				Enabled:        true,
				RolloutBasisPt: flags.MaxRolloutBasisPoints,
				ExpiresAt:      &future,
			},
		},
		[]flags.Segment{
			{
				Key:     "internal",
				TeamIDs: []uuid.UUID{segmentTeam, blockedTeam},
				UserIDs: []uuid.UUID{blockedUser},
			},
		},
	)
	store.SetNowFunc(func() time.Time { return now })

	ctxBlockedUser := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        blockedUser,
		TeamID:         segmentTeam,
	})
	if store.IsReleaseEnabled(ctxBlockedUser, "exp.team_feature", uuid.Nil(), true) {
		t.Fatal("expected block_user_ids to beat segment match")
	}

	ctxBlockedTeam := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        allowedUser,
		TeamID:         blockedTeam,
	})
	if store.IsReleaseEnabled(ctxBlockedTeam, "exp.team_feature", uuid.Nil(), true) {
		t.Fatal("expected block_team_ids to beat allow lists")
	}

	ctxTeamKey := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialTeamAPIKey,
		ActorID:        allowedUser,
		TeamID:         otherTeam,
	})
	if store.IsReleaseEnabled(ctxTeamKey, "exp.team_feature", uuid.Nil(), true) {
		t.Fatal("expected CredentialTeamAPIKey ActorID not to be treated as UserID")
	}

	// Verify telemetry recording on WideEvent and active OTel span through production NewAllowlistExporter.
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(telemetry.NewAllowlistExporter(exporter)))
	t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })

	baseCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession,
		ActorID:        uuid.NewV7(),
		TeamID:         segmentTeam,
	})
	weCtx, we := telemetry.NewWideEvent(baseCtx)
	ctx, span := tp.Tracer("flags-test").Start(weCtx, "eval")
	if !store.IsReleaseEnabled(ctx, "exp.team_feature", uuid.Nil(), false) {
		t.Fatal("expected segment team to evaluate true")
	}
	span.End()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	we.Emit(ctx, logger, "eval_test", 200, time.Millisecond)
	if !strings.Contains(logBuf.String(), `"exp.team_feature":true`) {
		t.Fatalf("expected WideEvent flag recording, got %s", logBuf.String())
	}
	spans := exporter.GetSpans()
	if len(spans) != 1 || len(spans[0].Events) != 1 {
		t.Fatalf("expected 1 span with 1 feature_flag.evaluation event, got %+v", spans)
	}
	if !hasSpanAttr(spans[0].Events[0].Attributes, attribute.String("feature_flag.key", "exp.team_feature")) {
		t.Fatalf("missing feature_flag.key attribute in %+v", spans[0].Events[0].Attributes)
	}
	if !hasSpanAttr(spans[0].Events[0].Attributes, attribute.Bool("feature_flag.result.value", true)) {
		t.Fatalf("missing feature_flag.result.value=true attribute in %+v", spans[0].Events[0].Attributes)
	}
	if !hasSpanAttr(spans[0].Events[0].Attributes, attribute.String("feature_flag.kind", "release")) {
		t.Fatalf("missing feature_flag.kind=release attribute in %+v", spans[0].Events[0].Attributes)
	}

	// Kill switch evaluations record under kill_switches on WideEvent (not A/B flags) and stamp feature_flag.kind=kill_switch.
	ksCtx, ksWE := telemetry.NewWideEvent(baseCtx)
	ksSpanCtx, ksSpan := tp.Tracer("flags-test").Start(ksCtx, "eval-ks")
	if !store.IsKillSwitchActive(ksSpanCtx, "iam.team_creation.paused", uuid.Nil()) {
		t.Fatal("expected iam.team_creation.paused active")
	}
	ksSpan.End()
	_, ksReleaseFlags := ksWE.Snapshot()
	if len(ksReleaseFlags) != 0 {
		t.Fatalf("expected kill switch not to pollute A/B release flags, got %+v", ksReleaseFlags)
	}
	if !ksWE.SnapshotKillSwitches()["iam.team_creation.paused"] {
		t.Fatalf("expected kill switch recorded in WideEvent kill_switches, got %+v", ksWE.SnapshotKillSwitches())
	}
	allSpans := exporter.GetSpans()
	if len(allSpans) != 2 || len(allSpans[1].Events) != 1 {
		t.Fatalf("expected 2 spans with kill_switch evaluation event, got %+v", allSpans)
	}
	if !hasSpanAttr(allSpans[1].Events[0].Attributes, attribute.String("feature_flag.key", "iam.team_creation.paused")) ||
		!hasSpanAttr(allSpans[1].Events[0].Attributes, attribute.Bool("feature_flag.result.value", true)) ||
		!hasSpanAttr(allSpans[1].Events[0].Attributes, attribute.String("feature_flag.kind", "kill_switch")) {
		t.Fatalf("missing allowlisted kill_switch span event attributes in %+v", allSpans[1].Events[0].Attributes)
	}

	// EvaluateClientFlags must ONLY expose registered ClientVisible=true non-expired entries, split orthogonally.
	clientFlags := store.EvaluateClientFlags(ctx)
	if len(clientFlags.KillSwitches) != 1 || len(clientFlags.ReleaseFlags) != 1 {
		t.Fatalf("expected 1 kill switch and 1 release flag, got %+v", clientFlags)
	}
	if !clientFlags.KillSwitches["iam.team_creation.paused"] {
		t.Fatalf("expected iam.team_creation.paused=true, got %+v", clientFlags)
	}
	if !clientFlags.ReleaseFlags["exp.team_feature"] {
		t.Fatalf("expected exp.team_feature=true, got %+v", clientFlags)
	}
	if _, leaked := clientFlags.KillSwitches["internal.gate.disabled"]; leaked {
		t.Fatalf("internal kill switch leaked to client: %+v", clientFlags)
	}
	if _, leaked := clientFlags.ReleaseFlags["exp.server_only"]; leaked {
		t.Fatalf("server-only release flag leaked to client: %+v", clientFlags)
	}
	if _, leaked := clientFlags.ReleaseFlags["exp.expired_release"]; leaked {
		t.Fatalf("expired release flag leaked to client: %+v", clientFlags)
	}
}

func hasSpanAttr(attrs []attribute.KeyValue, want attribute.KeyValue) bool {
	return slices.Contains(attrs, want)
}
