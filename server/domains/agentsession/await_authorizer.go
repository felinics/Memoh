package agentsession

import (
	"context"
	"errors"
	"strconv"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type awaitAuthScope struct {
	st            *store.Store
	r             db.Reader
	tenantID      uuid.UUID
	sessionID     public.SessionID
	callerActor   uuid.UUID
	callerSession domain.Session
}

func (s *awaitAuthScope) checkEvents(ctx context.Context, events []eventbuspub.DynamicEventID) error {
	for i, ev := range events {
		field := "events[" + strconv.Itoa(i) + "]"
		if err := s.checkEvent(ctx, field, ev); err != nil {
			return err
		}
	}
	return nil
}

func (s *awaitAuthScope) checkEvent(ctx context.Context, field string, ev eventbuspub.DynamicEventID) error {
	if err := ev.Validate(); err != nil {
		return awaitAuthDenied(field, "Event identifier is not canonical.")
	}
	switch ev.Kind() {
	case eventbuspub.KindAskAnswered:
		return s.checkAskEvent(field, ev)
	case eventbuspub.KindSessionCompleted, eventbuspub.KindTurnStopped:
		return s.checkCompletionEvent(ctx, field, ev)
	case eventbuspub.KindTerminalExited:
		return s.checkTerminalEvent(ctx, field, ev)
	default:
		return awaitAuthDenied(field, "Unsupported dynamic event kind.")
	}
}

func (s *awaitAuthScope) checkAskEvent(field string, ev eventbuspub.DynamicEventID) error {
	targetSession, ok := ev.SessionID()
	if !ok {
		return awaitAuthDenied(field, "Event identifier is missing a valid session_id.")
	}
	if targetSession == s.sessionID {
		return nil
	}
	return awaitAuthDenied(field, "Session is not authorized to watch another session's ask event.")
}

func (s *awaitAuthScope) checkCompletionEvent(ctx context.Context, field string, ev eventbuspub.DynamicEventID) error {
	targetSession, ok := ev.SessionID()
	if !ok {
		return awaitAuthDenied(field, "Event identifier is missing a valid session_id.")
	}
	if targetSession == s.sessionID {
		return nil
	}
	callerActor, err := s.loadCallerActor(ctx)
	if err != nil {
		return err
	}
	if callerActor != uuid.Nil() {
		targetActor, _, err := s.st.ManagedAskOwner(ctx, s.r, domain.Session{TenantID: s.tenantID, ID: targetSession})
		if err == nil {
			if targetActor == callerActor {
				return nil
			}
		} else if !errors.Is(err, store.ErrTurnConflict) {
			return err
		}
	}
	return awaitAuthDenied(field, "Session is not authorized to watch another actor's session event.")
}

func (s *awaitAuthScope) checkTerminalEvent(ctx context.Context, field string, ev eventbuspub.DynamicEventID) error {
	termID, ok := ev.TerminalID()
	if !ok {
		return awaitAuthDenied(field, "Event identifier is missing a valid terminal execution ID.")
	}
	session, found, err := s.loadCallerSession(ctx)
	if err != nil {
		return err
	}
	if !found {
		return awaitAuthDenied(field, "Session is not authorized to watch an unknown or foreign terminal exit event.")
	}
	_, found, err = s.st.FindSessionExecutionOrigin(ctx, s.r, session, "", termID)
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	return awaitAuthDenied(field, "Session is not authorized to watch an unknown or foreign terminal exit event.")
}

func (s *awaitAuthScope) loadCallerActor(ctx context.Context) (uuid.UUID, error) {
	if s.callerActor != uuid.Nil() {
		return s.callerActor, nil
	}
	callerActor, _, err := s.st.ManagedAskOwner(ctx, s.r, domain.Session{TenantID: s.tenantID, ID: s.sessionID})
	if err != nil {
		if !errors.Is(err, store.ErrTurnConflict) {
			return uuid.Nil(), err
		}
		return uuid.Nil(), nil
	}
	s.callerActor = callerActor
	return s.callerActor, nil
}

func (s *awaitAuthScope) loadCallerSession(ctx context.Context) (domain.Session, bool, error) {
	if !s.callerSession.ID.IsZero() {
		return s.callerSession, true, nil
	}
	session, err := s.st.GetSession(ctx, s.r, s.tenantID, s.sessionID)
	if err != nil {
		if turncontrol.MissingSession(err) {
			return domain.Session{}, false, nil
		}
		return domain.Session{}, false, err
	}
	s.callerSession = session
	return s.callerSession, true, nil
}

func awaitAuthDenied(field, message string) error {
	return domain.NewAwaitAuthFieldError(field, message)
}

// defaultAwaitAuthorizer enforces per-kind ownership boundaries for dynamic event waits:
//   - KindAskAnswered: calling session only (for both revision-0 and revision-bound addresses).
//   - KindTerminalExited: executions originated by the calling session on its current revert clock.
//   - KindSessionCompleted: calling session or another session owned by the same actor in the same tenant.
func defaultAwaitAuthorizer(pool db.TenantTransactor, st *store.Store) runner.AwaitAuthorizer {
	return func(ctx context.Context, tenantID uuid.UUID, sessionID public.SessionID, events []eventbuspub.DynamicEventID) error {
		if pool == nil || st == nil || tenantID == uuid.Nil() || sessionID.IsZero() {
			return domain.DefaultAuthorizeAwaitEvents(sessionID, events)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return db.WithinTenantReadOpts(ctx, pool, tenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(rCtx context.Context, r db.Reader) error {
			scope := awaitAuthScope{st: st, r: r, tenantID: tenantID, sessionID: sessionID}
			return scope.checkEvents(rCtx, events)
		})
	}
}
