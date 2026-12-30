package sessionoperator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"maps"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

type subagentStartIntent struct {
	ConversationID   *string           `json:"conversation_id,omitzero"`
	Name             string            `json:"name"`
	Role             string            `json:"role"`
	Text             string            `json:"text"`
	ProviderID       string            `json:"provider_id,omitzero"`
	RequireACP       bool              `json:"require_acp,omitzero"`
	Model            string            `json:"model,omitzero"`
	ReasoningEffort  *string           `json:"reasoning_effort,omitzero"`
	ServiceTier      *string           `json:"service_tier,omitzero"`
	WorkspaceID      *string           `json:"workspace_id,omitzero"`
	WorkingDirectory *string           `json:"working_directory,omitzero"`
	ACPOverrides     map[string]string `json:"acp_config_overrides,omitzero"`
}

func computeSubagentStartIntentDigest(req op.SpawnSubagentRequest, acpOverrides map[string]string) ([sha256.Size]byte, error) {
	intent := subagentStartIntent{
		Name:             strings.TrimSpace(req.Name),
		Role:             strings.TrimSpace(req.Role),
		Text:             req.Text,
		RequireACP:       req.RequireACP,
		Model:            req.Model,
		WorkspaceID:      req.WorkspaceID,
		WorkingDirectory: req.WorkingDirectory,
	}
	if req.ConversationID != "" {
		conv := req.ConversationID
		intent.ConversationID = &conv
	}
	if !req.ProviderID.IsZero() {
		intent.ProviderID = req.ProviderID.String()
	}
	if req.ReasoningEffort != nil {
		effort := string(*req.ReasoningEffort)
		intent.ReasoningEffort = &effort
	}
	if req.ServiceTier != nil {
		tier := string(*req.ServiceTier)
		intent.ServiceTier = &tier
	}
	if len(acpOverrides) > 0 {
		intent.ACPOverrides = maps.Clone(acpOverrides)
	}
	encoded, err := json.Marshal(intent, json.Deterministic(true))
	if err != nil {
		return [sha256.Size]byte{}, apperr.Wrap(err, apperr.KindInternal, public.CodeInvalidPayload, "encode subagent creation intent")
	}
	return sha256.Sum256(encoded), nil
}

func sameLlmSettingsSnapshot(a, b domain.LlmSettingsSnapshotPayload) bool {
	encodedA, errA := json.Marshal(a, json.Deterministic(true))
	encodedB, errB := json.Marshal(b, json.Deterministic(true))
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(encodedA, encodedB)
}

func sameSubagentProviderSnapshot(expected, live store.ProviderView) bool {
	return live.ID == expected.ID &&
		live.Enabled &&
		live.Protocol == expected.Protocol &&
		live.UpdatedAt.Equal(expected.UpdatedAt)
}

func (s *Operator) lookupExistingSubagentStart(
	ctx context.Context,
	tenant uuid.UUID,
	parent domain.Session,
	parentConv uuid.UUID,
	requestID uuid.UUID,
	intentDigest [sha256.Size]byte,
) (store.SubagentStart, uuid.UUID, bool, error) {
	var (
		start    store.SubagentStart
		rootConv = parentConv
		found    bool
	)
	err := db.SingleTenantRead(ctx, s.pool, tenant, func(rCtx context.Context, r db.Reader) error {
		var readErr error
		start, found, readErr = s.store.GetSubagentStartByRequest(rCtx, r, tenant, parent.ID, requestID)
		if readErr != nil || !found {
			return readErr
		}
		if !bytes.Equal(start.IntentDigest, intentDigest[:]) {
			return turncontrol.Conflict()
		}
		if parent.RootSessionID != nil && !parent.RootSessionID.IsZero() {
			if h, hErr := s.store.GetSessionHierarchy(rCtx, r, tenant, parent.ID); hErr == nil && h.RootConversationID != nil {
				rootConv = *h.RootConversationID
			}
		}
		return nil
	})
	return start, rootConv, found, err
}

func (s *Operator) createChildWithStart(
	ctx context.Context,
	tenant, actor uuid.UUID,
	parent domain.Session,
	parentConv, childConv uuid.UUID,
	childSessionID public.SessionID,
	settings, expectedParentSettings domain.LlmSettingsSnapshotPayload,
	expectedProvider store.ProviderView,
	req op.SpawnSubagentRequest,
	requestID uuid.UUID,
	intentDigest [sha256.Size]byte,
) (store.SubagentStart, uuid.UUID, bool, error) {
	settingsSourceID := "subagent_settings:" + req.MessageID
	var (
		result  store.SubagentStart
		rootID  = parentConv
		created bool
	)
	err := db.WithinTenantActorTx(ctx, s.pool, tenant, actor, nil, func(txCtx context.Context, tx db.Tx) error {
		lockedParent, lockErr := s.store.LockSessionForSubagentSpawn(txCtx, tx, tenant, parent.ID)
		if lockErr != nil {
			return lockErr
		}
		if lockedParent.ActorID == nil || *lockedParent.ActorID != actor {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "parent conversation is not owned by caller")
		}
		existing, found, getStartErr := s.store.GetSubagentStartByRequest(txCtx, tx, tenant, parent.ID, requestID)
		if getStartErr != nil {
			return getStartErr
		}
		if found {
			if !bytes.Equal(existing.IntentDigest, intentDigest[:]) {
				return turncontrol.Conflict()
			}
			result = existing
			rootID = s.resolveRootConvID(txCtx, tx, tenant, lockedParent.Session, parentConv)
			return nil
		}
		if driftErr := s.verifySubagentCreationUnchanged(txCtx, tx, tenant, lockedParent.Session, parent.RevertClock, expectedParentSettings, expectedProvider); driftErr != nil {
			return driftErr
		}
		result, rootID, lockErr = s.persistNewChildStartTx(
			txCtx, tx, tenant, actor, lockedParent.Session, parentConv, childConv, childSessionID,
			settings, req, settingsSourceID, requestID, intentDigest,
		)
		if lockErr != nil {
			return lockErr
		}
		created = true
		return nil
	})
	return result, rootID, created, err
}

func (s *Operator) persistNewChildStartTx(
	ctx context.Context,
	tx db.Tx,
	tenant, actor uuid.UUID,
	lockedParent domain.Session,
	parentConv, childConv uuid.UUID,
	childSessionID public.SessionID,
	settings domain.LlmSettingsSnapshotPayload,
	req op.SpawnSubagentRequest,
	settingsSourceID string,
	requestID uuid.UUID,
	intentDigest [sha256.Size]byte,
) (store.SubagentStart, uuid.UUID, error) {
	rootSessionID := lockedParent.ID
	if lockedParent.RootSessionID != nil && !lockedParent.RootSessionID.IsZero() {
		rootSessionID = *lockedParent.RootSessionID
	}
	rootID := s.resolveRootConvID(ctx, tx, tenant, lockedParent, parentConv)
	if err := s.store.LockSessionCreation(ctx, tx, childSessionID); err != nil {
		return store.SubagentStart{}, uuid.Nil(), err
	}
	if _, err := s.store.GetSession(ctx, tx, tenant, childSessionID); err == nil {
		return store.SubagentStart{}, uuid.Nil(), apperr.New(apperr.KindConflict, public.CodeSessionAlreadyExists, "subagent conversation already exists")
	} else if !turncontrol.MissingSession(err) {
		return store.SubagentStart{}, uuid.Nil(), err
	}
	now := time.Now().UTC()
	if _, err := s.store.CreateSubagentSession(ctx, tx, store.CreateSubagentSessionParams{
		TenantID:          tenant,
		ActorID:           actor,
		ParentSessionID:   lockedParent.ID,
		RootSessionID:     rootSessionID,
		ChildSessionID:    childSessionID,
		ChildConversation: childConv,
		ChildName:         req.Name,
		Role:              req.Role,
		Prompt:            req.Text,
		Settings:          settings,
		SourceEventID:     settingsSourceID,
		Start: &store.CreateSubagentStartParams{
			RequestID:    requestID,
			IntentDigest: intentDigest[:],
			OpeningText:  req.Text,
		},
		Now: now,
	}); err != nil {
		return store.SubagentStart{}, uuid.Nil(), err
	}
	return store.SubagentStart{
		TenantID:            tenant,
		ParentSessionID:     lockedParent.ID,
		RequestID:           requestID,
		ChildSessionID:      childSessionID,
		ChildConversationID: childConv,
		IntentDigest:        intentDigest[:],
		OpeningText:         req.Text,
		State:               store.SubagentStartStatePending,
		CreatedAt:           now,
	}, rootID, nil
}

func (s *Operator) verifySubagentCreationUnchanged(
	ctx context.Context,
	tx db.Tx,
	tenant uuid.UUID,
	lockedParent domain.Session,
	expectedParentRevert int64,
	expectedParentSettings domain.LlmSettingsSnapshotPayload,
	expectedProvider store.ProviderView,
) error {
	if lockedParent.RevertClock != expectedParentRevert {
		return turncontrol.Conflict()
	}
	liveParentSettings, err := turncontrol.SettingsAtHeadLocked(ctx, s.store, tx, lockedParent)
	if err != nil {
		return err
	}
	if !sameLlmSettingsSnapshot(liveParentSettings, expectedParentSettings) {
		return turncontrol.Conflict()
	}
	liveProvider, err := s.store.GetProvider(ctx, tx, tenant, expectedProvider.ID)
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindNotFound {
			return turncontrol.Conflict()
		}
		return err
	}
	if !sameSubagentProviderSnapshot(expectedProvider, liveProvider) {
		return turncontrol.Conflict()
	}
	return nil
}

func (s *Operator) resolveRootConvID(
	ctx context.Context,
	r db.Reader,
	tenant uuid.UUID,
	parent domain.Session,
	parentConv uuid.UUID,
) uuid.UUID {
	if parent.RootSessionID == nil || parent.RootSessionID.IsZero() {
		return parentConv
	}
	if h, err := s.store.GetSessionHierarchy(ctx, r, tenant, parent.ID); err == nil && h.RootConversationID != nil {
		return *h.RootConversationID
	}
	return parentConv
}

func (s *Operator) admitChildFastPath(ctx context.Context, start store.SubagentStart) {
	if s.turns == nil || s.enqueue == nil || start.State != store.SubagentStartStatePending {
		return
	}
	tc, reason, err := turncontrol.EncodeSubagentOpening(start)
	if err != nil {
		s.logger.WarnContext(ctx, "failed to encode subagent opening fast path; durable relay will retry",
			slog.String("child_session_id", start.ChildSessionID.String()),
			slog.String("message_id", start.RequestID.String()),
			slog.Any("error", err),
		)
		return
	}
	childKey := store.TurnKey{TenantID: start.TenantID, SessionID: start.ChildSessionID}
	if err = turncontrol.DeliverOpeningControl(ctx, s.turns, s.enqueue, childKey, tc, reason); err != nil {
		s.logger.WarnContext(ctx, "subagent opening fast path deferred to durable relay",
			slog.String("child_session_id", start.ChildSessionID.String()),
			slog.String("message_id", start.RequestID.String()),
			slog.Any("error", err),
		)
	}
}

func subagentSpawnResponse(parentConv, rootConv uuid.UUID, start store.SubagentStart) op.SpawnSubagentResponse {
	var completionEventID string
	if ev, evErr := eventbuspub.SessionCompleted(start.ChildSessionID); evErr == nil {
		completionEventID = ev.String()
	}
	return op.SpawnSubagentResponse{
		ConversationID:       start.ChildConversationID.String(),
		SessionID:            start.ChildSessionID.String(),
		ParentConversationID: parentConv.String(),
		RootConversationID:   rootConv.String(),
		MessageID:            start.RequestID.String(),
		CompletionEventID:    completionEventID,
	}
}
