package connection_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type fakeCredLockStore struct {
	creds map[domain.CredentialID]domain.WorkspaceCredential
}

type readOnlyNativeVerifier struct {
	state     spi.NativeSessionState
	getCalls  int
	lockCalls int
}

func (f *fakeCredLockStore) LockCredentialDetail(_ context.Context, _ db.Tx, tenantID uuid.UUID, id domain.CredentialID) (store.LockedCredential, error) {
	c, ok := f.creds[id]
	if !ok || c.TenantID != tenantID || c.RevokedAt != nil {
		return store.LockedCredential{}, public.ErrCredentialRevoked()
	}
	return store.LockedCredential{
		WorkspaceID:     c.WorkspaceID,
		NativeSessionID: c.NativeSessionID,
		CreatedBy:       c.CreatedBy,
	}, nil
}

func (f *fakeCredLockStore) GetCredential(_ context.Context, _ db.Reader, tenantID uuid.UUID, id domain.CredentialID) (domain.WorkspaceCredential, error) {
	c, ok := f.creds[id]
	if !ok || c.TenantID != tenantID {
		return domain.WorkspaceCredential{}, public.ErrNotFound()
	}
	return c, nil
}

func (v *readOnlyNativeVerifier) GetNativeSessionTx(_ context.Context, _ db.GlobalReader, _ iampub.SessionID, _ time.Time) (spi.NativeSessionState, error) {
	v.getCalls++
	return v.state, nil
}

func (v *readOnlyNativeVerifier) LockAndBindLinkTenantTx(context.Context, db.GlobalTx, iampub.SessionID, iampub.UserID, iampub.TenantID, time.Time) (spi.NativeSessionState, error) {
	v.lockCalls++
	panic("read-only liveness revalidation must never acquire IAM write locks")
}

func TestNativeBindingRevalidationInLockDaemonLockSourceAndCredentialRevoked(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	tenantID, otherTenantID := uuid.NewV7(), uuid.NewV7()
	userID, otherUserID := uuid.NewV7(), uuid.NewV7()
	wsNative, wsStatic := public.NewWorkspaceID(), public.NewWorkspaceID()
	credNative, credStatic := domain.NewCredentialID(), domain.NewCredentialID()
	sessionID := iampub.NewSessionID()
	sidUUID := sessionID.UUID()

	credStore := &fakeCredLockStore{
		creds: map[domain.CredentialID]domain.WorkspaceCredential{
			credNative: {
				ID: credNative, TenantID: tenantID, WorkspaceID: wsNative,
				TokenPrefix: "native_session", Environment: iampub.EnvLive,
				CreatedBy: userID, CreatedAt: now, NativeSessionID: &sidUUID,
			},
			credStatic: {
				ID: credStatic, TenantID: tenantID, WorkspaceID: wsStatic,
				TokenPrefix: "mc_wk_live_test", Environment: iampub.EnvLive,
				CreatedBy: userID, CreatedAt: now,
			},
		},
	}

	activeState := spi.NativeSessionState{
		Found:          true,
		SessionID:      sessionID,
		UserID:         iampub.UserIDFromUUID(userID),
		Active:         true,
		ActiveTenantID: iampub.TenantIDFromUUID(otherTenantID), // CLI active team switch must not break bound link tenant!
		LinkTenantID:   iampub.TenantIDFromUUID(tenantID),
		ExpiresAt:      now.Add(time.Hour),
	}
	verifier := &readOnlyNativeVerifier{state: activeState}
	tx := dbtest.NewFakeTransactor()
	base := shared.New(shared.Deps{
		TenantTx: tx, CredStore: credStore, NativeSessions: verifier,
		Now: func() time.Time { return now },
	})
	svc := connection.New(base, nil)

	// 1. Legacy static mc_wk_* credential never queries native session verifier and stays active.
	gotWS, err := connection.LockDaemon(t.Context(), dbtest.FakeTx(), base, tenantID, credStatic)
	if err != nil || gotWS != wsStatic {
		t.Fatalf("LockDaemon(static) = (%v, %v), want %v", gotWS, err, wsStatic)
	}
	if err = base.LockSource(t.Context(), dbtest.FakeTx(), tenantID, wsStatic, credStatic); err != nil {
		t.Fatalf("LockSource(static) = %v", err)
	}
	revoked, err := svc.CredentialRevoked(t.Context(), tenantID, wsStatic, credStatic)
	if err != nil || revoked {
		t.Fatalf("CredentialRevoked(static) = (%t, %v), want (false, nil)", revoked, err)
	}
	if verifier.getCalls != 0 || verifier.lockCalls != 0 {
		t.Fatalf("static credential unexpectedly consulted verifier (get=%d, lock=%d)", verifier.getCalls, verifier.lockCalls)
	}

	// 2. Active native binding passes LockDaemon, LockSource, and CredentialRevoked read-only.
	gotWS, err = connection.LockDaemon(t.Context(), dbtest.FakeTx(), base, tenantID, credNative)
	if err != nil || gotWS != wsNative {
		t.Fatalf("LockDaemon(native active) = (%v, %v), want %v", gotWS, err, wsNative)
	}
	if err = base.LockSource(t.Context(), dbtest.FakeTx(), tenantID, wsNative, credNative); err != nil {
		t.Fatalf("LockSource(native active) = %v", err)
	}
	revoked, err = svc.CredentialRevoked(t.Context(), tenantID, wsNative, credNative)
	if err != nil || revoked {
		t.Fatalf("CredentialRevoked(native active) = (%t, %v), want (false, nil)", revoked, err)
	}
	if verifier.getCalls != 3 || verifier.lockCalls != 0 {
		t.Fatalf("expected 3 read-only GetNativeSessionTx calls and 0 write locks, got get=%d lock=%d", verifier.getCalls, verifier.lockCalls)
	}

	// 3. Any invalid parent native session state causes CredentialRevoked=true and LockDaemon/LockSource=CodeCredentialRevoked.
	for name, mutate := range map[string]func(*spi.NativeSessionState){
		"revoked":    func(s *spi.NativeSessionState) { s.Active = false },
		"not_found":  func(s *spi.NativeSessionState) { s.Found = false },
		"expired":    func(s *spi.NativeSessionState) { s.ExpiresAt = now },
		"team_drift": func(s *spi.NativeSessionState) { s.LinkTenantID = iampub.TenantIDFromUUID(otherTenantID) },
		"user_drift": func(s *spi.NativeSessionState) { s.UserID = iampub.UserIDFromUUID(otherUserID) },
		"session_id": func(s *spi.NativeSessionState) { s.SessionID = iampub.NewSessionID() },
	} {
		t.Run(name, func(t *testing.T) {
			st := activeState
			mutate(&st)
			verifier.state = st
			isRevoked, chkErr := svc.CredentialRevoked(t.Context(), tenantID, wsNative, credNative)
			if chkErr != nil || !isRevoked {
				t.Fatalf("CredentialRevoked(%s) = (%t, %v), want (true, nil)", name, isRevoked, chkErr)
			}
			_, lockErr := connection.LockDaemon(t.Context(), dbtest.FakeTx(), base, tenantID, credNative)
			_ = apperrtest.RequireCode(t, lockErr, public.CodeCredentialRevoked)
			srcErr := base.LockSource(t.Context(), dbtest.FakeTx(), tenantID, wsNative, credNative)
			_ = apperrtest.RequireCode(t, srcErr, public.CodeCredentialRevoked)
		})
	}

	// 4. Missing verifier fails closed for native bindings while keeping legacy static credentials working.
	base.SetNativeSessionVerifier(nil)
	_, err = connection.LockDaemon(t.Context(), dbtest.FakeTx(), base, tenantID, credNative)
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	_, err = svc.CredentialRevoked(t.Context(), tenantID, wsNative, credNative)
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	if _, err = connection.LockDaemon(t.Context(), dbtest.FakeTx(), base, tenantID, credStatic); err != nil {
		t.Fatalf("static credential failed when native verifier unset: %v", err)
	}
}
