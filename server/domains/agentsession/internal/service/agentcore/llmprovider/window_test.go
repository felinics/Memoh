package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

type windowResolver struct{ err error }

func (r windowResolver) BindModel(context.Context, uuid.UUID, llm.ProviderID, string) (llm.BoundModel, error) {
	return nil, r.err
}

func TestPreCompactReusesFullHistory(t *testing.T) {
	t.Parallel()
	stop := errors.New("stop before dispatch")
	s := step{
		Owner:    &agentcore.Turn{Models: windowResolver{err: stop}},
		Settings: domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses, Model: "main"},
		profile: llm.ModelProfile{
			Protocol: llm.ProtocolResponses, Model: llm.ModelSpec{ID: "main", ContextWindow: new(int64(16))},
			Compaction: llm.CompactionStrategy{SummaryModel: "summary"},
		},
	}
	// The fixed head has already been read. No database is available for a second pass.
	history := windowHistory{records: []domain.CommitRecord{
		{CommitIndex: 1, Payload: domain.AssistantFinalPayload{Parts: []domain.MessagePart{
			{Type: domain.MessagePartTypeText, Text: strings.Repeat("done", 32)},
		}}},
		{CommitIndex: 2, Payload: domain.UserMessagePayload{Parts: []domain.MessagePart{{Type: domain.MessagePartTypeImage, StorageKey: "photo"}}}},
		{CommitIndex: 3, Payload: domain.ProgressNotePayload{Message: "saved"}},
	}}
	s.Session.HeadCommitIndex = 3
	s.Owner.Spec.ResolveMedia = func(context.Context, uuid.UUID, []string) (map[string]string, error) {
		return map[string]string{"photo": "https://example.com/temporary"}, nil
	}
	if err := s.resolveMedia(t.Context(), history.records, &history.media); err != nil {
		t.Fatal(err)
	}
	input, err := s.requestInput(t.Context(), &history)
	if err != nil || len(input.items) != 2 || input.pending() != 1 {
		t.Fatalf("ordinary replay: %+v, %v", input, err)
	}
	if _, err = s.preCompact(t.Context(), nil, input, &history); !errors.Is(err, stop) {
		t.Fatalf("overflow did not reach summary binding: %v", err)
	}
	w, media, err := s.compactWindow(&history)
	if err != nil || w.processed != 1 || len(w.items) != 3 || w.pending() != 1 {
		t.Fatalf("summary replay: %+v, %v", w, err)
	}
	tail, err := encodeTail(w, w.processed, media)
	if err != nil || !slices.Equal(tail.ProgressOffsets, []int{1}) || len(tail.items) != 2 ||
		!strings.Contains(string(tail.items[0]), "photo") || strings.Contains(string(tail.items[0]), "temporary") ||
		!strings.Contains(string(tail.items[1]), "saved") {
		t.Fatalf("retained media and progress: %+v, %v", tail, err)
	}
}

func TestSummaryRetainsMainModelOrigin(t *testing.T) {
	t.Parallel()
	s := step{
		Settings:   domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses, Model: "main"},
		SettingsAt: 1,
		profile: llm.ModelProfile{
			EndpointDigest: "endpoint", Protocol: llm.ProtocolResponses, Model: llm.ModelSpec{ID: "main"},
			Compaction: llm.CompactionStrategy{SummaryModel: "summary"},
		},
	}
	log := domain.CommitRecord{CommitIndex: 2, Payload: domain.ProviderRequestLogPayload{
		Protocol: llm.ProtocolResponses, Model: "summary", EndpointDigest: "endpoint",
	}}
	legacy := domain.CompactionSummaryPayload{Summary: "prior", RetainedItems: []jsontext.Value{
		jsontext.Value(`{"message":{"role":"assistant","id":"original","text":"answer"}}`),
		jsontext.Value(`{"message":{"role":"user","text":"next"}}`),
	}}
	s.Checkpoint = domain.CommitRecord{CommitIndex: 2, PartIndex: 1, Payload: legacy}
	rows, err := s.fromCheckpoint(t.Context(), nil, []domain.CommitRecord{log, s.Checkpoint})
	if err != nil || !needsCheckpointOrigin(legacy.RetainedItems[0]) {
		t.Fatalf("legacy origin fallback: %v", err)
	}
	w, media, err := s.compactWindow(&windowHistory{records: rows})
	if err != nil {
		t.Fatal(err)
	}
	tail, err := encodeTail(w, w.compacted, media)
	if err != nil || len(tail.items) != 2 {
		t.Fatalf("encode retained history: %+v, %v", tail, err)
	}
	s.Checkpoint.Payload = domain.CompactionSummaryPayload{Summary: "new", RetainedItems: tail.items}
	// A later settings change must not require a lookup for this checkpoint.
	s.SettingsAt = 3
	for _, tc := range []struct{ model, id string }{{"main", "original"}, {"summary", ""}} {
		s.Settings.Model, s.profile.Model.ID = tc.model, tc.model
		rows, err = s.fromCheckpoint(t.Context(), nil, []domain.CommitRecord{log, s.Checkpoint})
		if err != nil {
			t.Fatal(err)
		}
		input, err := s.projectWindow(replayInput{records: rows}, nil)
		if err != nil || len(input.items) != 3 {
			t.Fatalf("%s replay: %+v, %v", tc.model, input, err)
		}
		if msg, ok := input.items[1].(llm.MessageItem); !ok || msg.ID != tc.id || msg.Text != "answer" {
			t.Errorf("%s inherited the wrong origin: %+v", tc.model, input.items[1])
		}
	}
}
