package llmprovider

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

func TestActiveMediaPrefersStorageAcrossWindows(t *testing.T) {
	t.Parallel()
	s := switchStep()
	s.profile.Model.SupportsVision = new(true)
	badRaw := jsontext.Value(`{"item":{"message":{"role":"user","text":"hello"}},"storage_keys":{"0":"photo"}}`)
	if _, _, err := s.projectSwitch([]domain.CommitRecord{{CommitIndex: 1, CommitType: domain.CommitTypeCompactionPoint, Payload: domain.CompactionHandoffPayload{RetainedItems: []jsontext.Value{badRaw}}}}); func() bool {
		ae, ok := errors.AsType[*apperr.Error](err)
		return !ok || ae.Kind != apperr.KindPrecondition || ae.Code != public.CodeInvalidPayload
	}() {
		t.Fatal("expected invalid payload precondition for malformed retained wrapper")
	}
	const direct = "https://example.org/direct"
	rows := appendReplayGroup(t, nil, domain.AssistantFinalPayload{Parts: replayText("done")})
	rows = appendReplayGroup(t, rows, domain.UserMessagePayload{Parts: []domain.MessagePart{
		{Type: domain.MessagePartTypeImage, Text: "caption", StorageKey: "a", URL: "https://example.org/expired"},
		{Type: domain.MessagePartTypeImage, URL: direct},
		{Type: domain.MessagePartTypeImage, StorageKey: "b", URL: "data:image/png;base64,YWJj"},
	}})
	point := freshHandoff(t, s, rows)
	calls := 0
	s.Owner.Spec.ResolveMedia = func(_ context.Context, _ uuid.UUID, keys []string) (map[string]string, error) {
		calls++
		if !slices.Equal(keys, []string{"a", "b"}) {
			t.Fatalf("resolved keys: %v", keys)
		}
		return map[string]string{"a": "https://example.org/fresh", "b": "data:image/png;base64,ZGVm"}, nil
	}
	for generation := range 2 {
		ref, err := domain.DecodeRetained(point.RetainedItems[0])
		if err != nil || len(ref.StorageKeys) != 2 || ref.StorageKeys[1] != "a" || ref.StorageKeys[3] != "b" {
			t.Fatalf("invalid stable keys: %s, %v", point.RetainedItems[0], err)
		}
		if msg, ok := ref.Item.(llm.MessageItem); !ok || len(msg.Parts) != 4 || partURL(msg.Parts[1]) != "" || partURL(msg.Parts[3]) != "" || msg.Parts[2].URL != direct {
			t.Fatalf("unexpected retained media: %s", point.RetainedItems[0])
		}
		rows = appendReplayGroup(t, rows, point, domain.ResumePayload{})
		s.Checkpoint = rows[len(rows)-2]
		window, err := s.projectResolved(t.Context(), replayInput{records: rows[len(rows)-2:]})
		if err != nil || len(window.items) == 0 || calls != generation+1 {
			t.Fatalf("replay: %v, resolver calls: %d", err, calls)
		}
		if replayed, ok := window.items[len(window.items)-1].(llm.MessageItem); !ok || len(replayed.Parts) != 4 ||
			replayed.Parts[1].URL != "https://example.org/fresh" || replayed.Parts[2].URL != direct || replayed.Parts[3].Data != "ZGVm" {
			t.Fatalf("wrong replayed parts: %#v", window.items[len(window.items)-1])
		}
		if generation == 0 {
			s.Session.HeadCommitIndex = s.Checkpoint.CommitIndex
			plan, planErr := s.planTrim(t.Context(), rows)
			if planErr != nil {
				t.Fatal(planErr)
			}
			point = plan.point
		}
	}
}

func TestACPProgressRespectsCheckpointProtocol(t *testing.T) {
	t.Parallel()
	s := switchStep()
	http, acp := s.Settings, s.Settings
	acp.Protocol = llm.ProtocolACP
	rows := []domain.CommitRecord{
		{CommitIndex: 2, Payload: domain.CompactionHandoffPayload{Summary: "prior", ThroughCommitIndex: 1}},
		{CommitIndex: 3, Payload: domain.ProgressNotePayload{Message: "http progress"}},
		{CommitIndex: 4, Payload: acp},
		{CommitIndex: 5, Payload: domain.ProgressNotePayload{Message: "device progress"}},
		{CommitIndex: 6, Payload: http},
		{CommitIndex: 7, Payload: domain.ProgressNotePayload{Message: "later progress"}},
	}
	s.markACP(rows[:4], llm.ProtocolACP, true)
	s.markACP(rows[:4], http.Protocol, true)
	if propWin, err := s.project(replayInput{records: rows[:4]}, false, nil); err != nil || len(propWin.items) != 2 || !strings.Contains(fmt.Sprint(propWin.items), "device progress") || strings.Contains(fmt.Sprint(propWin.items), "http progress") {
		t.Fatalf("proposal exposed wrong progress segment: %+v err=%v", propWin.items, err)
	}
	for _, proposed := range []bool{true, false} {
		s.markACP(rows, http.Protocol, proposed)
		w, err := s.projectResolved(t.Context(), replayInput{records: rows})
		if err != nil || len(w.items) != 2 {
			t.Fatalf("replay proposed=%t: %+v, %v", proposed, w.items, err)
		}
		if msg, ok := w.items[1].(llm.MessageItem); !ok || msg.Role != llm.RoleUser || !strings.Contains(msg.Text, "device progress") {
			t.Fatalf("missing device progress: %+v", w.items)
		}
	}
}
