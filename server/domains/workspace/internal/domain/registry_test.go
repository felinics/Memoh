package domain_test

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestPrivateVisibilityAndTransferRevision(t *testing.T) {
	t.Parallel()
	owner := domain.Caller{MemberID: uuid.NewV7(), Session: true}
	other := domain.Caller{MemberID: uuid.NewV7(), Session: true}
	key := domain.Caller{MemberID: owner.MemberID, TenantKey: true}
	r, err := domain.NewRegistration(uuid.NewV7(), "personal", "", owner.MemberID, time.Now())
	if err != nil || !r.VisibleTo(owner) || r.VisibleTo(other) || r.VisibleTo(key) || r.VisibleTo(domain.Caller{}) {
		t.Fatal("incorrect default visibility", r, err)
	}
	for _, revision := range []int64{1, 1} {
		if err = r.TransferScope(domain.OwnerScopeTenant, uuid.Nil()); err != nil || !r.VisibleTo(other) || !r.VisibleTo(key) || r.AccessRevision != revision || r.OwnerUserID != uuid.Nil() {
			t.Fatal("incorrect sharing transition", r, err)
		}
	}
	if err = r.TransferScope(domain.OwnerScopeUser, other.MemberID); err != nil || r.VisibleTo(owner) || !r.VisibleTo(other) || r.AccessRevision != 2 {
		t.Fatal("incorrect private transition", r, err)
	}
}

func TestWorkspaceRegistrationName(t *testing.T) {
	w, err := domain.NewRegistration(uuid.NewV7(), "  builder  ", domain.OwnerScopeUser, uuid.NewV7(), time.Now())
	if err != nil || w.Name != "builder" {
		t.Fatalf("NewRegistration = (%+v, %v)", w, err)
	}
	if _, err := domain.NewRegistration(uuid.NewV7(), " ", domain.OwnerScopeUser, uuid.NewV7(), time.Now()); err == nil {
		t.Fatal("blank Workspace name accepted")
	}
}

func TestRegistrationChangesFenceOfflineHandles(t *testing.T) {
	t.Parallel()
	w, err := domain.NewRegistration(uuid.NewV7(), "project", domain.OwnerScopeUser, uuid.NewV7(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var original domain.Run
	if err = original.BindRegistration(w.AccessRevision); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		change   domain.Change
		state    domain.Lifecycle
		revision int64
	}{
		{domain.Rename, domain.Registered, 0},
		{domain.Disable, domain.Disabled, 1},
		{domain.Disable, domain.Disabled, 1},
		{domain.Enable, domain.Registered, 1},
		{domain.Delete, domain.Deleted, 2},
	} {
		if err = w.Apply(step.change, "renamed"); err != nil || w.Lifecycle != step.state || w.AccessRevision != step.revision {
			t.Fatalf("%s: unexpected registration %+v, %v", step.change, w, err)
		}
		var want error
		if step.revision != 0 {
			want = public.ErrWorkspaceRestarted
		}
		if err = original.BindRegistration(w.AccessRevision); !errors.Is(err, want) {
			t.Fatalf("offline handle after %s: got %v, want %v", step.change, err, want)
		}
	}
	_ = apperrtest.RequireCode(t, w.Apply(domain.Enable, ""), public.CodeNotFound)
}
