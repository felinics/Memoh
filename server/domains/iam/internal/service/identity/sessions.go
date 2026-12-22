package identity

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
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
	pageSize, err := pagination.ValidatePageSize(in.PageSize, pagination.DefaultPageSize, pagination.MaxPageSize)
	if err != nil {
		return public.ListSessionsResult{}, err
	}
	scope, err := pagination.BindScope(procListSessions, pagination.PrincipalUser(in.UserID.UUID()), "created_at", pagination.SortDesc, "")
	if err != nil {
		return public.ListSessionsResult{}, err
	}
	cursor, cursorTs, cursorID, err := openTimeUUIDCursor(s.cursorSealer, scope, in.PageToken)
	if err != nil {
		return public.ListSessionsResult{}, err
	}

	at := s.clock.Now()
	var page pagination.PageResult[public.Session]
	err = s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		rows, listErr := s.store.ListSessions(txCtx, tx, store.ListSessionsFilter{
			UserID:   in.UserID,
			At:       at,
			CursorTs: cursorTs,
			CursorID: cursorID,
			Backward: cursor.IsBackward(),
			Limit:    pageSize + 1,
		})
		if listErr != nil {
			return listErr
		}
		var finErr error
		page, finErr = pagination.FinalizePageWithFallback(
			txCtx, s.cursorSealer, scope, cursor, rows, pageSize,
			func(sess public.Session) pagination.Cursor { return pagination.TimeUUIDCursor(sess.CreatedAt, sess.ID) },
			func(fbCtx context.Context) ([]public.Session, error) {
				return s.store.ListSessions(fbCtx, tx, store.ListSessionsFilter{
					UserID: in.UserID,
					At:     at,
					Limit:  pageSize + 1,
				})
			},
		)
		return finErr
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

func openTimeUUIDCursor(sealer *pagination.Sealer, scope pagination.Scope, pageToken string) (*pagination.Cursor, *time.Time, *uuid.UUID, error) {
	cursor, err := sealer.Open(pageToken, scope)
	if err != nil || cursor == nil {
		return nil, nil, nil, err
	}
	if err := cursor.RequireTime(false); err != nil {
		return nil, nil, nil, err
	}
	if err := cursor.RequireUUID(); err != nil {
		return nil, nil, nil, err
	}
	return cursor, cursor.TimeParam(), cursor.UUIDParam(), nil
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
	return s.sessions.WithinGlobal(ctx, func(txCtx context.Context, tx db.GlobalTx) error {
		at := s.clock.Now()
		action, skipAudit, revErr := s.revokeSessionScope(txCtx, tx, userID, id, others, logout, at)
		if revErr != nil || skipAudit {
			return revErr
		}
		return s.security.RecordEvent(txCtx, tx, domain.AuthSecurityEvent{
			ID: uuid.NewV7(), OccurredAt: at, ActorType: shared.SecurityActorCustomer, ActorID: new(userID.UUID()),
			Action: action, TargetType: shared.AuditTargetSession, TargetID: public.FormatSessionID(id), Outcome: shared.SecurityOutcomeSuccess,
		})
	})
}

func (s *Service) revokeSessionScope(
	ctx context.Context,
	tx db.GlobalTx,
	userID public.UserID,
	id uuid.UUID,
	others, logout bool,
	at time.Time,
) (string, bool, error) {
	if others {
		if err := s.revokeOtherSessionsTx(ctx, tx, userID, id, at); err != nil {
			return "", false, err
		}
		return shared.AuditSessionRevokeOthers, false, nil
	}
	_, err := s.store.RevokeSession(ctx, tx, userID, id, at)
	if logout && shared.HasCode(err, public.CodeSessionNotFound) {
		return "", true, nil
	}
	if err != nil {
		return "", false, err
	}
	action := shared.AuditSessionRevoke
	if logout {
		action = shared.AuditSessionLogout
	}
	return action, false, nil
}

// revokeOtherSessionsTx locks the customer row before any session row to preserve the canonical
// iam_users -> iam_sessions lock order and reject concurrent suspension or caller logout.
func (s *Service) revokeOtherSessionsTx(ctx context.Context, tx db.GlobalTx, userID public.UserID, currentID uuid.UUID, at time.Time) error {
	if _, err := s.sessions.ActiveUserForWrite(ctx, tx, userID); err != nil {
		return err
	}
	if err := s.sessions.VerifyCallerSessionTx(ctx, tx, userID, currentID, true); err != nil {
		return err
	}
	if _, err := s.store.RevokeOtherSessions(ctx, tx, userID, currentID, at); err != nil {
		return err
	}
	if s.store == nil {
		return nil
	}
	return s.store.BumpUserCredentialsRevokedAt(ctx, tx, userID, at)
}
