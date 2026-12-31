package spi_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	wspub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	wsspi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

type stubNativeBindingRevoker struct {
	revoked  wsspi.RevokedNativeBinding
	notified []wsspi.RevokedNativeBinding
}

type stubNativeSessionVerifier struct {
	state wsspi.NativeSessionState
}

func (s *stubNativeBindingRevoker) RevokeMemberBindingsTx(context.Context, db.Tx, iampub.TenantID, iampub.UserID, bool) ([]wsspi.RevokedNativeBinding, error) {
	return []wsspi.RevokedNativeBinding{s.revoked}, nil
}

func (s *stubNativeSessionVerifier) ListNativeSessionAuthSnapshots(context.Context, db.Reader, iampub.TenantID, []iampub.SessionID, time.Time) (map[iampub.SessionID]wsspi.NativeSessionState, error) {
	return map[iampub.SessionID]wsspi.NativeSessionState{s.state.SessionID: s.state}, nil
}

func (s *stubNativeBindingRevoker) RevokeNativeBindingTx(
	_ context.Context,
	_ db.Tx,
	tenantID iampub.TenantID,
	sessionID iampub.SessionID,
	revokedAt time.Time,
) (wsspi.RevokedNativeBinding, error) {
	out := s.revoked
	out.TenantID = tenantID
	out.NativeSessionID = sessionID
	out.RevokedAt = revokedAt
	return out, nil
}

func (s *stubNativeBindingRevoker) NotifyNativeBindingRevoked(_ context.Context, binding wsspi.RevokedNativeBinding) error {
	s.notified = append(s.notified, binding)
	return nil
}

func (s *stubNativeSessionVerifier) GetNativeSessionTx(
	_ context.Context,
	_ db.GlobalReader,
	_ iampub.SessionID,
	_ time.Time,
) (wsspi.NativeSessionState, error) {
	return s.state, nil
}

func (s *stubNativeSessionVerifier) LockAndBindLinkTenantTx(
	_ context.Context,
	_ db.GlobalTx,
	sessionID iampub.SessionID,
	expectedUserID iampub.UserID,
	tenantID iampub.TenantID,
	_ time.Time,
) (wsspi.NativeSessionState, error) {
	out := s.state
	out.SessionID = sessionID
	out.UserID = expectedUserID
	out.LinkTenantID = tenantID
	return out, nil
}

func TestWorkspaceNativeBindingSPIContracts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	tenantID := iampub.NewTenantID()
	userID := iampub.NewUserID()
	sessionID := iampub.NewSessionID()
	wsID := wspub.NewWorkspaceID()
	credID := uuid.NewV7()

	var revoker wsspi.NativeBindingRevoker = &stubNativeBindingRevoker{
		revoked: wsspi.RevokedNativeBinding{
			Revoked:      true,
			WorkspaceID:  wsID,
			CredentialID: credID,
		},
	}
	revoked, err := revoker.RevokeNativeBindingTx(t.Context(), dbtest.FakeTx(), tenantID, sessionID, now)
	if err != nil {
		t.Fatalf("RevokeNativeBindingTx: %v", err)
	}
	if !revoked.Revoked || revoked.TenantID != tenantID || revoked.WorkspaceID != wsID ||
		revoked.CredentialID != credID || revoked.NativeSessionID != sessionID || !revoked.RevokedAt.Equal(now) {
		t.Fatalf("unexpected revoked binding: %+v", revoked)
	}
	if notifyErr := revoker.NotifyNativeBindingRevoked(t.Context(), revoked); notifyErr != nil {
		t.Fatalf("NotifyNativeBindingRevoked: %v", notifyErr)
	}

	var verifier wsspi.NativeSessionVerifier = &stubNativeSessionVerifier{
		state: wsspi.NativeSessionState{
			Found:             true,
			SessionID:         sessionID,
			UserID:            userID,
			Active:            true,
			ActiveTenantID:    tenantID,
			ContextGeneration: 1,
			ExpiresAt:         now.Add(time.Hour),
		},
	}
	got, err := verifier.GetNativeSessionTx(t.Context(), dbtest.FakeGlobalTx(), sessionID, now)
	if err != nil {
		t.Fatalf("GetNativeSessionTx: %v", err)
	}
	if !got.Found || !got.Active || got.ContextGeneration != 1 {
		t.Fatalf("unexpected native session state: %+v", got)
	}
	bound, err := verifier.LockAndBindLinkTenantTx(t.Context(), dbtest.FakeGlobalTx(), sessionID, userID, tenantID, now)
	if err != nil {
		t.Fatalf("LockAndBindLinkTenantTx: %v", err)
	}
	if bound.LinkTenantID != tenantID || bound.UserID != userID {
		t.Fatalf("unexpected bound native session state: %+v", bound)
	}
}
