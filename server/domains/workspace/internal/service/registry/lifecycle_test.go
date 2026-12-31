package registry

import (
	"context"
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
)

type changeDiscovery struct {
	probes, snapshots int
}

// Fail the observation transaction once. Any new transaction must check
// membership again, with no member available to authorize delivery.
type failedObservation struct {
	*dbtest.FakeTransactor
	failure error
}

type transferBindings struct {
	credential.NativeBindingStore
	revoked domain.WorkspaceCredential
	closed  domain.CredentialID
}

func (b *transferBindings) RevokeActiveCredentialByWorkspace(_ context.Context, _ db.Tx, tenant uuid.UUID, id public.WorkspaceID, at time.Time) (domain.WorkspaceCredential, bool, error) {
	b.revoked = domain.WorkspaceCredential{
		ID: domain.NewCredentialID(), TenantID: tenant, WorkspaceID: id, NativeSessionID: new(uuid.NewV7()), RevokedAt: &at,
	}
	return b.revoked, true, nil
}

func (b *transferBindings) CloseCredential(id domain.CredentialID) {
	b.closed = id
}

func TestScopeTransferDoesNotDisconnectOnNoOpOrRollback(t *testing.T) {
	t.Parallel()
	owner := uuid.NewV7()
	for _, tc := range []struct {
		from, to domain.OwnerScope
	}{
		{domain.OwnerScopeUser, domain.OwnerScopeUser},
		{domain.OwnerScopeTenant, domain.OwnerScopeTenant},
		{domain.OwnerScopeUser, domain.OwnerScopeTenant},
		{domain.OwnerScopeTenant, domain.OwnerScopeUser},
	} {
		t.Run(string(tc.from)+" to "+string(tc.to), func(t *testing.T) {
			t.Parallel()
			base := shared.New(shared.Deps{TenantTx: dbtest.NewFakeTransactor(), Store: store.New()})
			bindings := &transferBindings{}
			failure := errors.New("cannot publish transactional access event")
			svc := New(Dependencies{Base: base, Credentials: credential.New(credential.Dependencies{
				Base: base, NativeStore: bindings, Connections: bindings, Events: &eventstest.FakePublisher{Err: failure},
			})})
			before, err := domain.NewRegistration(uuid.NewV7(), "work", tc.from, owner, base.Now())
			if err != nil {
				t.Fatal(err)
			}
			var targetOwner uuid.UUID
			if tc.to == domain.OwnerScopeUser {
				targetOwner = owner
			}
			got, err := svc.changeRegistration(t.Context(), before.TenantID, func(context.Context, db.Tx) (domain.Registration, error) {
				return before, nil
			}, func(record *domain.Registration) error {
				return record.TransferScope(tc.to, targetOwner)
			})
			if !bindings.closed.IsZero() {
				t.Fatal("disconnected a binding without a committed change")
			}
			if tc.from == tc.to {
				if err != nil || got.Registration != before || !bindings.revoked.ID.IsZero() {
					t.Fatalf("no-op transfer changed registration or revoked a binding: %+v, %v", got, err)
				}
				return
			}
			if !errors.Is(err, failure) || got != (domain.WorkspaceInfo{}) ||
				bindings.revoked.WorkspaceID != before.ID || bindings.revoked.TenantID != before.TenantID {
				t.Fatalf("transfer did not require transactional revocation for the locked registration: %+v, %v", got, err)
			}
		})
	}
}

func (d *changeDiscovery) Machine(context.Context, uuid.UUID, public.WorkspaceID) (shared.Machine, error) {
	d.probes++
	return shared.Machine{}, shared.Forbidden()
}

func (d *changeDiscovery) Machines(_ context.Context, tenant uuid.UUID, ids []public.WorkspaceID) map[public.WorkspaceID]shared.Machine {
	d.snapshots++
	route := shared.Route{Credential: domain.NewCredentialID(), Start: 1, Epoch: 1}
	return map[public.WorkspaceID]shared.Machine{ids[0]: route.Snapshot(tenant, ids[0], public.EnvironmentInfo{Availability: public.Online, Process: true})}
}

func TestWorkspaceDetailRejectsDeniedProbe(t *testing.T) {
	t.Parallel()
	svc := executionReaderService()
	svc.machines = &changeDiscovery{}
	record := domain.Registration{ID: public.NewWorkspaceID(), TenantID: uuid.NewV7(), Lifecycle: domain.Registered}
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), record.TenantID, public.PermUse)
	got, err := svc.describe(ctx, record)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if got != (domain.WorkspaceInfo{}) {
		t.Fatal("denied probe returned registration data", got)
	}
}

func (f *failedObservation) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	if err := f.failure; err != nil {
		f.failure = nil
		return err
	}
	return f.FakeTransactor.WithinTenantTx(ctx, tenant, opts, fn)
}

func TestWorkspaceChangeRequiresVerifiedDelivery(t *testing.T) {
	t.Parallel()
	saved := domain.Registration{ID: public.NewWorkspaceID(), TenantID: uuid.NewV7(), Lifecycle: domain.Registered, Name: "renamed"}
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), saved.TenantID, public.PermUse)
	lookup := &routeLookupError{errors.New("source query failed")}
	for _, tc := range []struct {
		name    string
		failure error
		recheck bool
	}{
		{"source unavailable", lookup, true},
		{"rollback failed", errors.Join(lookup, errors.New("rollback failed")), false},
		{"transaction failed", errors.New("commit failed"), false},
		{"membership denied", shared.Forbidden(), false},
		{"registration deleted", public.ErrNotFound(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := executionReaderService()
			tx := &failedObservation{FakeTransactor: dbtest.NewFakeTransactor(), failure: tc.failure}
			discovery := &changeDiscovery{}
			svc.Store, svc.Tx, svc.machines = store.New(), tx, discovery
			got, err := svc.describeChange(ctx, saved)
			if got != (domain.WorkspaceInfo{}) || discovery.snapshots != 1 || discovery.probes != 0 {
				t.Fatal("delivered an unverified registration or repeated discovery", got, discovery)
			}
			if tc.recheck {
				_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
				if len(tx.WriteCalls) != 1 || tx.WriteCalls[0].TenantID != saved.TenantID {
					t.Fatal("missing fresh tenant check")
				}
			} else if !errors.Is(err, tc.failure) || len(tx.WriteCalls) != 0 {
				t.Fatal("delivery failure was hidden or retried", err)
			}
		})
	}
}
