package identity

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
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
)

const procListSessions = "/memoh.iam.v1.AccountService/ListSessions"

// ListSessions returns a keyset-paginated page of live sessions owned by the authenticated customer.
func (s *Service) ListSessions(ctx context.Context, in public.ListSessionsInput) (public.ListSessionsResult, error) {
	if err := validateListSessionsInput(in); err != nil {
		return public.ListSessionsResult{}, err
	}
	if s.store == nil {
		return public.ListSessionsResult{}, shared.NotConfigured("session repository")
	}
	plan, err := pagination.PrepareList(s.cursorSealer, pagination.ListRequest{
		Procedure:      procListSessions,
		PrincipalScope: pagination.PrincipalUser(in.UserID.UUID()),
		SortField:      "created_at",
		SortDirection:  pagination.SortDesc,
		PageSize:       in.PageSize,
		PageToken:      in.PageToken,
	})
	if err != nil {
		return public.ListSessionsResult{}, err
	}

	at := s.clock.Now()
	var page pagination.PageResult[public.Session]
	err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		var fetchErr error
		page, fetchErr = pagination.FetchPage(txCtx, s.cursorSealer, plan,
			func(qCtx context.Context, cur *pagination.Cursor) ([]public.Session, error) {
				return s.store.ListSessions(qCtx, tx, store.ListSessionsFilter{
					UserID:   in.UserID,
					At:       at,
					CursorTs: cur.TimeParam(),
					CursorID: cur.UUIDParam(),
					Backward: cur.IsBackward(),
					Limit:    plan.Limit,
				})
			},
			func(sess public.Session) pagination.Cursor { return pagination.TimeUUIDCursor(sess.CreatedAt, sess.ID) },
		)
		return fetchErr
	})
	if err != nil {
		return public.ListSessionsResult{}, err
	}
	views := make([]public.SessionView, 0, len(page.Items))
	for _, session := range page.Items {
		views = append(views, public.SessionView{Session: session, Current: session.ID == in.CurrentSessionID})
	}
	return public.ListSessionsResult{
		Items:         views,
		NextPageToken: page.NextPageToken,
		PrevPageToken: page.PrevPageToken,
	}, nil
}

func validateListSessionsInput(in public.ListSessionsInput) error {
	v := apperr.NewValidator(public.CodeInvalidInput, "user and current session are required")
	if in.UserID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if in.CurrentSessionID == uuid.Nil() {
		v.Add("session_id", apperr.ViolationRequired, "session_id is required")
	}
	return v.Err()
}

// RevokeSession revokes exactly one session owned by the authenticated customer.
func (s *Service) RevokeSession(ctx context.Context, userID public.UserID, id uuid.UUID) error {
	return s.revokeSessions(ctx, userID, id, false, false)
}

// RevokeOtherSessions revokes every session owned by the customer except the authenticated session.
func (s *Service) RevokeOtherSessions(ctx context.Context, userID public.UserID, currentID uuid.UUID) error {
	return s.revokeSessions(ctx, userID, currentID, true, false)
}

// Logout revokes the current session and succeeds if it is already gone.
func (s *Service) Logout(ctx context.Context, userID public.UserID, currentID uuid.UUID) error {
	return s.revokeSessions(ctx, userID, currentID, false, true)
}

func (s *Service) revokeSessions(ctx context.Context, userID public.UserID, id uuid.UUID, others, logout bool) error {
	v := apperr.NewValidator(public.CodeInvalidInput, "user and session are required")
	if userID.IsZero() {
		v.Add("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if id == uuid.Nil() {
		v.Add("session_id", apperr.ViolationRequired, "session_id is required")
	}
	if err := v.Err(); err != nil {
		return err
	}
	if s.store == nil {
		return shared.NotConfigured("session repository")
	}
	var (
		revoked     []store.RevokedSessionInfo
		postCommits []iamspi.PostCommitFunc
	)
	err := s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		revoked, postCommits = nil, nil
		at := s.clock.Now()
		action, skipAudit, revInfo, cbs, revErr := s.revokeSessionScope(txCtx, tx, userID, id, others, logout, at)
		if revErr != nil || skipAudit {
			return revErr
		}
		revoked, postCommits = revInfo, cbs
		return s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
			ID: uuid.NewV7(), OccurredAt: at, ActorType: shared.SecurityActorCustomer, ActorID: new(userID.UUID()),
			Action: action, TargetType: shared.AuditTargetSession, TargetID: public.FormatSessionID(id), Outcome: shared.SecurityOutcomeSuccess,
		})
	})
	if err != nil {
		return err
	}
	s.nativeRevoker.RunPostCommit(ctx, revoked, postCommits)
	return nil
}

func (s *Service) revokeSessionScope(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	id uuid.UUID,
	others, logout bool,
	at time.Time,
) (string, bool, []store.RevokedSessionInfo, []iamspi.PostCommitFunc, error) {
	if others {
		revoked, postCommits, err := s.revokeOtherSessionsTx(ctx, tx, userID, id, at)
		if err != nil {
			return "", false, nil, nil, err
		}
		return shared.AuditSessionRevokeOthers, false, revoked, postCommits, nil
	}
	// Acquire iam_users lock before iam_sessions to preserve canonical global lock order.
	if _, lockErr := s.store.LockCustomer(ctx, tx, userID); lockErr != nil {
		if logout && shared.HasCode(lockErr, public.CodeUserNotFound) {
			return "", true, nil, nil, nil
		}
		if shared.HasCode(lockErr, public.CodeUserNotFound) {
			return "", false, nil, nil, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "session not found")
		}
		return "", false, nil, nil, lockErr
	}
	revInfo, found, postCommits, err := s.nativeRevoker.RevokeSingleSessionTx(ctx, tx, userID, id, at)
	if err != nil {
		return "", false, nil, nil, err
	}
	if !found {
		if logout {
			return "", true, nil, nil, nil
		}
		return "", false, nil, nil, apperr.New(apperr.KindNotFound, public.CodeSessionNotFound, "session not found")
	}
	action := shared.AuditSessionRevoke
	if logout {
		action = shared.AuditSessionLogout
	}
	return action, false, []store.RevokedSessionInfo{revInfo}, postCommits, nil
}

// revokeOtherSessionsTx locks the customer row before any session row to preserve the canonical
// iam_users -> iam_sessions lock order and reject concurrent suspension or caller logout.
func (s *Service) revokeOtherSessionsTx(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	currentID uuid.UUID,
	at time.Time,
) ([]store.RevokedSessionInfo, []iamspi.PostCommitFunc, error) {
	if _, err := s.sessions.ActiveUserForWrite(ctx, tx, userID); err != nil {
		return nil, nil, err
	}
	if err := s.sessions.VerifyCallerSessionTx(ctx, tx, userID, currentID, true); err != nil {
		return nil, nil, err
	}
	revoked, postCommits, err := s.nativeRevoker.RevokeOtherSessionsTx(ctx, tx, userID, currentID, at)
	if err != nil {
		return nil, nil, err
	}
	if s.store == nil {
		return revoked, postCommits, nil
	}
	if err := s.store.BumpUserCredentialsRevokedAt(ctx, tx, userID, at); err != nil {
		return nil, nil, err
	}
	return revoked, postCommits, nil
}
