package nativesession

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	iamspi "github.com/felinics/memoh/v2/server/domains/iam/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// IssueNativeTicket mints a short-lived audience-bound ticket (API, CONNECTOR, or LINK)
// from an active native root grant without extending the parent native session's idle expiry.
func (s *Service) IssueNativeTicket(ctx context.Context, in public.IssueNativeTicketInput) (public.IssuedNativeTicket, error) {
	if err := validateIssueNativeTicketInput(in); err != nil {
		return public.IssuedNativeTicket{}, err
	}
	if s.store == nil {
		return public.IssuedNativeTicket{}, shared.NotConfigured("native session repository")
	}
	prefix, err := domain.NativeTicketTokenPrefix(in.Audience, s.policy.ActiveCredentialEnvironment())
	if err != nil {
		return public.IssuedNativeTicket{}, err
	}
	rawToken, _, digest, err := crypto.GenerateStructuredToken(prefix, domain.NativeTicketRandomLen)
	if err != nil {
		return public.IssuedNativeTicket{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to generate native ticket")
	}

	var out public.IssuedNativeTicket
	err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var txErr error
		out, txErr = s.issueNativeTicketTx(txCtx, tx, in, rawToken, digest[:])
		return txErr
	})
	if err != nil {
		return public.IssuedNativeTicket{}, err
	}
	return out, nil
}

func (s *Service) issueNativeTicketTx(
	txCtx context.Context,
	tx db.GlobalTx,
	in public.IssueNativeTicketInput,
	rawToken string,
	digest []byte,
) (public.IssuedNativeTicket, error) {
	now := s.clock.Now()
	sess, err := s.lockActiveNativeSessionTx(txCtx, tx, in.UserID, in.SessionID, in.ExpectedContextGeneration, true, now)
	if err != nil {
		return public.IssuedNativeTicket{}, err
	}
	pending, err := s.store.GetPendingConfirmation(txCtx, tx, in.SessionID)
	if err != nil {
		return public.IssuedNativeTicket{}, err
	}
	if gateErr := authorizePendingTicket(pending, sess, in); gateErr != nil {
		return public.IssuedNativeTicket{}, gateErr
	}
	resolvedTenant, hasTenant, err := s.resolveTicketTenantTx(txCtx, tx, in, sess)
	if err != nil {
		return public.IssuedNativeTicket{}, err
	}
	var targetTenant *public.TenantID
	if hasTenant {
		targetTenant = &resolvedTenant
	}
	expiresAt, ok := domain.ComputeNativeTicketExpiry(in.Audience, now, sess.ExpiresAt, sess.AbsoluteExpiresAt)
	if pending != nil && pending.ConfirmExpiresAt.Before(expiresAt) {
		expiresAt = pending.ConfirmExpiresAt
	}
	if !ok {
		return public.IssuedNativeTicket{}, apperr.New(apperr.KindUnauthenticated, public.CodeNativeSessionExpired, "native session has expired")
	}
	ticketID := uuid.NewV7()
	if insertErr := s.store.InsertNativeTicket(txCtx, tx, domain.NativeTicketRecord{
		ID:                    ticketID,
		TokenSHA256:           digest,
		SessionID:             sess.ID,
		UserID:                in.UserID,
		TenantID:              targetTenant,
		Audience:              in.Audience,
		ContextGeneration:     sess.ContextGeneration,
		WorkspaceCredentialID: in.WorkspaceCredentialID,
		ExpiresAt:             expiresAt,
		CreatedAt:             now,
	}); insertErr != nil {
		return public.IssuedNativeTicket{}, insertErr
	}
	return public.IssuedNativeTicket{
		AccessToken:       rawToken,
		TicketID:          public.NativeTicketIDFromUUID(ticketID),
		TenantID:          resolvedTenant,
		ContextGeneration: sess.ContextGeneration,
		ExpiresAt:         expiresAt,
	}, nil
}

func (s *Service) lockActiveNativeSessionTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	sessionID public.SessionID,
	expectedGeneration int64,
	forShare bool,
	now time.Time,
) (domain.NativeSessionRecord, error) {
	var (
		user    public.User
		userErr error
	)
	if forShare {
		user, userErr = s.store.LockCustomerForShare(ctx, tx, userID)
	} else {
		user, userErr = s.store.LockCustomer(ctx, tx, userID)
	}
	if userErr != nil {
		if shared.HasCode(userErr, public.CodeUserNotFound) {
			return domain.NativeSessionRecord{}, apperr.New(apperr.KindUnauthenticated, public.CodeUserInactive, "account is not active")
		}
		return domain.NativeSessionRecord{}, userErr
	}
	if user.Status != public.UserActive {
		return domain.NativeSessionRecord{}, apperr.New(apperr.KindUnauthenticated, public.CodeUserInactive, "account is not active")
	}
	var (
		sess    domain.NativeSessionRecord
		sessErr error
	)
	if forShare {
		sess, sessErr = s.store.LockNativeSessionByIDForShare(ctx, tx, sessionID.UUID())
	} else {
		sess, sessErr = s.store.LockNativeSessionByID(ctx, tx, sessionID.UUID())
	}
	if sessErr != nil {
		if shared.HasCode(sessErr, public.CodeSessionNotFound) {
			return domain.NativeSessionRecord{}, apperr.New(apperr.KindUnauthenticated, public.CodeNativeSessionRevoked, "native session is not active")
		}
		return domain.NativeSessionRecord{}, sessErr
	}
	if sess.UserID != userID || sess.RevokedAt != nil {
		return domain.NativeSessionRecord{}, apperr.New(apperr.KindUnauthenticated, public.CodeNativeSessionRevoked, "native session has been revoked")
	}
	if !now.Before(sess.ExpiresAt) || !now.Before(sess.AbsoluteExpiresAt) {
		return domain.NativeSessionRecord{}, apperr.New(apperr.KindUnauthenticated, public.CodeNativeSessionExpired, "native session has expired")
	}
	if expectedGeneration > 0 && sess.ContextGeneration != expectedGeneration {
		return domain.NativeSessionRecord{}, apperr.New(apperr.KindConflict, public.CodeNativeContextGenerationMismatch, "native session context generation mismatch")
	}
	return sess, nil
}

// SwitchNativeTeam verifies live team membership and expected_context_generation,
// atomically switches active_tenant_id, and increments context_generation.
func (s *Service) SwitchNativeTeam(ctx context.Context, in public.SwitchNativeTeamInput) (public.SwitchedNativeTeam, error) {
	if err := validateSwitchNativeTeamInput(in); err != nil {
		return public.SwitchedNativeTeam{}, err
	}
	if s.store == nil {
		return public.SwitchedNativeTeam{}, shared.NotConfigured("native session repository")
	}

	var out public.SwitchedNativeTeam
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var txErr error
		out, txErr = s.switchNativeTeamTx(txCtx, tx, in)
		return txErr
	})
	if err != nil {
		return public.SwitchedNativeTeam{}, err
	}
	return out, nil
}

func validateSwitchNativeTeamInput(in public.SwitchNativeTeamInput) error {
	v := apperr.NewValidator(public.CodeInvalidInput, "valid native team switch parameters are required")
	if in.UserID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if in.SessionID.IsZero() {
		v.Add("session_id", apperr.ViolationRequired, "session_id is required")
	}
	if in.TargetTenantID.IsZero() {
		v.Add("target_tenant_id", apperr.ViolationRequired, "target_tenant_id is required")
	}
	if in.ExpectedContextGeneration < 1 {
		v.Add("expected_context_generation", apperr.ViolationMinValue, "expected_context_generation must be at least 1")
	}
	return v.Err()
}

func (s *Service) switchNativeTeamTx(txCtx context.Context, tx db.GlobalTx, in public.SwitchNativeTeamInput) (public.SwitchedNativeTeam, error) {
	now := s.clock.Now()
	sess, err := s.lockActiveNativeSessionTx(txCtx, tx, in.UserID, in.SessionID, in.ExpectedContextGeneration, false, now)
	if err != nil {
		return public.SwitchedNativeTeam{}, err
	}
	if err := s.requireConfirmed(txCtx, tx, in.SessionID); err != nil {
		return public.SwitchedNativeTeam{}, err
	}
	if memErr := s.verifyActiveMemberInTx(txCtx, tx, in.TargetTenantID, in.UserID); memErr != nil {
		return public.SwitchedNativeTeam{}, memErr
	}
	tenantID, nextGen, updErr := s.store.UpdateNativeSessionActiveTeam(
		txCtx, tx, sess.ID, in.UserID, in.TargetTenantID, in.ExpectedContextGeneration,
	)
	if updErr != nil {
		return public.SwitchedNativeTeam{}, updErr
	}
	if _, delErr := s.store.DeleteUserFacingNativeTicketsBySession(txCtx, tx, in.UserID, sess.ID); delErr != nil {
		return public.SwitchedNativeTeam{}, delErr
	}
	tenantUUID := tenantID.UUID()
	if auditErr := s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
		ID:              uuid.NewV7(),
		OccurredAt:      now,
		ActorType:       shared.SecurityActorCustomer,
		ActorID:         new(in.UserID.UUID()),
		ContextTenantID: &tenantUUID,
		Action:          shared.AuditNativeSessionTeamSwitch,
		TargetType:      shared.AuditTargetSession,
		TargetID:        in.SessionID.String(),
		Outcome:         shared.SecurityOutcomeSuccess,
	}); auditErr != nil {
		return public.SwitchedNativeTeam{}, auditErr
	}
	return public.SwitchedNativeTeam{
		TenantID:          tenantID,
		ContextGeneration: nextGen,
	}, nil
}

// RevokeNativeSession revokes exactly the caller's single native session (never other devices),
// deletes its tickets, invokes NativeSessionRevocationHooks inside the same transaction, and
// executes post-commit notifications strictly after commit.
func (s *Service) RevokeNativeSession(ctx context.Context, userID public.UserID, callerSessionID, requestedSessionID public.SessionID) (bool, error) {
	v := apperr.NewValidator(public.CodeInvalidInput, "user_id and session_id are required")
	if userID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if callerSessionID.IsZero() || requestedSessionID.IsZero() {
		v.Add("session_id", apperr.ViolationRequired, "session_id is required")
	}
	if err := v.Err(); err != nil {
		return false, err
	}
	if callerSessionID != requestedSessionID {
		return false, apperr.New(apperr.KindPermissionDenied, public.CodeTenantForbidden, "native root grant can only revoke its own session")
	}
	if s.store == nil {
		return false, shared.NotConfigured("native session repository")
	}

	var (
		revoked     bool
		revInfo     store.RevokedSessionInfo
		postCommits []iamspi.PostCommitFunc
	)
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		revoked, revInfo, postCommits = false, store.RevokedSessionInfo{}, nil
		now := s.clock.Now()
		if _, lockErr := s.store.LockCustomer(txCtx, tx, userID); lockErr != nil {
			if shared.HasCode(lockErr, public.CodeUserNotFound) {
				return nil
			}
			return lockErr
		}
		var (
			found bool
			txErr error
		)
		revInfo, found, postCommits, txErr = s.nativeRevoker.RevokeSingleSessionTx(txCtx, tx, userID, requestedSessionID.UUID(), now)
		if txErr != nil || !found {
			return txErr
		}
		revoked = true
		return s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
			ID:         uuid.NewV7(),
			OccurredAt: now,
			ActorType:  shared.SecurityActorCustomer,
			ActorID:    new(userID.UUID()),
			Action:     shared.AuditNativeSessionRevoke,
			TargetType: shared.AuditTargetSession,
			TargetID:   requestedSessionID.String(),
			Outcome:    shared.SecurityOutcomeSuccess,
		})
	})
	if err != nil {
		return false, err
	}
	if revoked {
		s.nativeRevoker.RunPostCommit(ctx, []store.RevokedSessionInfo{revInfo}, postCommits)
	}
	return revoked, nil
}

// GetNativeSessionTx implements iamspi.NativeSessionTxReader.
func (s *Service) GetNativeSessionTx(ctx context.Context, r db.GlobalReader, sessionID public.SessionID) (iamspi.NativeSessionSnapshot, error) {
	if sessionID.IsZero() {
		return iamspi.NativeSessionSnapshot{}, domain.FieldError("session_id", apperr.ViolationRequired, "session_id is required")
	}
	if s == nil || s.store == nil {
		return iamspi.NativeSessionSnapshot{}, shared.NotConfigured("native session repository")
	}
	rec, found, err := s.store.GetNativeSessionSnapshot(ctx, r, sessionID)
	if err != nil {
		return iamspi.NativeSessionSnapshot{}, err
	}
	if !found {
		return iamspi.NativeSessionSnapshot{Found: false}, nil
	}
	return toSPISnapshot(rec, true), nil
}

// ListNativeSessionAuthSnapshots resolves workspace permissions in the caller's read scope.
func (s *Service) ListNativeSessionAuthSnapshots(
	ctx context.Context, r db.Reader, tenantID public.TenantID, sessionIDs []public.SessionID,
) (map[public.SessionID]iamspi.NativeSessionAuthSnapshot, error) {
	if tenantID.IsZero() {
		return nil, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	ids := shared.DedupeIDs(sessionIDs, public.SessionID.IsZero)
	if len(ids) == 0 {
		return map[public.SessionID]iamspi.NativeSessionAuthSnapshot{}, nil
	}
	if s.store == nil || s.policy == nil {
		return nil, shared.NotConfigured("native session authorization")
	}
	rows, err := s.store.ListNativeSessionAuthSnapshots(ctx, r, tenantID, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[public.SessionID]iamspi.NativeSessionAuthSnapshot, len(rows))
	for _, row := range rows {
		row.CanUse, row.CanManage = shared.WorkspacePermissions(s.policy, row.Role)
		out[row.SessionID] = row
	}
	return out, nil
}

// LockAndSetNativeLinkTenantTx implements iamspi.NativeSessionLinkCoordinator, strictly preserving
// iam_users -> iam_sessions lock order before peer domains lock workspace tables.
func (s *Service) LockAndSetNativeLinkTenantTx(
	ctx context.Context,
	tx db.GlobalTx,
	sessionID public.SessionID,
	expectedUserID public.UserID,
	tenantID public.TenantID,
	now time.Time,
) (iamspi.NativeSessionSnapshot, error) {
	if err := validateLinkCoordinatorInputs(sessionID, expectedUserID); err != nil {
		return iamspi.NativeSessionSnapshot{}, err
	}
	if s == nil || s.store == nil {
		return iamspi.NativeSessionSnapshot{}, shared.NotConfigured("native session repository")
	}
	user, err := s.store.LockCustomer(ctx, tx, expectedUserID)
	if err != nil {
		if shared.HasCode(err, public.CodeUserNotFound) {
			return iamspi.NativeSessionSnapshot{}, apperr.New(apperr.KindUnauthenticated, public.CodeUserInactive, "account is not active")
		}
		return iamspi.NativeSessionSnapshot{}, err
	}
	if user.Status != public.UserActive {
		return iamspi.NativeSessionSnapshot{}, apperr.New(apperr.KindUnauthenticated, public.CodeUserInactive, "account is not active")
	}
	sess, err := s.store.LockNativeSessionByID(ctx, tx, sessionID.UUID())
	if err != nil {
		return iamspi.NativeSessionSnapshot{}, err
	}
	if sess.UserID != expectedUserID {
		return iamspi.NativeSessionSnapshot{}, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "native session not found")
	}
	sess.UserStatus = user.Status
	if activeErr := requireActiveNativeSession(sess, now); activeErr != nil {
		return iamspi.NativeSessionSnapshot{}, activeErr
	}
	if gateErr := s.requireConfirmed(ctx, tx, sessionID); gateErr != nil {
		return iamspi.NativeSessionSnapshot{}, gateErr
	}
	updated, err := s.store.UpdateNativeSessionLinkTenant(ctx, tx, sess.ID, expectedUserID, tenantID)
	if err != nil {
		return iamspi.NativeSessionSnapshot{}, err
	}
	updated.UserStatus = user.Status
	snap := toSPISnapshot(updated, true)
	if sess.LinkTenantID != nil {
		snap.PreviousLinkTenantID = *sess.LinkTenantID
	}
	return snap, nil
}

func validateLinkCoordinatorInputs(sessionID public.SessionID, expectedUserID public.UserID) error {
	v := apperr.NewValidator(public.CodeInvalidInput, "session_id and expected_user_id are required")
	if sessionID.IsZero() {
		v.Add("session_id", apperr.ViolationRequired, "session_id is required")
	}
	if expectedUserID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	return v.Err()
}

func requireActiveNativeSession(sess domain.NativeSessionRecord, now time.Time) error {
	if sess.RevokedAt != nil {
		return apperr.New(apperr.KindUnauthenticated, public.CodeNativeSessionRevoked, "native session has been revoked")
	}
	if !sess.IsActiveAt(now) {
		return apperr.New(apperr.KindUnauthenticated, public.CodeNativeSessionExpired, "native session has expired")
	}
	return nil
}

func validateIssueNativeTicketInput(in public.IssueNativeTicketInput) error {
	v := apperr.NewValidator(public.CodeInvalidInput, "valid native ticket request parameters are required")
	if in.UserID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if in.SessionID.IsZero() {
		v.Add("session_id", apperr.ViolationRequired, "session_id is required")
	}
	if !in.Audience.Valid() {
		v.Add("audience", apperr.ViolationInvalidEnum, "valid audience (API, CONNECTOR, or LINK) is required")
	}
	if in.ExpectedContextGeneration < 1 {
		v.Add("expected_context_generation", apperr.ViolationMinValue, "expected_context_generation must be at least 1")
	}
	if in.TenantID != nil && in.TenantID.IsZero() {
		v.Add("tenant_id", apperr.ViolationInvalidFormat, "valid tenant_id is required")
	}
	switch in.Audience {
	case public.NativeTicketAudienceLink:
		if in.WorkspaceCredentialID == nil || *in.WorkspaceCredentialID == uuid.Nil() {
			v.Add("workspace_credential_id", apperr.ViolationRequired, "workspace_credential_id is required for LINK tickets")
		}
	case public.NativeTicketAudienceAPI, public.NativeTicketAudienceConnector:
		if in.WorkspaceCredentialID != nil && *in.WorkspaceCredentialID != uuid.Nil() {
			v.Add("workspace_credential_id", apperr.ViolationNotAllowed, "workspace_credential_id is only permitted for LINK tickets")
		}
	}
	return v.Err()
}

func (s *Service) resolveTicketTenantTx(
	ctx context.Context,
	tx db.GlobalTx,
	in public.IssueNativeTicketInput,
	sess domain.NativeSessionRecord,
) (public.TenantID, bool, error) {
	switch in.Audience {
	case public.NativeTicketAudienceAPI:
		return s.resolveUserTicketTenantTx(ctx, tx, in, sess, false)
	case public.NativeTicketAudienceConnector:
		return s.resolveUserTicketTenantTx(ctx, tx, in, sess, true)
	case public.NativeTicketAudienceLink:
		return s.resolveLinkTicketTenantTx(ctx, tx, in, sess)
	default:
		return public.TenantID{}, false, domain.FieldError("audience", apperr.ViolationInvalidEnum, "unsupported native ticket audience")
	}
}

func (s *Service) resolveUserTicketTenantTx(
	ctx context.Context,
	tx db.GlobalTx,
	in public.IssueNativeTicketInput,
	sess domain.NativeSessionRecord,
	required bool,
) (public.TenantID, bool, error) {
	target := in.TenantID
	if target == nil {
		target = sess.ActiveTenantID
	}
	if target == nil {
		if required {
			return public.TenantID{}, false, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required for CONNECTOR tickets")
		}
		return public.TenantID{}, false, nil
	}
	if err := s.verifyActiveMemberInTx(ctx, tx, *target, in.UserID); err != nil {
		return public.TenantID{}, false, err
	}
	return *target, true, nil
}

func (s *Service) resolveLinkTicketTenantTx(
	ctx context.Context,
	tx db.GlobalTx,
	in public.IssueNativeTicketInput,
	sess domain.NativeSessionRecord,
) (public.TenantID, bool, error) {
	if sess.LinkTenantID == nil {
		return public.TenantID{}, false, apperr.New(apperr.KindPrecondition, public.CodeNativeLinkNotBound, "native session is not bound to a workspace link tenant")
	}
	target := in.TenantID
	if target == nil {
		target = sess.LinkTenantID
	}
	if *target != *sess.LinkTenantID {
		return public.TenantID{}, false, domain.TenantForbidden()
	}
	if err := s.verifyActiveMemberInTx(ctx, tx, *target, in.UserID); err != nil {
		return public.TenantID{}, false, err
	}
	if err := s.verifyLinkCredentialTx(ctx, tx, *target, public.SessionIDFromUUID(sess.ID), *in.WorkspaceCredentialID); err != nil {
		return public.TenantID{}, false, err
	}
	return *target, true, nil
}

func (s *Service) verifyLinkCredentialTx(
	ctx context.Context,
	tx db.GlobalTx,
	tenantID public.TenantID,
	sessionID public.SessionID,
	workspaceCredentialID uuid.UUID,
) error {
	if s.linkCredChecker == nil {
		return shared.NotConfigured("native link credential checker")
	}
	var valid bool
	if err := db.WithTenantReadScope(ctx, tx, tenantID.UUID(), func(tenantCtx context.Context, r db.Reader) error {
		var checkErr error
		valid, checkErr = s.linkCredChecker.VerifyNativeLinkCredentialTx(tenantCtx, r, tenantID, sessionID, workspaceCredentialID)
		return checkErr
	}); err != nil {
		return err
	}
	if !valid {
		return apperr.New(apperr.KindPermissionDenied, public.CodeNativeLinkCredentialInvalid, "workspace credential is not actively bound to this native session")
	}
	return nil
}

func toSPISnapshot(rec domain.NativeSessionRecord, found bool) iamspi.NativeSessionSnapshot {
	snap := iamspi.NativeSessionSnapshot{
		Found:             found,
		SessionID:         public.SessionIDFromUUID(rec.ID),
		UserID:            rec.UserID,
		UserStatus:        rec.UserStatus,
		ContextGeneration: rec.ContextGeneration,
		ExpiresAt:         rec.ExpiresAt.UTC(),
		AbsoluteExpiresAt: rec.AbsoluteExpiresAt.UTC(),
		RevokedAt:         rec.RevokedAt,
	}
	if rec.ActiveTenantID != nil {
		snap.ActiveTenantID = *rec.ActiveTenantID
	}
	if rec.LinkTenantID != nil {
		snap.LinkTenantID = *rec.LinkTenantID
	}
	return snap
}
