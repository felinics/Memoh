package routing

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

type routeFixture struct {
	t         *testing.T
	routes    Table
	tenant    uuid.UUID
	workspace public.WorkspaceID
}

func (f routeFixture) publish(r shared.Route, want bool) {
	f.t.Helper()
	if ok, err := f.routes.Publish(f.t.Context(), f.tenant, f.workspace, r); err != nil || ok != want {
		f.t.Fatalf("publish %+v = %t, %v, want %t", r, ok, err, want)
	}
}

func (f routeFixture) remove(r shared.Route) {
	f.t.Helper()
	if err := f.routes.Remove(f.t.Context(), f.tenant, f.workspace, r); err != nil {
		f.t.Fatalf("remove %+v: %v", r, err)
	}
}

func (f routeFixture) check(want shared.Route) {
	f.t.Helper()
	got, ok, err := f.routes.Lookup(f.t.Context(), f.tenant, f.workspace)
	if err != nil || got != want || ok != (want != (shared.Route{})) {
		f.t.Fatalf("lookup = %+v, %t, %v, want %+v", got, ok, err, want)
	}
}

func TestRouteRequiresMachineCredentialAndConnection(t *testing.T) {
	t.Parallel()
	const boot, epoch, zero = "00000000000000000007", "00000000000000000011", "00000000000000000000"
	want := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 7, Epoch: 11}
	fields := map[string]string{"holder": want.Holder.String(), "credential": want.Credential.String(), "position": boot + epoch}
	if got, err := decodeRoute(fields); err != nil || got != want {
		t.Fatalf("lost the selected connection: %+v, %v", got, err)
	}
	for _, bad := range []struct{ field, value string }{
		{"credential", ""},
		{"credential", "wcr_00000000000000000000000000"},
		{"credential", want.Credential.UUID().String()},
		{"credential", public.NewWorkspaceID().String()},
		{"holder", uuid.Nil().String()},
		{"position", zero + epoch},
		{"position", boot + zero},
	} {
		original := fields[bad.field]
		fields[bad.field] = bad.value
		if got, err := decodeRoute(fields); !errors.Is(err, errInvalidRoute) || got != (shared.Route{}) {
			t.Fatalf("invalid %s %q: got %+v, %v", bad.field, bad.value, got, err)
		}
		fields[bad.field] = original
	}
}

func TestRedisRouteOwnership(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	const large = 1 << 53
	cred := domain.NewCredentialID()
	old := shared.Route{Start: large, Epoch: large + 3, Holder: uuid.NewV7(), Credential: cred}
	live := shared.Route{Start: large + 1, Epoch: large, Holder: uuid.NewV7(), Credential: cred}
	next := live
	next.Epoch++
	setup := func(t *testing.T) (routeFixture, func()) {
		t.Helper()
		tenant, workspace := uuid.NewV7(), public.NewWorkspaceID()
		var revoked atomic.Bool
		routes := Table{Client: client, MachineCurrent: func(_ context.Context, tid uuid.UUID, id public.WorkspaceID, r shared.Route) (bool, error) {
			return tid == tenant && id == workspace && r.Credential == cred && !revoked.Load(), nil
		}}
		revoke := func() {
			revoked.Store(true)
			if err := routes.Revoke(t.Context(), tenant, workspace, cred); err != nil {
				t.Error(err)
			}
		}
		f := routeFixture{t, routes, tenant, workspace}
		f.publish(live, true)
		return f, revoke
	}
	t.Run("delayed Hello cannot retake an empty route", func(t *testing.T) {
		f, _ := setup(t)
		f.publish(old, false)
		f.check(live)
		f.remove(live)
		f.publish(old, false)
		f.publish(live, false)
		f.check(shared.Route{})
	})
	t.Run("closing a replaced connection keeps its successor", func(t *testing.T) {
		f, _ := setup(t)
		f.publish(next, true)
		f.remove(live)
		f.check(next)
		f.publish(live, false)
	})
	t.Run("closing an unregistered reconnect preserves the active route", func(t *testing.T) {
		f, _ := setup(t)
		f.remove(next)
		f.check(live)
	})
	t.Run("revocation races with a reconnect", func(t *testing.T) {
		f, revoke := setup(t)
		var wg sync.WaitGroup
		wg.Go(func() {
			if _, err := f.routes.Publish(t.Context(), f.tenant, f.workspace, next); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := f.routes.Remove(t.Context(), f.tenant, f.workspace, live); err != nil {
				t.Error(err)
			}
		})
		wg.Go(revoke)
		wg.Wait()
		f.check(shared.Route{})
		f.publish(next, false)
	})
}

func TestRedisRouteRepair(t *testing.T) {
	t.Parallel()
	client := redistest.Connect(t).NewClient(t)
	ctx := t.Context()
	tenant, workspace := uuid.NewV7(), public.NewWorkspaceID()
	first := shared.Route{Start: 4, Epoch: 9, Credential: domain.NewCredentialID(), Holder: uuid.NewV7()}
	live := shared.Route{Start: 5, Epoch: 2, Credential: domain.NewCredentialID(), Holder: uuid.NewV7()}
	// Allow either source until explicit revocation so the route table itself
	// has to reject a stale position, even during repair.
	var revoked bool
	routes := Table{Client: client, MachineCurrent: func(_ context.Context, tid uuid.UUID, id public.WorkspaceID, r shared.Route) (bool, error) {
		return tid == tenant && id == workspace && (r.Credential == live.Credential || (!revoked && r.Credential == first.Credential)), nil
	}}
	f := routeFixture{t, routes, tenant, workspace}
	f.publish(first, true)
	f.publish(live, true)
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
	refresh := func(wantRepair bool) {
		t.Helper()
		ticks := make(chan time.Time, 1)
		ticks <- time.Now()
		renewed := make(chan bool, 1)
		done := make(chan error, 1)
		refreshCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		go func() {
			done <- routes.refresh(refreshCtx, tenant, workspace, live, func(repaired bool) { renewed <- repaired }, ticks)
		}()
		select {
		case err := <-done:
			t.Fatalf("refresh stopped before repair: %v", err)
		case repaired := <-renewed:
			if repaired != wantRepair {
				t.Fatalf("repaired = %t, want %t", repaired, wantRepair)
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
	}
	refresh(false)
	// An extra field is not a snapshot. The current owner must be able to
	// restore the route without waiting for a new connection.
	if err := raw.Do(ctx, raw.B().Hset().Key(keys[0]).FieldValue().FieldValue("unexpected", "").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := routes.Lookup(ctx, tenant, workspace); ok || !errors.Is(err, errInvalidRoute) {
		t.Fatalf("unexpected route field: found=%t, err=%v", ok, err)
	}
	refresh(true)
	f.check(live)
	// A delayed refresh must not replace the surviving route or rebuild
	// history in the name of an older connection.
	lose(keys[1])
	f.publish(first, false)
	f.check(live)
	older := live
	older.Epoch--
	lose(keys[1])
	f.publish(older, false)
	f.check(live)
	impostor := live
	impostor.Holder = uuid.NewV7()
	lose(keys[1])
	f.publish(impostor, false)
	f.remove(impostor)
	f.check(live)
	refresh(false)
	lose(keys[0])
	f.check(shared.Route{})
	f.publish(first, false)
	refresh(true)
	f.check(live)
	// A failover can roll both keys back to an earlier version.
	lose(keys...)
	f.publish(first, true)
	f.check(first)
	refresh(true)
	f.check(live)
	f.publish(impostor, false)
	f.remove(impostor)
	f.check(live)
	revoked = true
	if err := routes.Revoke(ctx, tenant, workspace, first.Credential); err != nil {
		t.Fatal(err)
	}
	f.check(live)
	first.Start = 6
	f.publish(first, false)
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
	f.check(live)
}

func TestRedisCurrentRequiresExactAssignment(t *testing.T) {
	t.Parallel()
	ctx, tenant, id := t.Context(), uuid.NewV7(), public.NewWorkspaceID()
	live := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1 << 53, Epoch: 1 << 53}
	routes := Table{Client: redistest.Connect(t).NewClient(t), MachineCurrent: func(_ context.Context, tid uuid.UUID, wid public.WorkspaceID, r shared.Route) (bool, error) {
		return tid == tenant && wid == id && r == live, nil
	}}
	if ok, err := routes.Publish(ctx, tenant, id, live); err != nil || !ok {
		t.Fatalf("publish: %v, %v", ok, err)
	}
	if !routes.Current(ctx, tenant, id, live) || routes.Current(ctx, uuid.NewV7(), id, live) || routes.Current(ctx, tenant, public.NewWorkspaceID(), live) {
		t.Fatal("route was not scoped to its tenant and workspace")
	}
	boot, epoch, holder, credential := live, live, live, live
	boot.Start++
	epoch.Epoch++
	holder.Holder = uuid.NewV7()
	credential.Credential = domain.NewCredentialID()
	for _, other := range []shared.Route{boot, epoch, holder, credential} {
		if routes.Current(ctx, tenant, id, other) {
			t.Fatalf("accepted a different assignment: %+v", other)
		}
	}
	if err := routes.Client.Close(); err != nil {
		t.Fatal(err)
	}
	if routes.Current(ctx, tenant, id, live) || (Table{}).Current(ctx, tenant, id, live) {
		t.Fatal("accepted an assignment without a readable route")
	}
}

func TestRedisRouteSnapshotRequiresExactOwner(t *testing.T) {
	t.Parallel()
	ctx, tenant, id := t.Context(), uuid.NewV7(), public.NewWorkspaceID()
	old := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 3, Epoch: 5}
	routes := Table{
		Client: redistest.Connect(t).NewClient(t),
		MachineCurrent: func(context.Context, uuid.UUID, public.WorkspaceID, shared.Route) (bool, error) {
			return true, nil
		},
	}
	f := routeFixture{t, routes, tenant, id}
	f.publish(old, true)
	previous := old.Snapshot(tenant, id, public.EnvironmentInfo{Availability: public.Online, Process: true, Files: true})
	if err := routes.Advertise(ctx, previous); err != nil {
		t.Fatal(err)
	}
	missing := public.NewWorkspaceID()
	page := routes.LookupPage(ctx, tenant, []public.WorkspaceID{id, missing})
	if page[id] != previous || page[missing].Environment != (public.EnvironmentInfo{Availability: public.Offline}) {
		t.Fatal("expected an adopted connection and an offline registration")
	}
	next := old
	next.Holder, next.Credential = uuid.NewV7(), domain.NewCredentialID()
	f.publish(next, false)
	if err := routes.Advertise(ctx, next.Snapshot(tenant, id, previous.Environment)); err == nil {
		t.Fatal("a conflicting owner advertised capabilities at the same position")
	}
	next.Epoch++
	f.publish(next, true)
	if err := routes.Advertise(ctx, previous); err == nil || len(routes.LookupPage(ctx, tenant, []public.WorkspaceID{id})) != 0 {
		t.Fatal("the successor inherited capabilities before adoption")
	}
	current := next.Snapshot(tenant, id, public.EnvironmentInfo{Availability: public.Online, Process: true})
	if err := routes.Advertise(ctx, current); err != nil || routes.LookupPage(ctx, tenant, []public.WorkspaceID{id})[id] != current {
		t.Fatal("missing successor snapshot", err)
	}
	f.publish(old, false)
	f.remove(old)
	if got, ok, err := routes.Lookup(ctx, tenant, id); err != nil || !ok || got != next {
		t.Fatal("stale close displaced successor", err)
	}
	raw, err := routes.Client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = raw.Do(ctx, raw.B().Del().Key(routes.keys(tenant, id)[1]).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if len(routes.LookupPage(ctx, tenant, []public.WorkspaceID{id})) != 0 {
		t.Fatal("missing history should yield unknown capabilities")
	}
	f.publish(next, true)
	if routes.LookupPage(ctx, tenant, []public.WorkspaceID{id})[id] != current {
		t.Fatal("rebuilding history lost the current owner's snapshot")
	}
	f.remove(next)
	f.publish(next, false)
}

func TestRedisInvalidRouteCannotAdvertiseOrBypassSourceCheck(t *testing.T) {
	t.Parallel()
	ctx, tenant, id := t.Context(), uuid.NewV7(), public.NewWorkspaceID()
	old := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 3, Epoch: 5}
	next := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 3, Epoch: 6}
	live := old
	routes := Table{
		Client: redistest.Connect(t).NewClient(t),
		MachineCurrent: func(_ context.Context, tid uuid.UUID, wid public.WorkspaceID, r shared.Route) (bool, error) {
			return tid == tenant && wid == id && r == live, nil
		},
	}
	f := routeFixture{t, routes, tenant, id}
	f.publish(old, true)
	snapshot := old.Snapshot(tenant, id, public.EnvironmentInfo{Availability: public.Online, Files: true})
	if err := routes.Advertise(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	raw, err := routes.Client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	key := routes.keys(tenant, id)[0]
	if err = raw.Do(ctx, raw.B().Hset().Key(key).FieldValue().FieldValue("unexpected", "value").Build()).Error(); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := routes.Lookup(ctx, tenant, id); ok || !errors.Is(err, errInvalidRoute) {
		t.Fatalf("unexpected route field: found=%t, err=%v", ok, err)
	}
	if err := routes.Advertise(ctx, snapshot); err == nil || len(routes.LookupPage(ctx, tenant, []public.WorkspaceID{id})) != 0 {
		t.Fatal("accepted capabilities on an invalid route")
	}
	live = next
	f.publish(old, false)
	f.publish(next, true)
	f.check(next)
	if len(routes.LookupPage(ctx, tenant, []public.WorkspaceID{id})) != 0 {
		t.Fatal("replacement inherited a snapshot from an invalid route")
	}
}
