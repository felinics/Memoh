package routing

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestRedisRouteHistoryAcrossCredentialRotations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tenant, workspace := uuid.NewV7(), public.NewWorkspaceID()
	live := shared.Route{Holder: uuid.NewV7(), Start: 1, Epoch: 1 << 53, Credential: domain.NewCredentialID()}
	first := live
	checks := 0
	d := Table{Client: redistest.Connect(t).NewClient(t), MachineCurrent: func(_ context.Context, tid uuid.UUID, id public.WorkspaceID, r shared.Route) (bool, error) {
		checks++
		return tid == tenant && id == workspace && r.Credential == live.Credential, nil
	}}
	raw, err := d.Client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := d.keys(tenant, workspace)
	route, history := keys[0], keys[1]
	f := routeFixture{t, d, tenant, workspace}
	revoke := func(id domain.CredentialID) {
		t.Helper()
		if err := d.Revoke(ctx, tenant, workspace, id); err != nil {
			t.Fatal(err)
		}
	}
	f.publish(live, true)
	var initialBytes int
	for n := 1; n <= 1000; n++ {
		old := live
		live.Credential = domain.NewCredentialID()
		live.Epoch++
		revoke(old.Credential)
		f.publish(live, true)
		// A redelivery can overtake the next credential's registration.
		revoke(first.Credential)
		if got, found, err := d.Lookup(ctx, tenant, workspace); err != nil || !found || got != live {
			t.Fatalf("rotation %d lost the successor: %+v, %v, %v", n, got, found, err)
		}
		f.publish(live, true)
		if n != 1 && n != 100 && n != 1000 {
			continue
		}
		fields, err := raw.Do(ctx, raw.B().Hgetall().Key(history).Build()).AsStrMap()
		if err != nil || len(fields) != 3 || fields["fence"] == "" || fields["owner"] == "" || fields["position"] == "" {
			t.Fatalf("rotation %d: expected only position, owner and fence, got %d fields: %v", n, len(fields), err)
		}
		payload := 0
		for name, value := range fields {
			payload += len(name) + len(value)
		}
		if n == 1 {
			initialBytes = payload
		} else if payload != initialBytes {
			t.Fatalf("rotation %d: history payload %d bytes, initially %d", n, payload, initialBytes)
		}
		if ttl, err := raw.Do(ctx, raw.B().Pttl().Key(history).Build()).AsInt64(); err != nil || ttl != -1 {
			t.Fatalf("rotation %d: history TTL %d, %v", n, ttl, err)
		}
		if ttl, err := raw.Do(ctx, raw.B().Pttl().Key(route).Build()).AsInt64(); err != nil || ttl <= 0 || ttl > time.Minute.Milliseconds() {
			t.Fatalf("rotation %d: route TTL %d, %v", n, ttl, err)
		}
		t.Logf("rotations=%d history_fields=%d payload_bytes=%d machine_checks=%d", n, len(fields), payload, checks)
	}
	if checks != 1001 {
		t.Fatalf("expected one check per credential and none on renewal, got %d", checks)
	}
	// Position alone cannot exclude a higher epoch allocated before revocation.
	late := first
	late.Epoch = live.Epoch + 1
	f.publish(late, false)
	if got, found, err := d.Lookup(ctx, tenant, workspace); err != nil || !found || got != live {
		t.Fatalf("late registration displaced the live route: %+v, %v, %v", got, found, err)
	}
	revoke(live.Credential)
	live.Credential = domain.CredentialID{}
	f.publish(late, false)
	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	if err := d.refresh(ctx, tenant, workspace, late, func(bool) {
		t.Fatal("renewed a revoked credential")
	}, ticks); !errors.Is(err, connections.ErrConnectionClosed) {
		t.Fatalf("late renewal: %v", err)
	}
	if _, found, err := d.Lookup(ctx, tenant, workspace); err != nil || found {
		t.Fatalf("unexpected route after revocation: %v, %v", found, err)
	}
}

func TestRedisDelayedRevocationDuringReplacement(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tenant, workspace := uuid.NewV7(), public.NewWorkspaceID()
	old := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 1}
	next := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 2}
	d := Table{Client: redistest.Connect(t).NewClient(t)}
	checks := 0
	d.MachineCurrent = func(c context.Context, tid uuid.UUID, id public.WorkspaceID, r shared.Route) (bool, error) {
		checks++
		if checks == 1 {
			return r == old, nil
		}
		if checks == 2 {
			// The previous credential's notification arrives just after
			// PostgreSQL confirmed its replacement.
			if err := d.Revoke(c, tid, id, old.Credential); err != nil {
				return false, err
			}
		}
		return r == next, nil
	}
	for _, r := range []shared.Route{old, next} {
		if ok, err := d.Publish(ctx, tenant, workspace, r); err != nil || !ok {
			t.Fatalf("publish epoch %d: %v, %v", r.Epoch, ok, err)
		}
	}
	if got, found, err := d.Lookup(ctx, tenant, workspace); checks != 3 || err != nil || !found || got != next {
		t.Fatalf("expected rechecked replacement, got %+v, %v, %v after %d checks", got, found, err, checks)
	}
}

func TestRedisRouteRequiresPositiveMachineEvidence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	tenant, workspace := uuid.NewV7(), public.NewWorkspaceID()
	live := shared.Route{Holder: uuid.NewV7(), Credential: domain.NewCredentialID(), Start: 1, Epoch: 1}
	d := Table{Client: redistest.Connect(t).NewClient(t)}
	if ok, err := d.Publish(ctx, tenant, workspace, live); ok || !errors.Is(err, errInvalidRoute) {
		t.Fatalf("unconfigured publisher: %v, %v", ok, err)
	}
	d.MachineCurrent = func(context.Context, uuid.UUID, public.WorkspaceID, shared.Route) (bool, error) {
		return false, context.DeadlineExceeded
	}
	if ok, err := d.Publish(ctx, tenant, workspace, live); ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("failed check: %v, %v", ok, err)
	}
	if _, found, err := d.Lookup(ctx, tenant, workspace); err != nil || found {
		t.Fatalf("published without evidence: %v, %v", found, err)
	}
}
