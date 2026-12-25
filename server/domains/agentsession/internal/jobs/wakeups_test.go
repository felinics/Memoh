package jobs_test

import (
	"reflect"
	"slices"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	agentjobs "github.com/felinics/memoh/v2/server/domains/agentsession/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
)

func TestWakeupJobArgsPolicyAndUniqueTags(t *testing.T) {
	args := agentjobs.WakeupJobArgs{
		TenantID:  "01960000-0000-7000-8000-000000000001",
		SessionID: public.NewSessionID().String(),
		Reason:    domain.WakeupReasonSteer,
	}

	if args.Kind() != public.WakeupJobKind {
		t.Fatalf("Kind() = %q, want %q", args.Kind(), public.WakeupJobKind)
	}
	tenantScope, userScope := args.LogScope()
	if tenantScope != args.TenantID || userScope != "" {
		t.Fatalf("LogScope() = (%q, %q), want (%q, '')", tenantScope, userScope, args.TenantID)
	}

	pol := args.InsertPolicy()
	if pol.Queue != public.WakeupQueueName {
		t.Fatalf("Queue = %q, want %q", pol.Queue, public.WakeupQueueName)
	}
	if pol.Unique == nil || !pol.Unique.ByArgs || !pol.Unique.ByQueue {
		t.Fatalf("expected ByArgs + ByQueue uniqueness, got %+v", pol.Unique)
	}
	// River requires available, scheduled, pending, and running in UniqueOpts.ByState
	// (retryable is included so retrying wakeups coalesce cleanly).
	wantStates := []kerneljobs.JobState{
		kerneljobs.JobStateAvailable,
		kerneljobs.JobStateScheduled,
		kerneljobs.JobStatePending,
		kerneljobs.JobStateRetryable,
		kerneljobs.JobStateRunning,
	}
	if !slices.Equal(pol.Unique.ByState, wantStates) {
		t.Fatalf("UniqueOpts.ByState = %v, want %v", pol.Unique.ByState, wantStates)
	}

	// Verify river:"unique" tags cover TenantID and SessionID only (Reason excluded for cross-reason coalescing).
	typ := reflect.TypeFor[agentjobs.WakeupJobArgs]()
	for _, tc := range []struct {
		field      string
		wantUnique string
	}{
		{field: "TenantID", wantUnique: "unique"},
		{field: "SessionID", wantUnique: "unique"},
		{field: "Reason", wantUnique: ""},
	} {
		sf, ok := typ.FieldByName(tc.field)
		if !ok {
			t.Fatalf("missing field %s on WakeupJobArgs", tc.field)
		}
		if got := sf.Tag.Get("river"); got != tc.wantUnique {
			t.Fatalf("field %s river tag = %q, want %q", tc.field, got, tc.wantUnique)
		}
	}
}
