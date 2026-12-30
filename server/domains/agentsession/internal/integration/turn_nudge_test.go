package integration_test

import (
	"slices"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestWakeupNudgesPopOldestFirst(t *testing.T) {
	t.Parallel()
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	want := make([]store.TurnKey, 5)
	for i := range want {
		want[i] = store.TurnKey{TenantID: uuid.NewV7(), SessionID: public.NewSessionID()}
		if err := turns.PushWakeupNudge(t.Context(), want[i]); err != nil {
			t.Fatal(err)
		}
	}

	var got []store.TurnKey
	for _, count := range []int{2, 16} {
		keys, err := turns.PopWakeupNudges(t.Context(), count)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, keys...)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("popped %v, want arrival order %v", got, want)
	}
}
