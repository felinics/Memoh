package revocation

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestRedisRevocationWakeupSeesFencedRoute(t *testing.T) {
	t.Parallel()
	tenant, workspace := uuid.NewV7(), public.NewWorkspaceID()
	old := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 1}
	next := old
	next.Credential = domain.NewCredentialID()
	next.Epoch++
	table := routing.Table{Client: redistest.Connect(t).NewClient(t)}
	table.MachineCurrent = func(_ context.Context, tid uuid.UUID, id public.WorkspaceID, r shared.Route) (bool, error) {
		return tid == tenant && id == workspace && (r == old || r == next), nil
	}
	if ok, err := table.Publish(t.Context(), tenant, workspace, old); err != nil || !ok {
		t.Fatalf("publish initial route: %v, %v", ok, err)
	}
	n := Notifier{Routes: table}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	observed := make(chan shared.Route)
	done := make(chan error, 1)
	go func() {
		done <- n.WatchRevocation(ctx, tenant, workspace, old.Credential, func(c context.Context) {
			route, found, err := table.Lookup(c, tenant, workspace)
			if err != nil || found != (route != (shared.Route{})) {
				t.Errorf("lookup on wakeup: %+v, %v, %v", route, found, err)
			}
			select {
			case observed <- route:
			case <-c.Done():
			}
		})
	}()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("watch: %v", err)
		}
	}()
	expect := func(want shared.Route) {
		t.Helper()
		select {
		case got := <-observed:
			if got != want {
				t.Fatalf("route on wakeup: %+v, want %+v", got, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	expect(old) // Initial subscription triggers a check, not a revocation.
	if err := n.PublishRevocation(ctx, tenant, workspace, old.Credential); err != nil {
		t.Fatal(err)
	}
	expect(shared.Route{})
	if ok, err := table.Publish(ctx, tenant, workspace, next); err != nil || !ok {
		t.Fatalf("publish successor: %v, %v", ok, err)
	}
	if err := n.PublishRevocation(ctx, tenant, workspace, old.Credential); err != nil {
		t.Fatal(err)
	}
	expect(next)
}
