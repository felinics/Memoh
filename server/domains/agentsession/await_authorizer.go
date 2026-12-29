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
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type awaitAuthScope struct {
	st                  *store.Store
	r                   db.Reader
	tenantID            uuid.UUID
	sessionID           public.SessionID
	callerActor         uuid.UUID
	checkedBinding      bool
	hasWorkspaceBinding bool
}

func (s *awaitAuthScope) hasWorkspace(ctx context.Context) bool {
	if s.checkedBinding {
		return s.hasWorkspaceBinding
	}
	s.checkedBinding = true
	snap, err := s.st.GetTurnSnapshot(ctx, s.r, store.TurnSnapshotParams{
		TenantID:        s.tenantID,
		SessionID:       s.sessionID,
		IncludeSettings: true,
	})
	if err == nil && snap.HasSettings {
		if settings, ok := snap.Settings.Payload.(domain.LlmSettingsSnapshotPayload); ok &&
			settings.Cwd != nil && settings.Cwd.Validate() == nil {
			s.hasWorkspaceBinding = true
		}
	}
	return s.hasWorkspaceBinding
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
	if _, found, err := s.st.FindInput(ctx, s.r, s.tenantID, s.sessionID, "execution:"+termID); err == nil && found {
		return nil
	}
	if _, err := workspace.ParseExecutionID(termID); err == nil && s.hasWorkspace(ctx) {
		return nil
	}
	return awaitAuthDenied(field, "Session is not authorized to watch this terminal exit event.")
}

func awaitAuthDenied(field, message string) error {
	return &domain.AwaitValidationError{
		Code:    domain.AwaitErrCodeEventNotAuthorized,
		Field:   field,
		Message: message,
	}
}

// defaultAwaitAuthorizer authorizes dynamic event waits within the caller's
// tenant and actor ownership boundary:
//   - KindAskAnswered: caller's own session or any session owned by the same actor in the same tenant.
//   - KindSessionCompleted: caller's own session or any session owned by the same actor in the same tenant.
//   - KindTerminalExited: any execution originated by this session, or any valid workspace execution ID
//     when the calling session has an active workspace binding in the same tenant.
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
