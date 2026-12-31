package llmprovider

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

type remoteV2Binding struct {
	llm.BoundModel
	profile llm.ModelProfile
	calls   *int
	result  llm.RemoteCompactionResult
	err     error
}

func TestInputBudgetFormula(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		model       llm.ModelSpec
		output      int
		wantLimit   int64
		wantBounded bool
	}{
		{"both_unknown", llm.ModelSpec{}, 4096, 0, false},
		{"non_positive_unknown", llm.ModelSpec{ContextWindow: new(int64(0)), InputTokenLimit: new(int64(-1))}, 4096, 0, false},
		{"context_only_no_output", llm.ModelSpec{ContextWindow: new(int64(200000))}, 0, 200000, true},
		{"context_only_with_output", llm.ModelSpec{ContextWindow: new(int64(200000))}, 4096, 195904, true},
		{"context_only_negative_output_clamped", llm.ModelSpec{ContextWindow: new(int64(200000))}, -50, 200000, true},
		{"context_only_output_exceeds_context", llm.ModelSpec{ContextWindow: new(int64(1000))}, 4096, 0, true},
		{"input_limit_only_never_subtracts_output", llm.ModelSpec{InputTokenLimit: new(int64(128000))}, 4096, 128000, true},
		{"input_limit_only_large_output_never_subtracts", llm.ModelSpec{InputTokenLimit: new(int64(128000))}, 200000, 128000, true},
		{"both_known_input_limit_tighter", llm.ModelSpec{ContextWindow: new(int64(200000)), InputTokenLimit: new(int64(128000))}, 4096, 128000, true},
		{"both_known_context_minus_output_tighter", llm.ModelSpec{ContextWindow: new(int64(200000)), InputTokenLimit: new(int64(198000))}, 4096, 195904, true},
		{"both_known_input_exceeds_context", llm.ModelSpec{ContextWindow: new(int64(200000)), InputTokenLimit: new(int64(250000))}, 0, 200000, true},
		{"both_known_context_minus_output_clamped_zero", llm.ModelSpec{ContextWindow: new(int64(2000)), InputTokenLimit: new(int64(128000))}, 4096, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, bounded := inputBudget(tc.model, tc.output)
			if got != tc.wantLimit || bounded != tc.wantBounded {
				t.Fatalf("inputBudget = (%d, %t), want (%d, %t)", got, bounded, tc.wantLimit, tc.wantBounded)
			}
		})
	}
}

func TestScalePercentOverflowSafe(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		limit   int64
		percent int32
		want    int64
	}{
		{0, 95, 0},
		{200000, 100, 200000},
		{200000, 95, 190000},
		{199, 50, 99},
		{101, 99, 99},
		{50, 1, 0},
		{100, 1, 1},
		{math.MaxInt64, 100, math.MaxInt64},
		{math.MaxInt64, 99, (math.MaxInt64/100)*99 + ((math.MaxInt64%100)*99)/100},
		{math.MaxInt64, 95, (math.MaxInt64/100)*95 + ((math.MaxInt64%100)*95)/100},
		{math.MaxInt64, 1, (math.MaxInt64/100)*1 + ((math.MaxInt64%100)*1)/100},
	} {
		if got := scalePercent(tc.limit, tc.percent); got != tc.want {
			t.Errorf("scalePercent(%d, %d) = %d, want %d", tc.limit, tc.percent, got, tc.want)
		}
	}
}

func TestPreflightInputBudgetOverrides(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		model       llm.ModelSpec
		output      int
		wantLimit   int64
		wantBounded bool
	}{
		{
			name:        "unset_keeps_exact_hard_budget_without_implicit_factor",
			model:       llm.ModelSpec{ContextWindow: new(int64(200000))},
			output:      0,
			wantLimit:   200000,
			wantBounded: true,
		},
		{
			name:        "percent_tightens_context_window_budget",
			model:       llm.ModelSpec{ContextWindow: new(int64(200000)), EffectiveContextWindowPercent: new(int32(85))},
			output:      4096,
			wantLimit:   scalePercent(195904, 85),
			wantBounded: true,
		},
		{
			name:        "percent_tightens_input_only_budget_without_subtracting_output",
			model:       llm.ModelSpec{InputTokenLimit: new(int64(128000)), EffectiveContextWindowPercent: new(int32(80))},
			output:      4096,
			wantLimit:   102400,
			wantBounded: true,
		},
		{
			name:        "percent_100_matches_hard_budget",
			model:       llm.ModelSpec{ContextWindow: new(int64(200000)), InputTokenLimit: new(int64(128000)), EffectiveContextWindowPercent: new(int32(100))},
			output:      4096,
			wantLimit:   128000,
			wantBounded: true,
		},
		{
			name:        "auto_compaction_limit_tightens_hard_budget",
			model:       llm.ModelSpec{ContextWindow: new(int64(200000)), AutoCompactionTokenLimit: new(int64(120000))},
			output:      0,
			wantLimit:   120000,
			wantBounded: true,
		},
		{
			name:        "auto_compaction_limit_never_loosens_hard_budget",
			model:       llm.ModelSpec{ContextWindow: new(int64(200000)), InputTokenLimit: new(int64(100000)), AutoCompactionTokenLimit: new(int64(180000))},
			output:      0,
			wantLimit:   100000,
			wantBounded: true,
		},
		{
			name:        "both_overrides_take_tighter_token_limit",
			model:       llm.ModelSpec{ContextWindow: new(int64(200000)), EffectiveContextWindowPercent: new(int32(90)), AutoCompactionTokenLimit: new(int64(150000))},
			output:      0,
			wantLimit:   150000,
			wantBounded: true,
		},
		{
			name:        "both_overrides_take_tighter_percent",
			model:       llm.ModelSpec{ContextWindow: new(int64(200000)), EffectiveContextWindowPercent: new(int32(70)), AutoCompactionTokenLimit: new(int64(150000))},
			output:      0,
			wantLimit:   140000,
			wantBounded: true,
		},
		{
			name:        "percent_on_unbounded_model_remains_unbounded",
			model:       llm.ModelSpec{EffectiveContextWindowPercent: new(int32(80))},
			output:      0,
			wantLimit:   0,
			wantBounded: false,
		},
		{
			name:        "auto_compaction_limit_on_unbounded_model_bounds_preflight",
			model:       llm.ModelSpec{AutoCompactionTokenLimit: new(int64(90000))},
			output:      4096,
			wantLimit:   90000,
			wantBounded: true,
		},
		{
			name:        "invalid_percent_ignored_defensively",
			model:       llm.ModelSpec{ContextWindow: new(int64(200000)), EffectiveContextWindowPercent: new(int32(150))},
			output:      0,
			wantLimit:   200000,
			wantBounded: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, bounded := preflightInputBudget(tc.model, tc.output)
			if got != tc.wantLimit || bounded != tc.wantBounded {
				t.Fatalf("preflightInputBudget = (%d, %t), want (%d, %t)", got, bounded, tc.wantLimit, tc.wantBounded)
			}
		})
	}
}

func TestInputTokenLimitConsumptionAcrossBudgetPaths(t *testing.T) {
	t.Parallel()
	// Input-only Messages model must never subtract reserved output tokens from InputTokenLimit,
	// and requestLog must keep ContextWindowTokens nil rather than substituting InputTokenLimit.
	s := switchStep()
	s.Settings.Protocol = llm.ProtocolMessages
	s.profile.Protocol = llm.ProtocolMessages
	s.profile.Capabilities = llm.CapabilitiesFor(llm.MessagesConfig{})
	s.profile.Model = llm.ModelSpec{
		ID:              "main",
		InputTokenLimit: new(int64(32768)),
		MaxOutputTokens: new(int64(4096)),
	}
	if log := s.requestLog(s.profile, llm.StreamResult{Model: "main"}, s.digest); log.ContextWindowTokens != nil {
		t.Fatalf("ContextWindowTokens substituted InputTokenLimit: %v", *log.ContextWindowTokens)
	}
	limit, bounded, err := s.inputLimit()
	if err != nil || !bounded || limit != 32768 {
		t.Fatalf("input-only Messages inputLimit = (%d, %t, %v), want (32768, true, nil)", limit, bounded, err)
	}

	// When both ContextWindow and InputTokenLimit are set, ContextWindowTokens reports ContextWindow
	// while the input budget uses min(InputTokenLimit, max(0, ContextWindow - R)).
	s.profile.Model.ContextWindow = new(int64(200000))
	if log := s.requestLog(s.profile, llm.StreamResult{Model: "main"}, s.digest); log.ContextWindowTokens == nil || *log.ContextWindowTokens != 200000 {
		t.Fatalf("ContextWindowTokens = %v, want 200000", log.ContextWindowTokens)
	}
	if limit, bounded, err = s.inputLimit(); err != nil || !bounded || limit != 32768 {
		t.Fatalf("dual-limit inputLimit = (%d, %t, %v), want (32768, true, nil)", limit, bounded, err)
	}

	// Test switch checkWindowBudget, checkSwitchWindow, and fitReplacement exact boundary on input-only Messages.
	s.profile.Model.ContextWindow = nil
	rows := appendReplayGroup(t, appendReplayGroup(t, nil,
		domain.UserMessagePayload{Parts: replayText("past")}),
		domain.AssistantFinalPayload{Parts: replayText("done")}, domain.CompletedSuccessPayload{},
		s.requestLog(s.profile, llm.StreamResult{Model: "main"}, s.digest))
	rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText("active")})
	s.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
	w, _, err := s.assembleWindow(replayInput{records: rows})
	if err != nil {
		t.Fatal(err)
	}
	resumed := s.withResumePrompt(w)
	exactCost := estimateItems(resumed.items)

	// At InputTokenLimit == exactCost, remaining is 0 -> exceeds hard input budget.
	s.profile.Model.InputTokenLimit = new(exactCost)
	if err = s.checkWindowBudget(resumed); err == nil {
		t.Fatal("checkWindowBudget accepted zero remaining input budget")
	} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeContextWindowExceeded {
		t.Fatalf("checkWindowBudget unexpected error: %v", err)
	}
	if err = s.checkSwitchWindow(w); err == nil {
		t.Fatal("checkSwitchWindow accepted zero remaining input budget")
	}

	// At InputTokenLimit == exactCost+1 (still well below MaxOutputTokens=4096), input-only model fits!
	s.profile.Model.InputTokenLimit = new(exactCost + 1)
	if err = s.checkWindowBudget(resumed); err != nil {
		t.Fatalf("checkWindowBudget wrongly subtracted output reserve from input-only limit: %v", err)
	}
	if err = s.checkSwitchWindow(w); err != nil {
		t.Fatalf("checkSwitchWindow wrongly subtracted output reserve from input-only limit: %v", err)
	}

	// Same exact boundary applies to fitReplacement for manual/switch handoff compaction.
	p := freshHandoff(t, s, rows)
	cpRows := appendReplayGroup(t, rows, p)[len(rows):]
	hw, _, err := s.assembleWindow(replayInput{records: cpRows})
	if err != nil {
		t.Fatal(err)
	}
	handoffCost := estimateItems(s.withResumePrompt(hw).items)
	s.profile.Model.InputTokenLimit = new(handoffCost)
	if _, err = s.fitReplacement(t.Context(), &trimPlan{point: p}, replaceRule{}); err == nil {
		t.Fatal("fitReplacement accepted zero remaining input-only budget")
	} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeContextWindowExceeded {
		t.Fatalf("fitReplacement unexpected error: %v", err)
	}
	s.profile.Model.InputTokenLimit = new(handoffCost + 1)
	if _, err = s.fitReplacement(t.Context(), &trimPlan{point: p}, replaceRule{}); err != nil {
		t.Fatalf("fitReplacement rejected input-only budget with 1 remaining token: %v", err)
	}
}

func TestPreflightOverridesTightenOnlyAutoCompactionNotSwitchOrManualCompact(t *testing.T) {
	t.Parallel()
	s := switchStep()
	s.profile.Compaction.Mode = llm.CompactionStrategyAuto
	s.profile.Model = llm.ModelSpec{
		ID:                            "main",
		ContextWindow:                 new(int64(200000)),
		EffectiveContextWindowPercent: new(int32(50)), // 100000
		AutoCompactionTokenLimit:      new(int64(80000)),
	}
	// Build a window whose estimated size is between the preflight threshold (80k) and hard limit (200k).
	// Closed history is large text (~90k tokens = 300k bytes), active message is small.
	rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText(strings.Repeat("a", 300000))})
	rows = appendReplayGroup(t, rows, domain.AssistantFinalPayload{Parts: replayText("done")}, domain.CompletedSuccessPayload{})
	rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText("next")})
	s.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
	w, _, err := s.assembleWindow(replayInput{records: rows})
	if err != nil {
		t.Fatal(err)
	}
	resumed := s.withResumePrompt(w)
	cost := estimateItems(resumed.items)
	if cost <= 80000 || cost >= 200000 {
		t.Fatalf("test window cost %d not in (80000, 200000)", cost)
	}

	// Hard window and model switch MUST still fit (unaffected by preflight overrides).
	if fits, fitErr := s.fitsWindow(resumed); fitErr != nil || !fits {
		t.Fatalf("hard fitsWindow narrowed by preflight overrides: fits=%t err=%v", fits, fitErr)
	}
	if switchErr := s.checkWindowBudget(resumed); switchErr != nil {
		t.Fatalf("checkWindowBudget narrowed by preflight overrides: %v", switchErr)
	}
	if cp, cpErr := replayTarget(s, rows).Checkpoint(t.Context(), false, nil, s.Session.HeadCommitIndex); cpErr != nil || cp != (store.CommitInput{}) {
		t.Fatalf("model switch forced unnecessary checkpoint under preflight override: %+v, %v", cp, cpErr)
	}

	// Manual compaction fitReplacement MUST also keep the 200k hard limit (not 80k).
	plan, err := s.planTrim(t.Context(), rows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.fitReplacement(t.Context(), &plan, replaceRule{policy: shrinkNone}); err != nil {
		t.Fatalf("manual compaction fitReplacement failed under preflight override: %v", err)
	}

	// Auto-compaction preflight MUST see the tightened 80k threshold.
	if fits, preErr := s.fitsPreflightWindow(resumed); preErr != nil || fits {
		t.Fatalf("fitsPreflightWindow ignored AutoCompactionTokenLimit=80000: fits=%t err=%v", fits, preErr)
	}
	tx := &forbidReadTx{}
	s.Owner.Tx = tx
	if _, preErr := s.preflightWindow(t.Context(), resumed, &windowHistory{records: rows}); preErr == nil || tx.reads == 0 {
		t.Fatalf("preflightWindow did not invoke autoCompact under AutoCompactionTokenLimit=80000: reads=%d err=%v", tx.reads, preErr)
	}
	s.Owner.Tx = nil

	// Clearing AutoCompactionTokenLimit leaves EffectiveContextWindowPercent=50 (100k), so 90k fits.
	s.profile.Model.AutoCompactionTokenLimit = nil
	if fits, preErr := s.fitsPreflightWindow(resumed); preErr != nil || !fits {
		t.Fatalf("fitsPreflightWindow should fit 90k under 50%% of 200k (100k): fits=%t err=%v", fits, preErr)
	}
	tx.reads = 0
	s.Owner.Tx = tx
	if idx, preErr := s.preflightWindow(t.Context(), resumed, &windowHistory{records: rows}); preErr != nil || idx != 0 || tx.reads != 0 {
		t.Fatalf("preflightWindow unexpectedly compacted under 50%% (100k): idx=%d reads=%d err=%v", idx, tx.reads, preErr)
	}
	s.Owner.Tx = nil
	// Tightening percent to 40% (80k) must trigger preflight.
	s.profile.Model.EffectiveContextWindowPercent = new(int32(40))
	if fits, preErr := s.fitsPreflightWindow(resumed); preErr != nil || fits {
		t.Fatalf("fitsPreflightWindow ignored EffectiveContextWindowPercent=40: fits=%t err=%v", fits, preErr)
	}

	// Without overrides, even 199999/200000 must NOT trigger implicit 95%/90% preflight.
	s.profile.Model.EffectiveContextWindowPercent = nil
	s.profile.Model.ContextWindow = new(cost + 1)
	if fits, preErr := s.fitsPreflightWindow(resumed); preErr != nil || !fits {
		t.Fatalf("unset overrides applied implicit tightening at remaining=1: fits=%t err=%v", fits, preErr)
	}

	// CompactionStrategyDisabled skips preflight even when overrides are configured and exceeded.
	s.profile.Model.AutoCompactionTokenLimit = new(int64(1000))
	s.profile.Compaction.Mode = llm.CompactionStrategyDisabled
	if idx, preErr := s.preflightWindow(t.Context(), resumed, &windowHistory{records: rows}); preErr != nil || idx != 0 {
		t.Fatalf("disabled compaction triggered preflight: idx=%d err=%v", idx, preErr)
	}

	// Unbounded hard model (C=nil, I=nil) with explicit AutoCompactionTokenLimit bounds preflight
	// without adding a hard limit to fitReplacement or model switch.
	unbounded := switchStep()
	unbounded.profile.Compaction.Mode = llm.CompactionStrategyAuto
	unbounded.profile.Model = llm.ModelSpec{
		ID:                       "main",
		AutoCompactionTokenLimit: new(cost),
	}
	if fits, fitErr := unbounded.fitsWindow(resumed); fitErr != nil || !fits {
		t.Fatalf("unbounded model with AutoCompactionTokenLimit gained a hard limit: fits=%t err=%v", fits, fitErr)
	}
	if fits, preErr := unbounded.fitsPreflightWindow(resumed); preErr != nil || fits {
		t.Fatalf("AutoCompactionTokenLimit did not trigger preflight on unbounded model: fits=%t err=%v", fits, preErr)
	}
	unbounded.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
	uPlan, err := unbounded.planTrim(t.Context(), rows)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = unbounded.fitReplacement(t.Context(), &uPlan, replaceRule{policy: shrinkNone}); err != nil {
		t.Fatalf("unbounded fitReplacement failed under AutoCompactionTokenLimit: %v", err)
	}

	// Measured usage respects tightened preflight threshold while unmetered continuation stays unbounded.
	measured := geminiStep()
	measured.profile.Model = llm.ModelSpec{
		ID:                            "main",
		ContextWindow:                 new(int64(200000)),
		EffectiveContextWindowPercent: new(int32(50)),
	}
	log := measured.requestLog(measured.profile, llm.StreamResult{
		Model: "main",
		Usage: llm.Usage{InputTokens: new(int64(99990)), OutputTokens: new(int64(10))},
	}, measured.digest)
	mRows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("q")})
	mRows = appendReplayGroup(t, mRows, domain.AssistantFinalPayload{Parts: replayText("a")}, domain.CompletedSuccessPayload{}, log)
	mRows = appendReplayGroup(t, mRows, domain.UserMessagePayload{Parts: replayText("next")})
	measured.Usage, measured.Session.HeadCommitIndex = mRows[len(mRows)-2], mRows[len(mRows)-1].CommitIndex
	mw, _, err := measured.prepareInput(t.Context(), "", &windowHistory{records: mRows})
	if err != nil {
		t.Fatal(err)
	}
	if fits, fitErr := measured.fitsWindow(mw); fitErr != nil || !fits {
		t.Fatalf("measured hard window should fit 100k under 200k: fits=%t err=%v", fits, fitErr)
	}
	if fits, preErr := measured.fitsPreflightWindow(mw); preErr != nil || fits {
		t.Fatalf("measured preflight should exceed 50%% of 200k: fits=%t err=%v", fits, preErr)
	}
	if rem, bounded, remErr := measured.remainingWindowFor(replayWindow{continuationID: "cont-1"}, measured.preflightInputLimit); remErr != nil || bounded || rem != 0 {
		t.Fatalf("unmetered continuation preflight = (%d, %t, %v), want (0, false, nil)", rem, bounded, remErr)
	}
}

func TestPlanTrimScalesByEffectiveInputBudget(t *testing.T) {
	t.Parallel()
	// Build closed history with 20k tokens of user messages (~67k bytes across 10 messages).
	var rows []domain.CommitRecord
	for range 10 {
		rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText(strings.Repeat("u", 7000))})
		rows = appendReplayGroup(t, rows, domain.AssistantFinalPayload{Parts: replayText("ok")}, domain.CompletedSuccessPayload{})
	}
	rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: replayText("latest")})

	// 256k ContextWindow with 32768 InputTokenLimit must scale trim budget down to 8192 (not 64000).
	tight := switchStep()
	tight.profile.Model = llm.ModelSpec{
		ID:              "main",
		ContextWindow:   new(int64(256000)),
		InputTokenLimit: new(int64(32768)),
	}
	tight.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
	tightPlan, err := tight.planTrim(t.Context(), rows)
	if err != nil {
		t.Fatal(err)
	}

	// Same 256k ContextWindow without InputTokenLimit gets the full 64k trim budget and retains more history.
	wide := switchStep()
	wide.profile.Model = llm.ModelSpec{
		ID:            "main",
		ContextWindow: new(int64(256000)),
	}
	wide.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
	widePlan, err := wide.planTrim(t.Context(), rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(tightPlan.point.Prefix.Items) >= len(widePlan.point.Prefix.Items) {
		t.Fatalf("InputTokenLimit did not scale planTrim budget: tight=%d wide=%d", len(tightPlan.point.Prefix.Items), len(widePlan.point.Prefix.Items))
	}

	// Preflight-only overrides must not shrink planTrim's retained history budget.
	withPreflight := switchStep()
	withPreflight.profile.Model = llm.ModelSpec{
		ID:                            "main",
		ContextWindow:                 new(int64(256000)),
		EffectiveContextWindowPercent: new(int32(10)),
		AutoCompactionTokenLimit:      new(int64(8000)),
	}
	withPreflight.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
	preflightPlan, err := withPreflight.planTrim(t.Context(), rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(preflightPlan.point.Prefix.Items) != len(widePlan.point.Prefix.Items) {
		t.Fatalf("preflight overrides altered planTrim retention: got=%d want=%d", len(preflightPlan.point.Prefix.Items), len(widePlan.point.Prefix.Items))
	}

	// Input-only Messages model with InputTokenLimit=32768 and MaxOutputTokens=16384 must not subtract R.
	msgInputOnly := switchStep()
	msgInputOnly.Settings.Protocol = llm.ProtocolMessages
	msgInputOnly.profile.Protocol = llm.ProtocolMessages
	msgInputOnly.profile.Capabilities = llm.CapabilitiesFor(llm.MessagesConfig{})
	msgInputOnly.profile.Model = llm.ModelSpec{
		ID:              "main",
		InputTokenLimit: new(int64(32768)),
		MaxOutputTokens: new(int64(16384)),
	}
	msgInputOnly.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex
	msgInputPlan, err := msgInputOnly.planTrim(t.Context(), rows)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgInputPlan.point.Prefix.Items) != len(tightPlan.point.Prefix.Items) {
		t.Fatalf("input-only Messages trim count=%d, want %d (must not subtract R)", len(msgInputPlan.point.Prefix.Items), len(tightPlan.point.Prefix.Items))
	}
}

func TestSameExecutionModelValueComparison(t *testing.T) {
	t.Parallel()
	base := llm.ModelSpec{
		ID:                            "gpt-5",
		DisplayName:                   "GPT-5",
		ContextWindow:                 new(int64(256000)),
		InputTokenLimit:               new(int64(200000)),
		MaxOutputTokens:               new(int64(32768)),
		EffectiveContextWindowPercent: new(int32(90)),
		AutoCompactionTokenLimit:      new(int64(150000)),
		SupportsTools:                 new(true),
		SupportsReasoning:             new(true),
		SupportsVision:                new(true),
		Effort: &llm.ModelEffort{
			SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh},
			DefaultLevel:    llm.ReasoningEffortHigh,
		},
		ServiceTiers: []llm.ServiceTier{llm.ServiceTierPriority, llm.ServiceTierFlex},
	}
	cloned := base.Clone()
	cloned.DisplayName = "Completely Different Label"
	if !SameExecutionModel(base, cloned) {
		t.Fatal("SameExecutionModel rejected identical values with distinct pointers and DisplayName")
	}

	// Empty vs nil slice for ServiceTiers and Effort.SupportedLevels have identical execution semantics.
	emptyA := llm.ModelSpec{ID: "m", Effort: &llm.ModelEffort{}}
	emptyB := llm.ModelSpec{ID: "m", Effort: &llm.ModelEffort{SupportedLevels: []llm.ReasoningEffort{}}, ServiceTiers: []llm.ServiceTier{}}
	if !SameExecutionModel(emptyA, emptyB) {
		t.Fatal("SameExecutionModel rejected equivalent nil and empty slices")
	}

	for _, tc := range []struct {
		name   string
		mutate func(*llm.ModelSpec)
	}{
		{"id", func(m *llm.ModelSpec) { m.ID = "gpt-5-mini" }},
		{"context_window", func(m *llm.ModelSpec) { m.ContextWindow = new(int64(128000)) }},
		{"input_token_limit", func(m *llm.ModelSpec) { m.InputTokenLimit = new(int64(100000)) }},
		{"max_output_tokens", func(m *llm.ModelSpec) { m.MaxOutputTokens = new(int64(16384)) }},
		{"effective_context_window_percent", func(m *llm.ModelSpec) { m.EffectiveContextWindowPercent = new(int32(85)) }},
		{"auto_compaction_token_limit", func(m *llm.ModelSpec) { m.AutoCompactionTokenLimit = new(int64(120000)) }},
		{"supports_tools", func(m *llm.ModelSpec) { m.SupportsTools = new(false) }},
		{"supports_reasoning", func(m *llm.ModelSpec) { m.SupportsReasoning = nil }},
		{"supports_vision", func(m *llm.ModelSpec) { m.SupportsVision = new(false) }},
		{"effort_nil", func(m *llm.ModelSpec) { m.Effort = nil }},
		{"effort_default", func(m *llm.ModelSpec) { m.Effort.DefaultLevel = llm.ReasoningEffortLow }},
		{"effort_levels_order", func(m *llm.ModelSpec) {
			m.Effort.SupportedLevels = []llm.ReasoningEffort{llm.ReasoningEffortHigh, llm.ReasoningEffortLow}
		}},
		{"service_tiers", func(m *llm.ModelSpec) { m.ServiceTiers = []llm.ServiceTier{llm.ServiceTierPriority} }},
	} {
		other := base.Clone()
		tc.mutate(&other)
		if SameExecutionModel(base, other) {
			t.Errorf("SameExecutionModel failed to detect drift on %s", tc.name)
		}
	}
}

func (b *remoteV2Binding) Profile() llm.ModelProfile { return b.profile }

func (b *remoteV2Binding) SupportsRemoteCompaction() bool { return true }

func (b *remoteV2Binding) BindModel(_ context.Context, _ uuid.UUID, _ llm.ProviderID, _ string) (llm.BoundModel, error) {
	bound := *b
	bound.profile.Model = b.profile.Model.Clone()
	return &bound, nil
}

func (b *remoteV2Binding) CompactRemoteV2(_ context.Context, _ llm.StreamRequest) (llm.RemoteCompactionResult, error) {
	*b.calls++
	return b.result, b.err
}

func TestTryRemoteCompactionV2RejectsExecutionModelDrift(t *testing.T) {
	t.Parallel()
	baseModel := llm.ModelSpec{
		ID:              "main",
		ContextWindow:   new(int64(256000)),
		InputTokenLimit: new(int64(128000)),
	}
	calls := 0
	resolver := &remoteV2Binding{
		profile: llm.ModelProfile{
			Protocol:       llm.ProtocolResponses,
			Capabilities:   llm.CapabilitiesFor(llm.ResponsesConfig{}),
			EndpointDigest: strings.Repeat("a", 64),
			Model:          baseModel.Clone(),
		},
		calls: &calls,
		result: llm.RemoteCompactionResult{
			ID:               "cmp_1",
			EncryptedContent: "enc_blob",
		},
	}
	s := &step{
		Owner: &agentcore.Turn{Models: resolver},
		Settings: domain.LlmSettingsSnapshotPayload{
			ProviderID: llm.NewProviderID(),
			Protocol:   llm.ProtocolResponses,
			Model:      "main",
		},
	}
	if _, err := s.bind(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows := appendReplayGroup(t, nil, domain.UserMessagePayload{Parts: replayText("hello")})
	s.Session.HeadCommitIndex = rows[len(rows)-1].CommitIndex

	// Execution model drift during compaction must block remote_v2 and fall back cleanly to nil.
	resolver.profile.Model.InputTokenLimit = new(int64(64000))
	if got := s.tryRemoteCompactionV2(t.Context(), rows); got != nil || calls != 0 {
		t.Fatalf("tryRemoteCompactionV2 accepted drifted execution model: got=%+v calls=%d", got, calls)
	}

	// Cosmetic DisplayName change alone still permits remote_v2 compaction.
	resolver.profile.Model = baseModel.Clone()
	resolver.profile.Model.DisplayName = "Renamed Main"
	got := s.tryRemoteCompactionV2(t.Context(), rows)
	if got == nil || got.ID != "cmp_1" || got.EncryptedContent != "enc_blob" || calls != 1 {
		t.Fatalf("tryRemoteCompactionV2 rejected cosmetically renamed model: got=%+v calls=%d", got, calls)
	}
}

func TestDispatchRejectsInvalidAndDriftedModelBudget(t *testing.T) {
	t.Parallel()
	baseModel := llm.ModelSpec{
		ID:              "main",
		ContextWindow:   new(int64(256000)),
		InputTokenLimit: new(int64(128000)),
	}
	b := &windowBinding{profile: llm.ModelProfile{
		Protocol:       llm.ProtocolResponses,
		Capabilities:   llm.CapabilitiesFor(llm.ResponsesConfig{}),
		EndpointDigest: strings.Repeat("a", 64),
		Model:          baseModel.Clone(),
	}}
	s := &step{
		Owner: &agentcore.Turn{Models: b},
		Settings: domain.LlmSettingsSnapshotPayload{
			ProviderID: llm.NewProviderID(),
			Protocol:   llm.ProtocolResponses,
			Model:      "main",
		},
	}
	if _, err := s.bind(t.Context()); err != nil {
		t.Fatal(err)
	}
	drifted := &windowBinding{profile: b.profile}
	drifted.profile.Model = baseModel.Clone()
	drifted.profile.Model.InputTokenLimit = new(int64(64000))
	if _, err := s.dispatch(t.Context(), drifted, s.streamRequest(nil, ""), &output{}, nil); err == nil {
		t.Fatal("dispatch accepted drifted bound model")
	} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPrecondition || ae.Code != public.CodeInvalidInput {
		t.Fatalf("dispatch drifted model unexpected error: %v", err)
	}

	invalid := &windowBinding{profile: b.profile}
	invalid.profile.Model = baseModel.Clone()
	invalid.profile.Model.EffectiveContextWindowPercent = new(int32(101))
	if _, err := s.dispatch(t.Context(), invalid, s.streamRequest(nil, ""), &output{}, nil); err == nil {
		t.Fatal("dispatch accepted invalid effective_context_window_percent")
	} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Code != llm.CodeProviderInvalidInput {
		t.Fatalf("dispatch invalid budget unexpected error: %v", err)
	}
}
