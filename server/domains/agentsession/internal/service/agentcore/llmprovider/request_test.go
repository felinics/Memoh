package llmprovider

import (
	"context"
	"errors"
	"slices"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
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
	b := &windowBinding{profile: llm.ModelProfile{
		Protocol: llm.ProtocolResponses, EndpointDigest: "route",
		Model: llm.ModelSpec{ID: "main", ContextWindow: new(int64(1000000))},
	}}
	s := step{
		Owner:    &agentcore.Turn{Models: b},
		Settings: domain.LlmSettingsSnapshotPayload{Protocol: b.profile.Protocol, Model: b.profile.Model.ID},
	}
	if _, err := s.bind(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, window := range []*int64{new(int64(-1)), new(int64(0))} {
		b.profile.Model.ContextWindow = window
		if _, err := s.bind(t.Context()); err == nil {
			t.Fatalf("accepted ineligible rebind: %v", window)
		}
	}
	for _, window := range []*int64{nil, new(int64(128000)), new(int64(255999))} {
		b.profile.Model.ContextWindow = window
		if _, err := s.bind(t.Context()); err != nil {
			t.Fatalf("rejected eligible rebind %v: %v", window, err)
		}
	}
	b.profile.Model.ContextWindow = new(int64(256000))
	bound, err := s.bind(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b.profile.Model.ContextWindow = new(int64(500000))
	if log := s.requestLog(bound.Profile(), llm.StreamResult{}, s.digest); *log.ContextWindowTokens != 256000 || *s.profile.Model.ContextWindow != 256000 {
		t.Fatal("dispatch must use the rebound profile, not the initial or latest catalog")
	}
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
