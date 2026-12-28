package store

import (
	"bytes"
	"encoding/json/v2"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

func TestScheduleReceiptSeparatesManagedAndCustomerIntents(t *testing.T) {
	t.Parallel()
	change := domain.ScheduleChange{Action: domain.ScheduleUpdate, ID: uuid.NewV7(), Enabled: new(false)}
	intent := func(target ScheduleTarget) []byte {
		t.Helper()
		raw, err := target.changeIntent(change)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	customer, err := json.Marshal(change)
	if err != nil || !bytes.Equal(customer, intent(ScheduleTarget{})) {
		t.Fatalf("customer receipt encoding changed: %v", err)
	}
	target := ScheduleTarget{ExecutionID: "exec_01h2xcejqtf2nbrexx3vqjhp42", ExpectedRevertClock: new(int64)}
	original := intent(target)
	if bytes.Equal(original, customer) {
		t.Fatal("a managed command could replay a customer receipt")
	}
	other := target
	other.ExecutionID = "exec_01h2xcejqtf2nbrexx3vqjhp43"
	if bytes.Equal(original, intent(other)) {
		t.Fatal("a different execution could replay the original receipt")
	}
	other = target
	other.ExpectedRevertClock = new(int64(1))
	if bytes.Equal(original, intent(other)) {
		t.Fatal("a new history revision could replay the original receipt")
	}
	other = target
	other.ExpectedTurnClock = new(int64)
	if bytes.Equal(original, intent(other)) {
		t.Fatal("omitting the turn clock must differ from requiring turn zero")
	}
}
