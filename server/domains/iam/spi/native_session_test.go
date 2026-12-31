package spi_test

import (
	"context"
	"slices"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type stubLinkCredChecker struct {
	id string
}

func (stubLinkCredChecker) VerifyNativeLinkCredentialTx(context.Context, db.Reader, iampub.TenantID, iampub.SessionID, uuid.UUID) (bool, error) {
	return true, nil
}

func TestNativeSessionAuthSnapshotIsActiveAt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	snap := iamspi.NativeSessionAuthSnapshot{
		SessionID: iampub.NewSessionID(), UserID: iampub.NewUserID(), SessionSource: "native",
		LinkTenantID: iampub.NewTenantID(), UserStatus: iampub.UserActive,
		Role: iampub.RoleMember, CanUse: true, ExpiresAt: now.Add(time.Second),
	}
	if !snap.IsActiveAt(now) || snap.IsActiveAt(snap.ExpiresAt) || snap.IsActiveAt(now.Add(time.Minute)) {
		t.Fatal("session must be active only strictly before expiration")
	}
	for name, mutate := range map[string]func(*iamspi.NativeSessionAuthSnapshot){
		"browser":    func(s *iamspi.NativeSessionAuthSnapshot) { s.SessionSource = "browser" },
		"revoked":    func(s *iamspi.NativeSessionAuthSnapshot) { s.RevokedAt = &now },
		"suspended":  func(s *iamspi.NativeSessionAuthSnapshot) { s.UserStatus = iampub.UserSuspended },
		"no session": func(s *iamspi.NativeSessionAuthSnapshot) { s.SessionID = iampub.SessionID{} },
		"no user":    func(s *iamspi.NativeSessionAuthSnapshot) { s.UserID = iampub.UserID{} },
	} {
		invalid := snap
		mutate(&invalid)
		if invalid.IsActiveAt(now) {
			t.Errorf("%s: unexpected active snapshot", name)
		}
	}
}

func TestNativeSessionSnapshotIsActiveAt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	revokedAt := now.Add(-time.Minute)
	active := iamspi.NativeSessionSnapshot{
		Found:             true,
		SessionID:         iampub.NewSessionID(),
		UserID:            iampub.NewUserID(),
		UserStatus:        iampub.UserActive,
		ActiveTenantID:    iampub.NewTenantID(),
		LinkTenantID:      iampub.NewTenantID(),
		ContextGeneration: 2,
		ExpiresAt:         now.Add(time.Hour),
		AbsoluteExpiresAt: now.Add(24 * time.Hour),
	}

	if !active.IsActiveAt(now) {
		t.Fatal("expected active native session snapshot to report IsActiveAt=true")
	}

	cases := []struct {
		name   string
		mutate func(*iamspi.NativeSessionSnapshot)
	}{
		{name: "not_found", mutate: func(s *iamspi.NativeSessionSnapshot) { s.Found = false }},
		{name: "suspended_user", mutate: func(s *iamspi.NativeSessionSnapshot) { s.UserStatus = iampub.UserSuspended }},
		{name: "revoked", mutate: func(s *iamspi.NativeSessionSnapshot) { s.RevokedAt = &revokedAt }},
		{name: "expired_at_boundary", mutate: func(s *iamspi.NativeSessionSnapshot) { s.ExpiresAt = now }},
		{name: "absolute_expired", mutate: func(s *iamspi.NativeSessionSnapshot) { s.AbsoluteExpiresAt = now }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			snap := active
			tc.mutate(&snap)
			if snap.IsActiveAt(now) {
				t.Fatalf("case %s: expected IsActiveAt=false", tc.name)
			}
		})
	}
}

func TestMergeExtensionsNativeSessionRevocationHooks(t *testing.T) {
	t.Parallel()

	var order []string
	hook1 := func(context.Context, db.GlobalTx, iamspi.NativeSessionRevocationTarget) (iamspi.PostCommitFunc, error) {
		order = append(order, "tx-1")
		return func(context.Context) error {
			order = append(order, "commit-1")
			return nil
		}, nil
	}
	hook2 := func(context.Context, db.GlobalTx, iamspi.NativeSessionRevocationTarget) (iamspi.PostCommitFunc, error) {
		order = append(order, "tx-2")
		return func(context.Context) error {
			order = append(order, "commit-2")
			return nil
		}, nil
	}

	merged := iamspi.MergeExtensions(
		iamspi.Extension{NativeSessionRevocationHooks: []iamspi.NativeSessionRevocationHook{nil, hook1}},
		iamspi.Extension{NativeSessionRevocationHooks: []iamspi.NativeSessionRevocationHook{hook2, nil}},
	)
	if len(merged.NativeSessionRevocationHooks) != 2 {
		t.Fatalf("merged hook count = %d, want 2", len(merged.NativeSessionRevocationHooks))
	}

	target := iamspi.NativeSessionRevocationTarget{
		SessionID:    iampub.NewSessionID(),
		UserID:       iampub.NewUserID(),
		LinkTenantID: iampub.NewTenantID(),
		RevokedAt:    time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC),
	}
	callbacks := make([]iamspi.PostCommitFunc, 0, len(merged.NativeSessionRevocationHooks))
	for _, hook := range merged.NativeSessionRevocationHooks {
		cb, err := hook(t.Context(), dbtest.FakeGlobalTx(), target)
		if err != nil {
			t.Fatalf("hook returned unexpected error: %v", err)
		}
		callbacks = append(callbacks, cb)
	}
	for _, cb := range callbacks {
		if err := cb(t.Context()); err != nil {
			t.Fatalf("post-commit callback returned unexpected error: %v", err)
		}
	}
	want := []string{"tx-1", "tx-2", "commit-1", "commit-2"}
	if len(order) != len(want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order[%d] = %q, want %q (all=%v)", i, order[i], want[i], order)
		}
	}
}

func TestPostCommitCollectorAndLinkCredentialCheckerMerge(t *testing.T) {
	t.Parallel()

	var collector iamspi.PostCommitCollector
	ctx := iamspi.WithPostCommitCollector(t.Context(), &collector)

	var calls []string
	iamspi.RecordPostCommit(ctx, nil)
	iamspi.RecordPostCommit(ctx, func(context.Context) error {
		calls = append(calls, "first")
		return nil
	})
	iamspi.RecordPostCommit(ctx, func(context.Context) error {
		calls = append(calls, "second")
		return nil
	})
	iamspi.RecordPostCommit(t.Context(), func(context.Context) error {
		calls = append(calls, "unattached")
		return nil
	})

	cbs := collector.Callbacks()
	if len(cbs) != 2 {
		t.Fatalf("collected callbacks = %d, want 2", len(cbs))
	}
	for _, cb := range cbs {
		if err := cb(t.Context()); err != nil {
			t.Fatalf("callback err = %v", err)
		}
	}
	if !slices.Equal(calls, []string{"first", "second"}) {
		t.Fatalf("calls = %v, want [first second]", calls)
	}
	if again := collector.Callbacks(); len(again) != 0 {
		t.Fatalf("expected collector to clear after Callbacks(), got %d", len(again))
	}

	c1 := stubLinkCredChecker{id: "first"}
	c2 := stubLinkCredChecker{id: "second"}
	merged := iamspi.MergeExtensions(
		iamspi.Extension{NativeLinkCredentialChecker: c1},
		iamspi.Extension{},
		iamspi.Extension{NativeLinkCredentialChecker: c2},
	)
	got, ok := merged.NativeLinkCredentialChecker.(stubLinkCredChecker)
	if !ok || got.id != "second" {
		t.Fatalf("merged NativeLinkCredentialChecker = %#v, want second", merged.NativeLinkCredentialChecker)
	}
}
