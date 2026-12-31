package sessionoperator

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

func TestManagedCommitRecordProjectsSubagentEvents(t *testing.T) {
	t.Parallel()
	childID := public.NewSessionID()
	childConv := uuid.NewV7().String()
	completionEventID := "session:" + childID.String() + ":complete"

	t.Run("created omits prompt", func(t *testing.T) {
		t.Parallel()
		rec := managedCommitRecord(domain.CommitRecord{
			CommitIndex: 2, PartIndex: 0,
			CommitType: domain.CommitTypeIndexEventNoSteerSubagentCreated,
			Payload: domain.SubagentCreatedPayload{
				SubagentID:          childID,
				ChildConversationID: childConv,
				ChildName:           "reviewer",
				Role:                "audit",
				Prompt:              "secret-child-prompt",
			},
		})
		if rec == nil || rec.Event == nil {
			t.Fatalf("expected subagent_created event, got %+v", rec)
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Event.Kind != "subagent_created" || rec.Event.SubagentID != childID.String() ||
			rec.Event.ChildConversationID != childConv || rec.Event.ChildName != "reviewer" || rec.Event.Role != "audit" {
			t.Fatalf("unexpected subagent_created projection: %+v", rec.Event)
		}
		if strings.Contains(string(raw), "secret-child-prompt") {
			t.Fatalf("subagent_created leaked prompt: %s", raw)
		}
	})

	for _, tc := range []struct {
		name        string
		commitIndex int64
		outcome     domain.CompletionOutcome
		wantKind    string
		summary     string
		secret      string
		metadata    string
	}{
		{"completed omits metadata and preserves outcome and event id", 3, domain.CompletionOutcomeSuccess, "subagent_completed", "checks passed", "secret-meta", `{"internal":"secret-meta"}`},
		{"failed maps kind and preserves outcome", 4, domain.CompletionOutcomeFailure, "subagent_failed", "build failed", "secret-trace", `{"trace":"secret-trace"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := managedCommitRecord(domain.CommitRecord{
				CommitIndex: tc.commitIndex, PartIndex: 0,
				CommitType: domain.CommitTypeIndexEventSteerSubagentCompleted,
				Payload: domain.SubagentCompletedPayload{
					SubagentID:          childID,
					ChildConversationID: childConv,
					ChildName:           "reviewer",
					Outcome:             tc.outcome,
					CompletionEventID:   completionEventID,
					Summary:             tc.summary,
					Metadata:            jsontext.Value(tc.metadata),
				},
			})
			if rec == nil || rec.Event == nil {
				t.Fatalf("expected %s event, got %+v", tc.wantKind, rec)
			}
			raw, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			if rec.Event.Kind != tc.wantKind || rec.Event.Outcome != string(tc.outcome) ||
				rec.Event.CompletionEventID != completionEventID || rec.Event.Summary != tc.summary {
				t.Fatalf("unexpected %s projection: %+v", tc.wantKind, rec.Event)
			}
			if strings.Contains(string(raw), tc.secret) {
				t.Fatalf("%s leaked metadata: %s", tc.wantKind, raw)
			}
		})
	}

	t.Run("ask omits questions and preserves zero and positive expected revert clock", func(t *testing.T) {
		t.Parallel()
		for _, epoch := range []int64{0, 3} {
			rec := managedCommitRecord(domain.CommitRecord{
				CommitIndex: 5, PartIndex: 0,
				CommitType: domain.CommitTypeIndexEventSteerSubagentAsk,
				Payload: domain.SubagentAskPayload{
					SubagentID:          childID,
					ChildConversationID: childConv,
					ChildName:           "reviewer",
					AskID:               17,
					ExpectedEpoch:       epoch,
					Questions:           jsontext.Value(`[{"id":"q","question":"secret-question"}]`),
				},
			})
			if rec == nil || rec.Event == nil {
				t.Fatalf("epoch=%d: expected subagent_ask event, got %+v", epoch, rec)
			}
			raw, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			if rec.Event.Kind != "subagent_ask" || rec.Event.AskID != "17" ||
				rec.Event.ExpectedRevertClock == nil || *rec.Event.ExpectedRevertClock != epoch {
				t.Fatalf("epoch=%d: unexpected subagent_ask projection: %+v", epoch, rec.Event)
			}
			if strings.Contains(string(raw), "secret-question") {
				t.Fatalf("epoch=%d: subagent_ask leaked questions: %s", epoch, raw)
			}
			wantClock := `"expected_revert_clock":` + string('0'+byte(epoch))
			if !strings.Contains(string(raw), wantClock) {
				t.Fatalf("epoch=%d: expected %s in %s", epoch, wantClock, raw)
			}
		}
	})
}

func TestValidateManagedPartBounds(t *testing.T) {
	t.Parallel()
	valid := []op.ManagedRequest{
		{Path: managedRead},
		{Path: managedRead, From: new(int64(22)), FromPart: new(int32(0)), RevertClock: new(int64(0))},
		{Path: managedRead, To: new(int64(22)), ToPart: new(int32(5)), RevertClock: new(int64(3))},
		{Path: managedRead, From: new(int64(22)), FromPart: new(int32(2)), To: new(int64(22)), ToPart: new(int32(2)), RevertClock: new(int64(1))},
	}
	for _, req := range valid {
		if err := validateManagedPartBounds(req); err != nil {
			t.Fatalf("unexpected error for %+v: %v", req, err)
		}
	}
	invalid := []op.ManagedRequest{
		{Path: managedRead, FromPart: new(int32(0)), RevertClock: new(int64(0))},
		{Path: managedRead, ToPart: new(int32(0)), RevertClock: new(int64(0))},
		{Path: managedRead, From: new(int64(5)), FromPart: new(int32(-1)), RevertClock: new(int64(0))},
		{Path: managedRead, To: new(int64(5)), ToPart: new(int32(-1)), RevertClock: new(int64(0))},
		{Path: managedRead, From: new(int64(5)), FromPart: new(int32(0))},
		{Path: managedRead, From: new(int64(5)), FromPart: new(int32(0)), RevertClock: new(int64(0)), Count: true},
		{Path: managedUsage, From: new(int64(5)), FromPart: new(int32(0)), RevertClock: new(int64(0))},
		{Path: managedRead, From: new(int64(5)), FromPart: new(int32(3)), To: new(int64(5)), ToPart: new(int32(2)), RevertClock: new(int64(0))},
	}
	for _, req := range invalid {
		if err := validateManagedPartBounds(req); err == nil {
			t.Fatalf("expected validation error for %+v", req)
		}
	}
}

func TestModelContextWindowFromViewUsesFullProjection(t *testing.T) {
	t.Parallel()

	layered := store.ProviderView{
		ID:         llm.NewProviderID(),
		Protocol:   llm.ProtocolResponses,
		Enabled:    true,
		ModelsJSON: []byte(`[{"id":"ref-model"},{"id":"cleared-model","context_window":256000},{"id":"input-only-model","input_token_limit":64000},{"id":"disabled-model","context_window":256000}]`),
		ModelReferenceJSON: []byte(`{
			"version":1,
			"contributions":{
				"ref-model":{"origin":"remote","context_window":300000}
			}
		}`),
		ModelOverridesJSON: []byte(`[
			{"pattern":"cleared-model","clear":["context_window"]},
			{"pattern":"disabled-model","literal":true,"member":"disable"}
		]`),
	}
	if got := modelContextWindowFromView(layered, "ref-model"); got == nil || *got != 300000 {
		t.Fatalf("ref-model context window = %v, want 300000", got)
	}
	if got := modelContextWindowFromView(layered, "cleared-model"); got != nil {
		t.Fatalf("cleared-model context window = %d, want nil", *got)
	}
	if got := modelContextWindowFromView(layered, "input-only-model"); got != nil {
		t.Fatalf("input-only-model context window = %d, want nil (must not substitute input_token_limit)", *got)
	}
	if got := modelContextWindowFromView(layered, "disabled-model"); got != nil {
		t.Fatalf("disabled-model context window = %d, want nil", *got)
	}

	openView := store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ModelsJSON:         []byte(`null`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ModelOverridesJSON: []byte(`[{"pattern":"vendor/*","set":{"context_window":192000}}]`),
	}
	if got := modelContextWindowFromView(openView, "vendor/custom"); got == nil || *got != 192000 {
		t.Fatalf("open catalog wildcard context window = %v, want 192000", got)
	}

	emptyView := store.ProviderView{
		ID:                 llm.NewProviderID(),
		Protocol:           llm.ProtocolResponses,
		Enabled:            true,
		ModelsJSON:         []byte(`[]`),
		ModelReferenceJSON: []byte(`{"version":1}`),
		ExtraModelIDsJSON:  []byte(`["manual-1"]`),
		ModelOverridesJSON: []byte(`[{"pattern":"manual-1","set":{"context_window":128000}}]`),
	}
	if got := modelContextWindowFromView(emptyView, "manual-1"); got != nil {
		t.Fatalf("empty catalog context window = %d, want nil", *got)
	}

	acpView := store.ProviderView{
		ID:         llm.NewProviderID(),
		Protocol:   llm.ProtocolACP,
		Enabled:    true,
		ConfigJSON: []byte(`{"environment_id":"wks_0196f8f4f8e070008000000000000001","command":"claude"}`),
		ModelsJSON: []byte(`null`),
	}
	if got := modelContextWindowFromView(acpView, "sonnet"); got != nil {
		t.Fatalf("ACP context window = %d, want nil", *got)
	}
}
