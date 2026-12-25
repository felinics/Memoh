package domain_test

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

func TestSwitchSummaryValidation(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"type":"CompactionPoint.SwitchRepair","items":[{"message":{"role":"user","text":"pending"}}],"pending_items":1}`)
	payload, err := domain.UnmarshalCommitPayload(domain.CommitTypeCompactionPoint, raw)
	point, ok := payload.(domain.CompactionSwitchRepairPayload)
	if err != nil || !ok || point.HasSummary || point.PendingItems != 1 {
		t.Fatalf("legacy checkpoint = %+v, %v", payload, err)
	}
	point.HasSummary = true
	if _, _, err = domain.MarshalCommitPayload(point); err == nil {
		t.Fatal("accepted a summary overlapping the unanswered suffix")
	}
	point.PendingItems = 0
	for _, first := range []string{
		`{"message":{"role":"assistant","text":"answer"}}`,
		`{"message":{"role":"user","text":"answer","phase":"final"}}`,
		`{"reasoning":{"text":"thought"}}`,
		`{"portable_tool":true,"item":{"message":{"role":"user","text":"result"}}}`,
	} {
		point.Items[0] = jsontext.Value(first)
		if _, _, err = domain.MarshalCommitPayload(point); err == nil {
			t.Errorf("accepted non-summary prefix: %s", first)
		}
	}
}
