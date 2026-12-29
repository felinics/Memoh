package integration_test

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis"
)

func (s *linkServer) redisRoutes(client *redis.Client, interval time.Duration) routing.Table {
	connService := connection.New(s.executions.Base, s.Events)
	return routing.Table{Client: client, MachineCurrent: connService.MachineRouteCurrent, RefreshInterval: interval}
}

func TestRedisRouteRecoveryRequiresTheCurrentHello(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	p := newWorkspaceCase(t)
	table := routing.Table{Client: first, MachineCurrent: p.connections.MachineRouteCurrent}
	ctx := t.Context()
	publish := func(r shared.Route, want bool) {
		t.Helper()
		if ok, err := table.Publish(ctx, p.tenantID, p.ID, r); err != nil || ok != want {
			t.Fatalf("publish %+v: %v, %v, want %v", r, ok, err, want)
		}
	}
	old := shared.Route{Holder: uuid.NewV7(), Credential: p.credentialID, Start: p.daemon.bootSequence, Epoch: p.daemon.epoch}
	publish(old, true)
	p.connect(t)
	live := old
	live.Holder, live.Epoch = uuid.NewV7(), p.daemon.epoch
	publish(live, true)

	raw, err := second.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	base := second.Key("workspace:{" + p.tenantID.String() + ":" + p.ID.String() + "}:")
	if n, err := raw.Do(ctx, raw.B().Del().Key(base+"route", base+"history").Build()).AsInt64(); err != nil || n != 2 {
		t.Fatalf("route table loss: %d keys, %v", n, err)
	}
	publish(old, false)
	pending := live
	pending.Epoch = p.allocate(t)
	publish(pending, false)
	other := live
	other.Credential = p.registerWorkspace(t, p.tenantID).credentialID
	publish(other, false)
	if _, found, err := table.Lookup(ctx, p.tenantID, p.ID); err != nil || found {
		t.Fatalf("unexpected route before repair: %v, %v", found, err)
	}
	publish(live, true)
	if got, found, err := table.Lookup(ctx, p.tenantID, p.ID); err != nil || !found || got != live {
		t.Fatalf("current Hello did not restore the route: %+v, %v, %v", got, found, err)
	}
}

func TestRedisRevocationFencesAnInFlightMachineCheck(t *testing.T) {
	for _, evict := range []bool{false, true} {
		name := "revoke"
		if evict {
			name = "revoke then lose history"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			first, second := linkRedisClients(t)
			p := newWorkspaceCase(t)
			ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
			defer cancel()
			route := shared.Route{Holder: uuid.NewV7(), Credential: p.credentialID, Start: p.daemon.bootSequence, Epoch: p.daemon.epoch}
			checked, resume := make(chan struct{}), make(chan struct{})
			writer := routing.Table{Client: first, MachineCurrent: func(c context.Context, tenant uuid.UUID, id public.WorkspaceID, r shared.Route) (bool, error) {
				ok, err := p.connections.MachineRouteCurrent(c, tenant, id, r)
				if err != nil || !ok {
					return ok, err
				}
				close(checked)
				select {
				case <-resume:
					return true, nil
				case <-c.Done():
					return false, c.Err()
				}
			}}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if ok, err := writer.Publish(ctx, p.tenantID, p.ID, route); err != nil || ok {
					t.Errorf("publish across revocation: %v, %v", ok, err)
				}
			}()
			select {
			case <-checked:
			case <-done:
				t.Fatal("registration ended without checking the current credential")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			p.revoke(t, p.tenantID, p.workspaceFixture)
			publisher := routing.Table{Client: second}
			if err := publisher.Revoke(ctx, p.tenantID, p.ID, p.credentialID); err != nil {
				t.Fatal(err)
			}
			if evict {
				raw, err := second.Raw(ctx)
				if err != nil {
					t.Fatal(err)
				}
				key := second.Key("workspace:{" + p.tenantID.String() + ":" + p.ID.String() + "}:history")
				if n, err := raw.Do(ctx, raw.B().Del().Key(key).Build()).AsInt64(); err != nil || n != 1 {
					t.Fatalf("history loss: %d keys, %v", n, err)
				}
			}
			close(resume)
			<-done
			if _, found, err := publisher.Lookup(ctx, p.tenantID, p.ID); err != nil || found {
				t.Fatalf("stale check restored a revoked route: %v, %v", found, err)
			}
		})
	}
}

// Restore the original Redis value, including the exact fence a publisher
// might already have read. Deleting history would issue a different fence.
func snapshotRouteKey(t *testing.T, client *redis.Client, key string) func() {
	t.Helper()
	ctx := t.Context()
	raw, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	value, err := raw.Do(ctx, raw.B().Dump().Key(key).Build()).ToString()
	if err != nil {
		t.Fatal(err)
	}
	ttl, err := raw.Do(ctx, raw.B().Pttl().Key(key).Build()).AsInt64()
	if err != nil || ttl == 0 || ttl < -1 {
		t.Fatalf("snapshot TTL: %d, %v", ttl, err)
	}
	return func() {
		t.Helper()
		restore := raw.B().Restore().Key(key).Ttl(max(ttl, 0)).SerializedValue(value).Replace().Build()
		if err := raw.Do(ctx, restore).Error(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRedisRouteOnlyRollbackAfterRevocation(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	p := newWorkspaceCase(t)
	ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
	defer cancel()
	peer := routing.Table{Client: second, MachineCurrent: p.connections.MachineRouteCurrent}
	route := shared.Route{Holder: uuid.NewV7(), Credential: p.credentialID, Start: p.daemon.bootSequence, Epoch: p.daemon.epoch}
	if ok, err := peer.Publish(ctx, p.tenantID, p.ID, route); err != nil || !ok {
		t.Fatalf("initial publish: %v, %v", ok, err)
	}
	base := second.Key("workspace:{" + p.tenantID.String() + ":" + p.ID.String() + "}:")
	restoreRoute := snapshotRouteKey(t, second, base+"route")
	raw, err := second.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := raw.Do(ctx, raw.B().Del().Key(base+"route", base+"history").Build()).AsInt64(); err != nil || n != 2 {
		t.Fatalf("route table loss: %d, %v", n, err)
	}
	p.revoke(t, p.tenantID, p.workspaceFixture)
	if err := peer.Revoke(ctx, p.tenantID, p.ID, route.Credential); err != nil {
		t.Fatal(err)
	}
	restoreRoute()
	checks := 0
	holder := routing.Table{Client: first, RefreshInterval: time.Millisecond}
	holder.MachineCurrent = func(c context.Context, tenant uuid.UUID, id public.WorkspaceID, r shared.Route) (bool, error) {
		checks++
		fields, err := raw.Do(c, raw.B().Hgetall().Key(base+"history").Build()).AsStrMap()
		if err != nil || len(fields) != 1 || fields["fence"] == "" {
			t.Fatalf("expected only the revocation fence before check %d: %v, %v", checks, fields, err)
		}
		return p.connections.MachineRouteCurrent(c, tenant, id, r)
	}
	// A rejected registration must not make the next renewal look valid.
	if ok, err := holder.Publish(ctx, p.tenantID, p.ID, route); err != nil || ok || checks != 1 {
		t.Fatalf("revoked registration: %v, %v, checks=%d", ok, err, checks)
	}
	if got, found, err := peer.Lookup(ctx, p.tenantID, p.ID); err != nil || !found || got != route {
		t.Fatalf("missing restored hint before renewal: %+v, %v, %v", got, found, err)
	}
	maintainErr := holder.Maintain(ctx, p.tenantID, p.ID, route, func(bool) { t.Fatal("renewed a revoked route") })
	if !errors.Is(maintainErr, connections.ErrConnectionClosed) || checks != 2 {
		t.Fatalf("revoked renewal: %v, checks=%d", maintainErr, checks)
	}
	if got, found, err := peer.Lookup(ctx, p.tenantID, p.ID); err != nil || found {
		t.Fatalf("revoked hint survived cleanup: %+v, %v, %v", got, found, err)
	}
}

func TestRedisLiveRouteRebuildsHistory(t *testing.T) {
	for _, mode := range []string{"missing", "behind"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			first, second := linkRedisClients(t)
			p := newWorkspaceCase(t)
			ctx := t.Context()
			d := routing.Table{Client: first, MachineCurrent: p.connections.MachineRouteCurrent, RefreshInterval: time.Millisecond}
			publish := func(r shared.Route, want bool) {
				t.Helper()
				if ok, err := d.Publish(ctx, p.tenantID, p.ID, r); err != nil || ok != want {
					t.Fatalf("publish epoch %d: %v, %v, want %v", r.Epoch, ok, err, want)
				}
			}
			old := shared.Route{Holder: uuid.NewV7(), Credential: p.credentialID, Start: p.daemon.bootSequence, Epoch: p.daemon.epoch}
			publish(old, true)
			key := second.Key("workspace:{" + p.tenantID.String() + ":" + p.ID.String() + "}:history")
			restoreHistory := snapshotRouteKey(t, second, key)
			p.connect(t)
			live := old
			live.Epoch, live.Holder = p.daemon.epoch, uuid.NewV7()
			publish(live, true)
			if mode == "behind" {
				restoreHistory()
			} else {
				raw, err := second.Raw(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := raw.Do(ctx, raw.B().Del().Key(key).Build()).AsInt64(); err != nil || n != 1 {
					t.Fatalf("history loss: %d, %v", n, err)
				}
			}
			checks := 0
			d.MachineCurrent = func(c context.Context, tenant uuid.UUID, id public.WorkspaceID, r shared.Route) (bool, error) {
				checks++
				return p.connections.MachineRouteCurrent(c, tenant, id, r)
			}
			wrongHolder, wrongCredential := live, live
			wrongHolder.Holder = old.Holder
			wrongCredential.Credential = p.registerWorkspace(t, p.tenantID).credentialID
			for _, rejected := range []shared.Route{old, wrongHolder, wrongCredential} {
				publish(rejected, false)
				if err := d.Remove(ctx, p.tenantID, p.ID, rejected); err != nil {
					t.Fatal(err)
				}
			}
			if got, found, err := d.Lookup(ctx, p.tenantID, p.ID); err != nil || !found || got != live || checks != 0 {
				t.Fatalf("live route did not fence conflicting writers: %+v, %v, %v, checks=%d", got, found, err, checks)
			}
			renewCtx, cancel := context.WithTimeout(ctx, linkWaitTimeout)
			defer cancel()
			renewals := 0
			err := d.Maintain(renewCtx, p.tenantID, p.ID, live, func(repaired bool) {
				renewals++
				if repaired || checks != 2 {
					t.Fatalf("renewal %d: replaced route=%v, checks=%d", renewals, repaired, checks)
				}
				if renewals == 2 {
					cancel()
				}
			})
			if !errors.Is(err, context.Canceled) || renewals < 2 {
				t.Fatalf("history rebuild and direct renewal: %v, renewals=%d", err, renewals)
			}
		})
	}
}

func TestRedisRollbackRejectsDelayedEpochWithSameCredential(t *testing.T) {
	t.Parallel()
	first, second := linkRedisClients(t)
	p := newWorkspaceCase(t)
	ctx := t.Context()
	d := routing.Table{Client: first, MachineCurrent: p.connections.MachineRouteCurrent}
	old := shared.Route{Holder: uuid.NewV7(), Credential: p.credentialID, Start: p.daemon.bootSequence, Epoch: p.daemon.epoch}
	if ok, err := d.Publish(ctx, p.tenantID, p.ID, old); err != nil || !ok {
		t.Fatalf("first Hello: %v, %v", ok, err)
	}
	base := second.Key("workspace:{" + p.tenantID.String() + ":" + p.ID.String() + "}:")
	restoreHistory := snapshotRouteKey(t, second, base+"history")
	restoreRoute := snapshotRouteKey(t, second, base+"route")
	p.connect(t)
	late := old
	late.Epoch = p.daemon.epoch
	p.connect(t)
	latest := old
	latest.Epoch = p.daemon.epoch
	if ok, err := d.Publish(ctx, p.tenantID, p.ID, latest); err != nil || !ok {
		t.Fatalf("latest Hello: %v, %v", ok, err)
	}
	restoreHistory()
	restoreRoute()
	if ok, err := d.Publish(ctx, p.tenantID, p.ID, late); err != nil || ok {
		t.Fatalf("delayed intermediate Hello: %v, %v", ok, err)
	}
	if got, found, err := d.Lookup(ctx, p.tenantID, p.ID); err != nil || !found || got != old {
		t.Fatalf("delayed Hello changed the restored route: %+v, %v, %v", got, found, err)
	}
	if ok, err := d.Publish(ctx, p.tenantID, p.ID, latest); err != nil || !ok {
		t.Fatalf("current Hello could not repair the route: %v, %v", ok, err)
	}
}

func TestRedisRepairRechecksAfterRollback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		restoreLive bool
		newHello    bool
	}{
		{name: "missing route and pre-revocation history"},
		{name: "live route and pre-revocation history", restoreLive: true},
		{name: "earlier epoch after another Hello", newHello: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first, second := linkRedisClients(t)
			p := newWorkspaceCase(t)
			ctx, cancel := context.WithTimeout(t.Context(), linkWaitTimeout)
			defer cancel()
			peer := routing.Table{Client: second, MachineCurrent: p.connections.MachineRouteCurrent}
			route := shared.Route{Holder: uuid.NewV7(), Credential: p.credentialID, Start: p.daemon.bootSequence, Epoch: p.daemon.epoch}
			publish := func(r shared.Route) {
				t.Helper()
				if ok, err := peer.Publish(ctx, p.tenantID, p.ID, r); err != nil || !ok {
					t.Fatalf("publish epoch %d: %v, %v", r.Epoch, ok, err)
				}
			}
			publish(route)
			base := second.Key("workspace:{" + p.tenantID.String() + ":" + p.ID.String() + "}:")
			restoreHistory := snapshotRouteKey(t, second, base+"history")
			restoreRoute := snapshotRouteKey(t, second, base+"route")
			if tc.newHello {
				p.connect(t)
				route.Epoch = p.daemon.epoch
				publish(route)
				restoreHistory()
				restoreRoute()
			} else {
				raw, err := second.Raw(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if n, err := raw.Do(ctx, raw.B().Del().Key(base+"route").Build()).AsInt64(); err != nil || n != 1 {
					t.Fatalf("route loss: %d, %v", n, err)
				}
			}

			checks := 0
			checked, resume := make(chan struct{}), make(chan struct{})
			holder := routing.Table{Client: first, RefreshInterval: time.Millisecond}
			holder.MachineCurrent = func(c context.Context, tenant uuid.UUID, id public.WorkspaceID, r shared.Route) (bool, error) {
				checks++
				if checks == 2 {
					if got, found, err := peer.Lookup(c, tenant, id); err != nil || !found || got != route {
						t.Errorf("expected the repair before confirmation: %+v, %v, %v", got, found, err)
					}
				}
				ok, err := p.connections.MachineRouteCurrent(c, tenant, id, r)
				if checks != 1 || err != nil || !ok {
					return ok, err
				}
				close(checked)
				select {
				case <-resume:
					return true, nil
				case <-c.Done():
					return false, c.Err()
				}
			}
			done := make(chan error, 1)
			go func() {
				done <- holder.Maintain(ctx, p.tenantID, p.ID, route, func(bool) {
					t.Error("reported renewal of a stale connection")
					cancel()
				})
			}()
			select {
			case <-checked:
			case err := <-done:
				t.Fatalf("repair stopped before checking the current Hello: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// The first transaction has ended, but the conditional Redis
			// write still holds its positive result and original fence.
			if tc.newHello {
				p.connect(t)
				next := route
				next.Epoch = p.daemon.epoch
				publish(next)
			} else {
				p.revoke(t, p.tenantID, p.workspaceFixture)
				if err := peer.Revoke(ctx, p.tenantID, p.ID, route.Credential); err != nil {
					t.Fatal(err)
				}
			}
			restoreHistory()
			if tc.restoreLive || tc.newHello {
				restoreRoute()
			}
			close(resume)
			if err := <-done; !errors.Is(err, connections.ErrConnectionClosed) || checks != 2 {
				t.Fatalf("repair ended after %d checks: %v", checks, err)
			}
			if got, found, err := peer.Lookup(ctx, p.tenantID, p.ID); err != nil || found {
				t.Fatalf("stale route survived failed confirmation: %+v, %v, %v", got, found, err)
			}
		})
	}
}
