package statemachine

import (
	"reflect"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestInputCommitsChoosesOriginPayload(t *testing.T) {
	t.Parallel()
	settings := domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "model"}
	execution := workspace.NewExecutionID().String()
	parts := []domain.MessagePart{{Type: domain.MessagePartTypeText, Text: "report"}}
	id := "01900000-0000-7000-8000-000000000001"

	managed := InputCommits(id, "report", execution, nil, &settings)
	wantManaged := []store.CommitInput{
		{SourceEventID: "settings:" + id, Payload: settings},
		{SourceEventID: id, Payload: domain.ImEventPayload{Source: "execution", EventID: execution, Parts: parts}},
	}
	if !reflect.DeepEqual(managed, wantManaged) {
		t.Fatalf("managed commits = %#v, want %#v", managed, wantManaged)
	}

	user := InputCommits(id, "report", "", nil, nil)
	wantUser := []store.CommitInput{{SourceEventID: id, Payload: domain.UserMessagePayload{Parts: parts}}}
	if !reflect.DeepEqual(user, wantUser) {
		t.Fatalf("customer commits = %#v, want %#v", user, wantUser)
	}
}
