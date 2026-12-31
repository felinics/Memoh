package llmprovider

import (
	"context"
	"errors"
	"slices"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

type windowBinding struct {
	llm.BoundModel
	profile llm.ModelProfile
}

func TestRetryDecisionAndPageLaws(t *testing.T) {
	t.Parallel()
	group := func(index int64, parts ...domain.CommitPayload) []domain.CommitRecord {
		rows := make([]domain.CommitRecord, len(parts))
		for i, p := range parts {
			rows[i] = domain.CommitRecord{CommitIndex: index, PartIndex: int32(i), CommitType: p.CommitType(), Payload: p}
		}
		return rows
	}
	point := domain.CompactionHandoffPayload{Prefix: &domain.TrimCompactionPrefix{}}
	resume := domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}
	summary := domain.CompactionSummaryPayload{}
	log := domain.ProviderRequestLogPayload{}
	retry := domain.RetryLogPayload{Attempt: 1}
	manual := group(8, point, resume)
	manual[1].SourceEventID = "control:manual:1"
	legacyManual := group(8, summary, resume, log)
	legacyManual[2].SourceEventID = "control:manual:2"

	transparent := [][]domain.CommitRecord{
		group(8, point, resume),
		group(8, summary, domain.ResumePayload{}, log),
		group(8, domain.ResumePayload{Reason: domain.ResumeReasonRecovery}),
		group(8, domain.RetryLogPayload{Attempt: 1, RecoveryScope: "compact"}),
		group(8, domain.ProgressNotePayload{}),
		group(8, domain.ContinuationInvalidPayload{}),
	}
	resets := [][]domain.CommitRecord{
		manual,
		legacyManual,
		group(8, domain.CompactionHandoffPayload{}, resume),
		group(8, point, resume, domain.DiagnosticLogPayload{}),
		group(8, point, resume, domain.ProgressNotePayload{}),
		group(8, domain.LlmSettingsSnapshotPayload{}, point, resume),
		group(8, resume, point),
		group(8, summary, resume),
		group(8, resume),
		group(8, log),
		group(8, retry, domain.UserMessagePayload{}),
		group(8, domain.CompletedFailurePayload{}, retry),
		group(8, domain.CompletedToolPayload{}),
		group(8, domain.ExecutionUpdatedPayload{}),
	}
	hasCheckpoint := func(g []domain.CommitRecord) bool {
		return slices.ContainsFunc(g, func(r domain.CommitRecord) bool { return r.CommitType == domain.CommitTypeCompactionPoint })
	}
	var s step
	// Transparent groups leave the decision undecided and never override an older spent backoff;
	// resetting groups decide a fresh budget even after a spent backoff.
	for _, g := range transparent {
		if count, reset := retryGroupCount(g); count != 0 || reset {
			t.Fatalf("transparent group %+v returned (%d,%t)", g, count, reset)
		}
		if !hasCheckpoint(g) {
			if count, stopped, err := s.retryPageCount(t.Context(), nil, append(group(2, retry), g...)); err != nil || count != 1 || stopped {
				t.Fatalf("transparent group %+v masked spent backoff: (%d,%t,%v)", g, count, stopped, err)
			}
		}
	}
	for _, g := range resets {
		if count, reset := retryGroupCount(g); count != 0 || !reset {
			t.Fatalf("resetting group %+v gave (%d,%t), want (0,true)", g, count, reset)
		}
		if !hasCheckpoint(g) {
			if count, stopped, err := s.retryPageCount(t.Context(), nil, append(group(2, retry), g...)); err != nil || count != 0 || !stopped {
				t.Fatalf("resetting group %+v failed to reset spent backoff: (%d,%t,%v)", g, count, stopped, err)
			}
		}
	}
	if count, reset := retryGroupCount(group(8, retry, retry)); count != 2 || reset {
		t.Fatalf("repeated backoff logs must accumulate count, got (%d,%t)", count, reset)
	}
}

func (b *windowBinding) Profile() llm.ModelProfile { return b.profile }

func (b *windowBinding) BindModel(_ context.Context, _ uuid.UUID, _ llm.ProviderID, model string) (llm.BoundModel, error) {
	if b.profile.Model.ID != model {
		panic("unexpected model binding")
	}
	bound := *b
	return &bound, nil
}

func TestRebindChecksExecutionWindow(t *testing.T) {
	t.Parallel()
	newStep := func(b *windowBinding) step {
		return step{
			Owner:    &agentcore.Turn{Models: b},
			Settings: domain.LlmSettingsSnapshotPayload{Protocol: b.profile.Protocol, Model: b.profile.Model.ID},
		}
	}
	for _, bad := range []llm.ModelSpec{
		{ID: "main", ContextWindow: new(int64(-1))},
		{ID: "main", ContextWindow: new(int64(0))},
		{ID: "main", InputTokenLimit: new(int64(-1))},
		{ID: "main", InputTokenLimit: new(int64(0))},
		{ID: "main", EffectiveContextWindowPercent: new(int32(0))},
		{ID: "main", EffectiveContextWindowPercent: new(int32(101))},
		{ID: "main", AutoCompactionTokenLimit: new(int64(0))},
		{ID: "main", AutoCompactionTokenLimit: new(int64(-5))},
	} {
		b := &windowBinding{profile: llm.ModelProfile{
			Protocol: llm.ProtocolResponses, EndpointDigest: "route", Model: bad,
		}}
		s := newStep(b)
		if _, err := s.bind(t.Context()); err == nil {
			t.Fatalf("accepted ineligible model spec: %+v", bad)
		}
	}
	for _, good := range []llm.ModelSpec{
		{ID: "main"},
		{ID: "main", ContextWindow: new(int64(128000))},
		{ID: "main", InputTokenLimit: new(int64(64000))},
		{ID: "main", ContextWindow: new(int64(256000)), EffectiveContextWindowPercent: new(int32(1)), AutoCompactionTokenLimit: new(int64(1000))},
		{ID: "main", ContextWindow: new(int64(256000)), EffectiveContextWindowPercent: new(int32(100))},
	} {
		b := &windowBinding{profile: llm.ModelProfile{
			Protocol: llm.ProtocolResponses, EndpointDigest: "route", Model: good,
		}}
		s := newStep(b)
		if _, err := s.bind(t.Context()); err != nil {
			t.Fatalf("rejected eligible model spec %+v: %v", good, err)
		}
	}

	base := llm.ModelSpec{
		ID:                            "main",
		DisplayName:                   "Main Model",
		ContextWindow:                 new(int64(256000)),
		InputTokenLimit:               new(int64(128000)),
		MaxOutputTokens:               new(int64(16384)),
		EffectiveContextWindowPercent: new(int32(90)),
		AutoCompactionTokenLimit:      new(int64(100000)),
		SupportsTools:                 new(true),
		SupportsReasoning:             new(true),
		SupportsVision:                new(false),
		Effort: &llm.ModelEffort{
			SupportedLevels: []llm.ReasoningEffort{llm.ReasoningEffortLow, llm.ReasoningEffortHigh},
			DefaultLevel:    llm.ReasoningEffortHigh,
		},
		ServiceTiers: []llm.ServiceTier{llm.ServiceTierPriority},
	}
	b := &windowBinding{profile: llm.ModelProfile{
		Protocol: llm.ProtocolResponses, EndpointDigest: "route", Model: base.Clone(),
	}}
	s := newStep(b)
	if _, err := s.bind(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Rebind with freshly allocated pointers and a new cosmetic DisplayName must succeed.
	reboundModel := base.Clone()
	reboundModel.DisplayName = "Main Model (Renamed)"
	b.profile.Model = reboundModel
	bound, err := s.bind(t.Context())
	if err != nil {
		t.Fatalf("rejected cosmetically renamed rebind: %v", err)
	}
	// Updating the catalog entry or mutating its pointee after bind must not mutate the bound step profile.
	b.profile.Model.ContextWindow = new(int64(500000))
	if log := s.requestLog(bound.Profile(), llm.StreamResult{}, s.digest); *log.ContextWindowTokens != 256000 || *s.profile.Model.ContextWindow != 256000 {
		t.Fatalf("dispatch must use the rebound profile, not the latest catalog: step=%d log=%d", *s.profile.Model.ContextWindow, *log.ContextWindowTokens)
	}
	*bound.Profile().Model.ContextWindow = 777000
	if *s.profile.Model.ContextWindow != 256000 {
		t.Fatalf("step profile was not isolated from pointee mutation: %d", *s.profile.Model.ContextWindow)
	}

	// Every execution-relevant model drift must fail rebind with precondition error.
	driftCases := []struct {
		name   string
		mutate func(*llm.ModelSpec)
	}{
		{"context_window", func(m *llm.ModelSpec) { m.ContextWindow = new(int64(512000)) }},
		{"context_window_cleared", func(m *llm.ModelSpec) { m.ContextWindow = nil }},
		{"input_token_limit", func(m *llm.ModelSpec) { m.InputTokenLimit = new(int64(64000)) }},
		{"input_token_limit_cleared", func(m *llm.ModelSpec) { m.InputTokenLimit = nil }},
		{"max_output_tokens", func(m *llm.ModelSpec) { m.MaxOutputTokens = new(int64(8192)) }},
		{"effective_context_window_percent", func(m *llm.ModelSpec) { m.EffectiveContextWindowPercent = new(int32(80)) }},
		{"auto_compaction_token_limit", func(m *llm.ModelSpec) { m.AutoCompactionTokenLimit = new(int64(90000)) }},
		{"supports_tools", func(m *llm.ModelSpec) { m.SupportsTools = new(false) }},
		{"supports_reasoning", func(m *llm.ModelSpec) { m.SupportsReasoning = new(false) }},
		{"supports_vision", func(m *llm.ModelSpec) { m.SupportsVision = new(true) }},
		{"effort_default", func(m *llm.ModelSpec) { m.Effort.DefaultLevel = llm.ReasoningEffortLow }},
		{"effort_levels", func(m *llm.ModelSpec) { m.Effort.SupportedLevels = []llm.ReasoningEffort{llm.ReasoningEffortHigh} }},
		{"effort_cleared", func(m *llm.ModelSpec) { m.Effort = nil }},
		{"service_tiers", func(m *llm.ModelSpec) { m.ServiceTiers = []llm.ServiceTier{llm.ServiceTierFlex} }},
	}
	for _, tc := range driftCases {
		drifted := base.Clone()
		tc.mutate(&drifted)
		b.profile.Model = drifted
		if _, bindErr := s.bind(t.Context()); bindErr == nil {
			t.Fatalf("accepted execution model drift on %s", tc.name)
		} else if ae, ok := errors.AsType[*apperr.Error](bindErr); !ok || ae.Kind != apperr.KindPrecondition || ae.Code != public.CodeInvalidInput {
			t.Fatalf("drift %s returned unexpected error: %v", tc.name, bindErr)
		}
		if !SameExecutionModel(s.profile.Model, base) {
			t.Fatalf("failed rebind on %s mutated step profile", tc.name)
		}
	}

	b.profile.Model = base.Clone()
	b.profile.EndpointDigest = "another route"
	if _, err := s.bind(t.Context()); err == nil {
		t.Fatal("accepted an endpoint change during retry")
	}
}

func TestRejectedDispatchRequiresCertainEmptyResponse(t *testing.T) {
	t.Parallel()
	for _, canceled := range []bool{false, true} {
		for _, uncertain := range []bool{false, true} {
			for _, started := range []bool{false, true} {
				for _, coordErr := range []error{nil, domain.ErrDispatchCheckFailed, domain.ErrDispatchYielded} {
					ctx, cancel := context.WithCancel(t.Context())
					if canceled {
						cancel()
					} else {
						defer cancel()
					}
					var out output
					if started {
						if err := out.accept(llm.TextDeltaEvent{}); err != nil {
							t.Fatal(err)
						}
					}
					pe := &llm.ProtocolError{ContextWindowExceeded: true, OutcomeUncertain: uncertain}
					var err error = pe
					if coordErr != nil {
						err = errors.Join(coordErr, pe)
					}
					got := providerRejection(ctx, err)
					wantRejected := !canceled && !uncertain && coordErr == nil
					if (got != nil) != wantRejected || (got != nil && got != pe) {
						t.Fatalf("canceled=%t uncertain=%t started=%t coord=%v: providerRejection=(%p), want %t", canceled, uncertain, started, coordErr, got, wantRejected)
					}
					ok := !out.started && got != nil
					want := wantRejected && !started
					if ok != want {
						t.Fatalf("canceled=%t uncertain=%t started=%t coord=%v: ok=%t, want %t", canceled, uncertain, started, coordErr, ok, want)
					}
				}
			}
		}
	}
}
