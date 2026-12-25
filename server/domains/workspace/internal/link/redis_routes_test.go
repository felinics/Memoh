package link

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestRedisRouteOwnership(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	checkRouteOwnership(t, func(t *testing.T, _ []routeCandidate) routeFixture {
		t.Helper()
		routes := RedisRoutes{Client: client}
		tenant, workspace, cred := uuid.NewV7(), public.NewWorkspaceID(), domain.NewCredentialID()
		route := func(c routeCandidate) Route {
			return Route{Holder: c.holder, Credential: cred, Start: c.start, Epoch: c.epoch}
		}
		return routeFixture{
			publish: func(c routeCandidate) bool {
				ok, err := routes.Publish(t.Context(), tenant, workspace, route(c))
				if err != nil {
					t.Error(err)
				}
				return ok
			},
			remove: func(c routeCandidate) {
				if err := routes.Remove(t.Context(), tenant, workspace, route(c)); err != nil {
					t.Error(err)
				}
			},
			revoke: func() {
				if err := routes.Revoke(t.Context(), tenant, workspace, cred); err != nil {
					t.Error(err)
				}
			},
			current: func() routeCandidate {
				r, _, err := routes.Lookup(t.Context(), tenant, workspace)
				if err != nil {
					t.Fatal(err)
				}
				return routeCandidate{r.Start, r.Epoch, r.Holder}
			},
		}
	})
}

func TestRedisRouteRepair(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	routes := RedisRoutes{Client: client}
	ctx := t.Context()
	tenant, workspace := uuid.NewV7(), public.NewWorkspaceID()
	first := Route{Start: 4, Epoch: 9, Credential: domain.NewCredentialID(), Holder: uuid.NewV7()}
	live := Route{Start: 5, Epoch: 2, Credential: domain.NewCredentialID(), Holder: uuid.NewV7()}
	publish := func(r Route, want bool) {
		t.Helper()
		if ok, err := routes.Publish(ctx, tenant, workspace, r); err != nil || ok != want {
			t.Fatalf("publish = %t, %v, want %t", ok, err, want)
		}
	}
	check := func(want Route) {
		t.Helper()
		if r, ok, err := routes.Lookup(ctx, tenant, workspace); err != nil || r != want || ok != (want != (Route{})) {
			t.Fatalf("lookup = %+v, %t, %v, want %+v", r, ok, err, want)
		}
	}
	publish(first, true)
	publish(live, true)
	if _, ok, err := routes.Lookup(ctx, uuid.NewV7(), workspace); ok || err != nil {
		t.Fatalf("unexpected other tenant lookup: %t, %v", ok, err)
	}
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := routes.keys(tenant, workspace)
	lose := func(keys ...string) {
		t.Helper()
		if err := raw.Do(ctx, raw.B().Del().Key(keys...).Build()).Error(); err != nil {
			t.Fatal(err)
		}
	}
	refresh := func() {
		t.Helper()
		ticks := make(chan time.Time, 1)
		ticks <- time.Now()
		repaired := make(chan struct{}, 1)
		done := make(chan error, 1)
		refreshCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		go func() {
			done <- routes.refresh(refreshCtx, tenant, workspace, live, func() { repaired <- struct{}{} }, ticks)
		}()
		select {
		case err := <-done:
			t.Fatalf("refresh stopped before repair: %v", err)
		case <-repaired:
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
	}
	lose(keys[0])
	check(Route{})
	publish(first, false)
	refresh()
	check(live)
	// A failover can roll both keys back to an earlier version.
	lose(keys...)
	publish(first, true)
	check(first)
	refresh()
	check(live)
	impostor := live
	impostor.Holder = uuid.NewV7()
	publish(impostor, false)
	if err := routes.Remove(ctx, tenant, workspace, impostor); err != nil {
		t.Fatal(err)
	}
	check(live)
	if err := routes.Revoke(ctx, tenant, workspace, first.Credential); err != nil {
		t.Fatal(err)
	}
	check(live)
	first.Start = 6
	publish(first, false)
	var group sync.WaitGroup
	for seq := uint64(6); seq <= 20; seq++ {
		r := live
		r.Start = seq
		r.Epoch += seq
		group.Go(func() {
			if _, err := routes.Publish(ctx, tenant, workspace, r); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	live.Start = 20
	live.Epoch += 20
	check(live)
}
