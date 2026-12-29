package link

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	maxEventIDLen        = 128
	storeTimeout         = 30 * time.Second
	temporaryLogInterval = time.Minute
)

func parseLiveBatch(rawIDs []string) ([]domain.ExecutionID, error) {
	if len(rawIDs) > maxLiveExecutions {
		return nil, fmt.Errorf("workspace link: live execution batch %d exceeds limit %d", len(rawIDs), maxLiveExecutions)
	}
	ids := make([]domain.ExecutionID, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id, err := domain.ParseExecutionID(raw)
		if err != nil {
			return nil, fmt.Errorf("workspace link: invalid live execution ID: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// renewLive renews terminal liveness leases only for the currently adopted connection.
func (c *serverConn) renewLive(ctx context.Context, liveIDs []domain.ExecutionID) {
	if len(liveIDs) == 0 || c.service.executions == nil || !c.service.TerminalsEnabled {
		return
	}
	if current, _ := c.service.registry.Current(c.entry.WorkspaceID); current != c.entry || c.Closed() {
		return
	}
	if c.service.Routes != nil {
		if err := c.checkSharedRoute(ctx); err != nil {
			return
		}
	}
	renewCtx, cancel := context.WithTimeout(ctx, credentialCheckTimeout)
	defer cancel()
	if err := c.service.executions.RenewExecutions(
		renewCtx,
		c.entry.TenantID,
		c.entry.WorkspaceID,
		c.entry.CredentialID,
		c.entry.Assignment.StartSequence,
		c.entry.Assignment.Epoch,
		liveIDs,
	); err != nil && ctx.Err() == nil {
		c.logTemporary(ctx, "renew_live", slog.Any("error", err))
	}
}

// handleEvent records a single-shot FinalEvent without sending ack, retry, or reject frames.
func (c *serverConn) handleEvent(ctx context.Context, event *linkv1.FinalEvent) error {
	eventID := event.GetEventId()
	if eventID == "" {
		return errors.New("workspace link: final event has no ID")
	}
	if err := c.storeEvent(ctx, event); err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeCredentialRevoked {
			return err
		}
		c.logTemporary(ctx, "final_event", slog.String("execution_id", event.GetExecutionId()), slog.Any("error", err))
	}
	return nil
}

func (c *serverConn) logTemporary(ctx context.Context, message string, attrs ...slog.Attr) {
	now := time.Now()
	if !c.lastLogged.IsZero() && now.Sub(c.lastLogged) < temporaryLogInterval {
		c.unlogged++
		return
	}
	attrs = append(attrs, slog.String("message", message), slog.Int("failures_not_logged", c.unlogged))
	c.lastLogged, c.unlogged = now, 0
	c.service.connections.Logger.LogAttrs(ctx, slog.LevelError, "daemon_message_failed", attrs...)
}

func (c *serverConn) storeEvent(ctx context.Context, event *linkv1.FinalEvent) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	executionID, err := parseExecutionID(event.GetExecutionId())
	if err != nil {
		return err
	}
	result, err := executionResult(event)
	if err != nil {
		return err
	}
	if err = validateEventID(event.GetEventId()); err != nil {
		return err
	}
	_, err = c.service.executions.RecordExit(ctx, process.RecordExitInput{
		TenantID:     c.entry.TenantID,
		WorkspaceID:  c.entry.WorkspaceID,
		CredentialID: c.entry.CredentialID,
		BootSequence: c.entry.Assignment.StartSequence,
		ExecutionID:  executionID,
		EventID:      event.GetEventId(),
		Result:       result,
	})
	return err
}

func parseExecutionID(raw string) (domain.ExecutionID, error) {
	id, err := domain.ParseExecutionID(raw)
	if err != nil {
		return domain.ExecutionID{}, invalidMessage("invalid execution ID", "execution_id")
	}
	return id, nil
}

func validateEventID(id string) error {
	if len(id) > maxEventIDLen || strings.ContainsRune(id, 0) {
		return invalidMessage("event_id must contain 1 to 128 bytes and no NUL", "event_id")
	}
	return nil
}

func invalidMessage(message, field string) error {
	return apperr.FieldError(public.CodeInvalidInput, message, field, apperr.ViolationInvalidFormat, message)
}

func executionResult(event *linkv1.FinalEvent) (domain.ExecutionResult, error) {
	result := domain.ExecutionResult{
		ExitCode:              event.ExitCode,
		Signal:                event.GetSignal(),
		FailureReason:         event.GetFailureReason(),
		StdoutOffset:          event.StdoutOffset,
		OutputMayBeIncomplete: event.GetOutputMayBeIncomplete(),
	}
	switch event.GetResult() {
	case linkv1.ResultKind_RESULT_KIND_UNSPECIFIED:
	case linkv1.ResultKind_RESULT_KIND_EXIT:
		result.Result = domain.ResultExit
	case linkv1.ResultKind_RESULT_KIND_START_FAILED:
		result.Result = domain.ResultStartFailed
	case linkv1.ResultKind_RESULT_KIND_KILL:
		result.Result = domain.ResultKill
	case linkv1.ResultKind_RESULT_KIND_TIMEOUT:
		result.Result = domain.ResultTimeout
	case linkv1.ResultKind_RESULT_KIND_DIED:
		result.Result = domain.ResultDied
	case linkv1.ResultKind_RESULT_KIND_CANCELED:
		result.Result = domain.ResultCanceled
	default:
		return domain.ExecutionResult{}, fmt.Errorf("workspace link: unknown result kind %d", event.GetResult())
	}
	return result, nil
}
