package agentsession

import (
	"context"
	"strconv"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type awaitAuthScope struct {
	st          *store.Store
	r           db.Reader
	tenantID    uuid.UUID
	sessionID   public.SessionID
	callerActor uuid.UUID
}

func (s *awaitAuthScope) checkEvent(ctx context.Context, field string, ev eventbuspub.DynamicEventID) error {
	if err := ev.Validate(); err != nil {
		return awaitAuthDenied(field, "Event identifier is not canonical.")
	}
	switch ev.Kind() {
	case eventbuspub.KindAskAnswered, eventbuspub.KindSessionCompleted:
		return s.checkSessionEvent(ctx, field, ev)
	case eventbuspub.KindTerminalExited:
		return s.checkTerminalEvent(ctx, field, ev)
	default:
		return awaitAuthDenied(field, "Unsupported dynamic event kind.")
	}
}

func (s *awaitAuthScope) checkSessionEvent(ctx context.Context, field string, ev eventbuspub.DynamicEventID) error {
	targetSession, ok := ev.SessionID()
	if !ok {
		return awaitAuthDenied(field, "Event identifier is missing a valid session_id.")
	}
	if targetSession == s.sessionID {
		return nil
	}
	if s.callerActor != uuid.Nil() {
		targetActor, _, err := s.st.ManagedAskOwner(ctx, s.r, domain.Session{TenantID: s.tenantID, ID: targetSession})
		if err == nil && targetActor == s.callerActor {
			return nil
		}
	}
	return awaitAuthDenied(field, "Session is not authorized to watch another actor's session event.")
}

func (s *awaitAuthScope) checkTerminalEvent(ctx context.Context, field string, ev eventbuspub.DynamicEventID) error {
	termID, ok := ev.TerminalID()
	if !ok {
		return awaitAuthDenied(field, "Event identifier is missing a valid terminal execution ID.")
	}
	owner, found, err := s.st.FindExecutionOwnerAnyWorkspace(ctx, s.r, s.tenantID, termID)
	if err != nil {
		return err
	}
	if !found {
		return awaitAuthDenied(field, "Session is not authorized to watch an unknown or foreign terminal exit event.")
	}
	if owner.SessionID == s.sessionID || (s.callerActor != uuid.Nil() && owner.ActorID == s.callerActor) {
		return nil
	}
	return awaitAuthDenied(field, "Session is not authorized to watch another member's terminal exit event.")
}

func awaitAuthDenied(field, message string) error {
	return domain.NewAwaitAuthFieldError(field, message)
}

// defaultAwaitAuthorizer authorizes dynamic event waits within the caller's
// tenant and actor ownership boundary:
//   - KindAskAnswered: caller's own session or any session owned by the same actor in the same tenant.
//   - KindSessionCompleted: caller's own session or any session owned by the same actor in the same tenant.
//   - KindTerminalExited: any execution originated by this session or another session owned by the same actor in the same tenant.
func defaultAwaitAuthorizer(pool db.TenantTransactor, st *store.Store) runner.AwaitAuthorizer {
	return func(ctx context.Context, tenantID uuid.UUID, sessionID public.SessionID, events []eventbuspub.DynamicEventID) error {
		if tenantID == uuid.Nil() || sessionID.IsZero() {
			return domain.DefaultAuthorizeAwaitEvents(sessionID, events)
		}
		return db.SingleTenantRead(ctx, pool, tenantID, func(rCtx context.Context, r db.Reader) error {
			caller := domain.Session{TenantID: tenantID, ID: sessionID}
			callerActor, _, ownerErr := st.ManagedAskOwner(rCtx, r, caller)
			if ownerErr != nil {
				callerActor = uuid.Nil()
			}
			scope := awaitAuthScope{st: st, r: r, tenantID: tenantID, sessionID: sessionID, callerActor: callerActor}
			for i, ev := range events {
				field := "events[" + strconv.Itoa(i) + "]"
				if err := scope.checkEvent(rCtx, field, ev); err != nil {
					return err
				}
			}
			return nil
		})
	}
}
