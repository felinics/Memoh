package public_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"strings"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestUnconfirmedStartMatchesResultNotification(t *testing.T) {
	t.Parallel()
	id := public.NewExecutionID()
	cmd := public.NewCommand(executorFunc(func(context.Context, public.CommandSpec) (public.Process, error) {
		return nil, &public.StartUncertainError{ExecutionID: id}
	}), "once")
	err := cmd.Start(t.Context())
	start, ok := errors.AsType[*public.StartUncertainError](err)
	if !ok || !errors.Is(err, public.ErrOutcomeUnknown) || start.ExecutionID != id || strings.Contains(err.Error(), id.String()) {
		t.Fatalf("unconfirmed start: %v", err)
	}
	event := public.ProcessResultAvailableV1{TenantID: uuid.NewV7(), WorkspaceID: uuid.NewV7(), ExecutionID: id.String()}
	data, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]string
	if err = json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"tenant_id": event.TenantID.String(), "workspace_id": event.WorkspaceID.String(), "execution_id": start.ExecutionID.String(),
	}
	if public.EventProcessResultAvailableV1 != "workspace.process_result_available.v1" || !maps.Equal(fields, want) {
		t.Fatalf("unexpected notification: %s %s", public.EventProcessResultAvailableV1, data)
	}
}
