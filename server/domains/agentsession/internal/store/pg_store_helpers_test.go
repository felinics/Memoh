package store

import (
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestSettingsControlReceipt(t *testing.T) {
	t.Parallel()
	const source = "control:switch"
	settings := CommitInput{Payload: domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "next",
	}}
	invalid := CommitInput{Payload: domain.ContinuationInvalidPayload{Reason: "configuration changed"}}
	resume := CommitInput{Payload: domain.ResumePayload{Reason: domain.ResumeReasonUserRequest}}
	initial := settings
	initial.SourceEventID = "settings:first"
	message := CommitInput{SourceEventID: "first", Payload: domain.UserMessagePayload{
		Parts: []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "hello"}},
	}}
	st := New()
	control := st.WithControl(source)
	for _, tc := range []struct {
		name   string
		store  *Store
		inputs []CommitInput
		want   []string
	}{
		{"settings only", control, []CommitInput{settings}, []string{source}},
		{"invalidate continuation", control, []CommitInput{settings, invalid}, []string{source, source + ":1"}},
		{"resume", control, []CommitInput{settings, resume}, []string{source, source + ":1"}},
		{"invalidation alone", control, []CommitInput{invalid}, []string{""}},
		{"initial settings", st, []CommitInput{settings}, []string{""}},
		{"initial message", control, []CommitInput{initial, message}, []string{"settings:first", "first"}},
	} {
		batch, err := encodeCommitInputs(tc.store.controlInputs(tc.inputs))
		if err != nil || !slices.Equal(batch.sourceEventIDs, tc.want) {
			t.Errorf("%s: source IDs = %q, %v; want %q", tc.name, batch.sourceEventIDs, err, tc.want)
		}
	}
}
