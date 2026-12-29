package sessionoperator

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turnview"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	managedAskTimeout     = 5 * time.Second
	managedAskWaitTimeout = 30 * time.Minute
	managedAskPageSize    = 32
	managedCreate         = "create"
	managedWait           = "wait"
)

var _ op.ManagedAsks = (*Operator)(nil)

type managedAskView struct {
	session      domain.Session
	conversation uuid.UUID
	result       op.ManagedAskResult
}

// CheckManagedAsk works even after the originating worker has parked or released its lease.
func (s *Operator) CheckManagedAsk(ctx context.Context, caller op.ManagedAskCaller) error {
	ctx, cancel := context.WithTimeout(ctx, managedAskTimeout)
	defer cancel()
	_, err := s.readManagedAsk(ctx, caller, nil, nil)
	return err
}

// ManagedAsk uses only the execution's verified identity, not a customer login.
func (s *Operator) ManagedAsk(ctx context.Context, caller op.ManagedAskCaller, req op.ManagedAskRequest) (op.ManagedAskResult, error) {
	if !validManagedRequest(req) {
		return op.ManagedAskResult{}, turncontrol.Invalid("action", apperr.ViolationInvalidFormat, "invalid managed form request")
	}
	if req.Action == managedWait {
		return s.waitManagedAsk(ctx, caller, req.AskID, nil)
	}
	createCtx := ctx
	if req.Wait {
		var cancel context.CancelFunc
		createCtx, cancel = context.WithTimeout(ctx, managedAskTimeout)
		defer cancel()
	}
	waitUntil, confirmUntil := managedAskDeadlines(createCtx)
	work, stop := context.WithDeadline(createCtx, waitUntil)
	defer stop()
	before, err := s.readManagedAsk(work, caller, &req, nil)
	if err != nil || req.Action != managedCreate || len(before.result.Items) != 0 {
		return s.finishManagedAskResult(ctx, caller, req, before.result, before.session.RevertClock, err)
	}
	create := &op.CreateAskCommand{ExpectedRevertClock: before.session.RevertClock, Form: req.Form}
	cmd, err := newSubmission(req.MessageID, before.session.TurnClock, create)
	if err != nil {
		return op.ManagedAskResult{}, err
	}
	key := store.TurnKey{TenantID: caller.TenantID, SessionID: before.session.ID}
	// Neither the admission nor the wait holds the authorization snapshot open.
	waitErr := s.submitManagedAsk(work, key, caller.ActorID, before.conversation, cmd)
	stop()
	// A receipt can expire or its delivery can fail after the worker commits.
	// Only the original command's snapshot proves which ID was allocated.
	confirm, cancel := context.WithDeadline(createCtx, confirmUntil)
	defer cancel()
	after, err := s.readManagedAsk(confirm, caller, &req, &create.ExpectedRevertClock)
	if err == nil && len(after.result.Items) != 0 {
		return s.finishManagedAskResult(ctx, caller, req, after.result, create.ExpectedRevertClock, nil)
	}
	if waitErr != nil {
		return op.ManagedAskResult{}, waitErr
	}
	return op.ManagedAskResult{}, managedAskUnknown()
}

func (s *Operator) finishManagedAskResult(
	ctx context.Context, caller op.ManagedAskCaller, req op.ManagedAskRequest,
	res op.ManagedAskResult, revision int64, err error,
) (op.ManagedAskResult, error) {
	if err != nil || req.Action != managedCreate || !req.Wait || len(res.Items) != 1 {
		return res, err
	}
	if res.Items[0].Status == string(domain.AskUserStatusAnswered) {
		return res, nil
	}
	return s.waitManagedAsk(ctx, caller, res.Items[0].AskID, &revision)
}

func (s *Operator) waitManagedAsk(ctx context.Context, caller op.ManagedAskCaller, askID int64, pinnedRevision *int64) (op.ManagedAskResult, error) {
	waitCtx, cancel := context.WithTimeout(ctx, managedAskWaitTimeout)
	defer cancel()
	getReq := op.ManagedAskRequest{Action: "get", AskID: askID}
	initial, err := s.readManagedAsk(waitCtx, caller, &getReq, pinnedRevision)
	if err != nil {
		return op.ManagedAskResult{}, err
	}
	if len(initial.result.Items) == 1 && initial.result.Items[0].Status == string(domain.AskUserStatusAnswered) {
		return initial.result, nil
	}
	revision := initial.session.RevertClock
	key := store.TurnKey{TenantID: caller.TenantID, SessionID: initial.session.ID}
	sub, err := s.turns.SubscribeState(waitCtx, key)
	if err != nil {
		return op.ManagedAskResult{}, controlError(err)
	}
	defer turncontrol.CloseSubscription(waitCtx, s.logger, sub)
	for {
		current, readErr := s.readManagedAsk(waitCtx, caller, &getReq, &revision)
		if readErr != nil {
			return op.ManagedAskResult{}, readErr
		}
		if len(current.result.Items) == 1 && current.result.Items[0].Status == string(domain.AskUserStatusAnswered) {
			return current.result, nil
		}
		pollCtx, pollCancel := context.WithTimeout(waitCtx, 2*time.Second)
		_, nextErr := sub.Next(pollCtx)
		pollCancel()
		if nextErr != nil && waitCtx.Err() != nil {
			return op.ManagedAskResult{}, waitCtx.Err()
		}
		if nextErr != nil && !errors.Is(nextErr, context.DeadlineExceeded) {
			return op.ManagedAskResult{}, controlError(nextErr)
		}
		_ = sub.Drain()
	}
}

// Reserve up to 200 ms for the final database read and 100 ms for delivery.
// A shorter caller deadline reduces both reserves proportionally.
func managedAskDeadlines(ctx context.Context) (time.Time, time.Time) {
	now := time.Now()
	deadline, ok := ctx.Deadline()
	if !ok || deadline.After(now.Add(managedAskTimeout)) {
		deadline = now.Add(managedAskTimeout)
	}
	reserve := min(100*time.Millisecond, max(0, deadline.Sub(now)/10))
	return deadline.Add(-3 * reserve), deadline.Add(-reserve)
}

func validManagedRequest(req op.ManagedAskRequest) bool {
	if req.Action == managedCreate {
		return req.MessageID != "" && turnview.CustomerMessageID(req.MessageID) == req.MessageID &&
			req.AskID == 0 && req.After == 0 && domain.ValidateAsk(req.Form) == nil
	}
	if req.MessageID != "" || len(req.Form.Questions) != 0 || req.Wait {
		return false
	}
	switch req.Action {
	case "get", managedWait:
		return req.AskID > 0 && req.After == 0
	case "list":
		return req.AskID == 0 && req.After >= 0
	default:
		return false
	}
}

func managedAskUnknown() error {
	return apperr.New(apperr.KindDependency, op.CodeManagedAskOutcomeUnknown, "managed write could not be confirmed")
}

func (s *Operator) submitManagedAsk(ctx context.Context, key store.TurnKey, actor, conversation uuid.UUID, cmd submission) error {
	wake, err := s.admit(ctx, key, actor, conversation, cmd)
	if err != nil {
		failure, ok := errors.AsType[*apperr.Error](controlError(err))
		if ok && (failure.Kind == apperr.KindConflict || failure.Kind == apperr.KindResourceExhausted ||
			failure.Kind == apperr.KindInvalidInput || failure.Kind == apperr.KindPermissionDenied) {
			return failure
		}
		return managedAskUnknown()
	}
	if wake {
		if err = turncontrol.Wake(ctx, s.enqueue, key, cmd.reason); err != nil {
			return managedAskUnknown()
		}
	}
	_, err = s.watch(ctx, key, cmd.control.MessageID, "", func(op.Event) error { return nil })
	if err == nil {
		return nil
	}
	if failure, ok := errors.AsType[*apperr.Error](err); ok && failure.Fields["settled_message_id"] == cmd.control.MessageID {
		return apperr.New(failure.Kind, failure.Code, "form creation rejected")
	}
	return managedAskUnknown()
}

func managedAskDenied() error {
	return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "managed form access denied")
}

func managedSessionID(caller op.ManagedAskCaller) (public.SessionID, error) {
	id, err := public.ParseSessionID(caller.SessionID)
	if err != nil || caller.TenantID == uuid.Nil() || caller.ActorID == uuid.Nil() {
		return public.SessionID{}, managedAskDenied()
	}
	if _, err = workspace.ParseWorkspaceID(caller.WorkspaceID); err != nil {
		return public.SessionID{}, managedAskDenied()
	}
	if _, err = workspace.ParseExecutionID(caller.ExecutionID); err != nil {
		return public.SessionID{}, managedAskDenied()
	}
	return id, nil
}

// A nil request checks access only. The second read of a creation must stay
// in the revision in which it was admitted, even if the source ID survives.
func (s *Operator) readManagedAsk(ctx context.Context, caller op.ManagedAskCaller, req *op.ManagedAskRequest, revision *int64) (managedAskView, error) {
	id, err := managedSessionID(caller)
	if err != nil {
		return managedAskView{}, err
	}
	if err = s.requireStorage(); err != nil {
		return managedAskView{}, err
	}
	if s.turns == nil || s.enqueue == nil {
		return managedAskView{}, coordinationUnavailable()
	}
	var view managedAskView
	err = db.WithinTenantReadOpts(ctx, s.pool, caller.TenantID, &db.TxOptions{IsoLevel: db.IsoRepeatableRead}, func(ctx context.Context, r db.Reader) error {
		session, readErr := s.store.GetSession(ctx, r, caller.TenantID, id)
		if readErr != nil {
			return readErr
		}
		view.session = session
		view.conversation, readErr = s.checkManagedOwner(ctx, r, caller, session)
		if readErr != nil {
			return readErr
		}
		if revision != nil && *revision != session.RevertClock {
			return turncontrol.Conflict()
		}
		if req == nil {
			return nil
		}
		view.result, readErr = s.managedAskResult(ctx, r, session, *req)
		return readErr
	})
	if turncontrol.MissingSession(err) || errors.Is(err, store.ErrTurnConflict) {
		return managedAskView{}, managedAskDenied()
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return managedAskView{}, err
	}
	return view, nil
}

func (s *Operator) checkManagedOwner(ctx context.Context, r db.Reader, caller op.ManagedAskCaller, session domain.Session) (uuid.UUID, error) {
	actor, conversation, err := s.store.ManagedAskOwner(ctx, r, session)
	if err != nil {
		return uuid.Nil(), err
	}
	id, err := turncontrol.SessionID(session.TenantID, actor, conversation.String())
	if err != nil || id != session.ID || session.TenantID != caller.TenantID || actor != caller.ActorID {
		return uuid.Nil(), managedAskDenied()
	}
	settings, err := turncontrol.SettingsAtHead(ctx, s.store, r, session)
	if err != nil {
		return uuid.Nil(), err
	}
	cwd := settings.Cwd
	if cwd == nil || cwd.EnvironmentID != caller.WorkspaceID || cwd.Validate() != nil || strings.ContainsRune(cwd.Path, 0) {
		return uuid.Nil(), managedAskDenied()
	}
	ok, err := s.store.CheckManagedAskOrigin(ctx, r, session, caller.WorkspaceID, caller.ExecutionID)
	if err != nil {
		return uuid.Nil(), err
	}
	if !ok && (settings.Protocol != llm.ProtocolACP || !session.TurnOpen) {
		return uuid.Nil(), managedAskDenied()
	}
	return conversation, nil
}

func (s *Operator) managedAskResult(ctx context.Context, r db.Reader, session domain.Session, req op.ManagedAskRequest) (op.ManagedAskResult, error) {
	if req.Action == managedCreate {
		action := &op.CreateAskCommand{ExpectedRevertClock: session.RevertClock, Form: req.Form}
		id, err := s.store.CreatedAskID(ctx, r, session, req.MessageID, action)
		if err != nil || id == 0 {
			return op.ManagedAskResult{}, err
		}
		req.AskID = id
	}
	snap, err := s.store.AskSnapshot(ctx, r, session)
	if err != nil {
		return op.ManagedAskResult{}, err
	}
	return managedAskPage(session.ID, snap.Entries, session.RevertClock, req.AskID, req.After)
}

func managedAskPage(sessionID public.SessionID, entries []domain.AskUserEntry, revision, id, after int64) (op.ManagedAskResult, error) {
	out := op.ManagedAskResult{RevertClock: revision}
	for i := range entries {
		entry := &entries[i]
		if entry.AskID <= after || id != 0 && entry.AskID != id ||
			entry.Source != domain.AskUserSourceBuiltin || entry.DeliveryMode != domain.AskUserDeliverySteerTurn ||
			entry.Status != domain.AskUserStatusPending && entry.Status != domain.AskUserStatusAnswered {
			continue
		}
		item := projectManagedAskItem(sessionID, entry)
		if id != 0 {
			out.Items = []op.ManagedAskItem{item}
			return out, nil
		}
		// Keep the smallest page of eligible IDs without rearranging the snapshot.
		pos, _ := slices.BinarySearchFunc(out.Items, item.AskID, func(a op.ManagedAskItem, b int64) int {
			return cmp.Compare(a.AskID, b)
		})
		out.Items = slices.Insert(out.Items, pos, item)
		if len(out.Items) > managedAskPageSize {
			out.Items = out.Items[:managedAskPageSize]
			out.NextAfter = out.Items[managedAskPageSize-1].AskID
		}
	}
	if id != 0 {
		return op.ManagedAskResult{}, managedAskDenied()
	}
	return out, nil
}

func projectManagedAskItem(sessionID public.SessionID, entry *domain.AskUserEntry) op.ManagedAskItem {
	var resolvedEventID string
	if ev, err := eventbuspub.AskAnswered(sessionID, entry.AskID); err == nil {
		resolvedEventID = ev.String()
	}
	item := op.ManagedAskItem{
		AskID:           entry.AskID,
		Status:          string(entry.Status),
		ResolvedEventID: resolvedEventID,
		CreatedAt:       entry.CreatedAt.UTC(),
	}
	var form op.AskForm
	if len(entry.Questions) != 0 && json.Unmarshal(entry.Questions, &form) == nil && domain.ValidateAsk(form) == nil {
		item.Form = &form
	}
	if entry.Status == domain.AskUserStatusAnswered && entry.Answer != nil {
		item.AnsweredAt = entry.Answer.AnsweredAt.UTC()
		answered := domain.AskUserAnsweredPayload{
			AskID:     entry.AskID,
			Questions: entry.Questions,
			Answer:    entry.Answer.Response,
		}
		if redacted, ok := answered.HistoryAnswer(""); ok {
			item.Form = &redacted.Form
			item.Response = &redacted.Response
		}
	}
	return item
}
