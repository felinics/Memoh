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
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// failureTemporary may pass; the daemon sends the message again. Every
	// error that is not known to be permanent is temporary.
	failureTemporary failure = iota
	// failureUnavailable covers a missing terminal and one of another Workspace alike.
	failureUnavailable
	failureInvalid
	// failureConnection ends the connection.
	failureConnection
)

const (
	// maxEventIDLen bounds the event ID stored with a result.
	maxEventIDLen = 128
	// storeTimeout bounds the storing of one event, because the connection
	// reads no other message meanwhile.
	storeTimeout = 30 * time.Second
	// temporaryLogInterval is the shortest time between two logged temporary
	// failures of one connection.
	temporaryLogInterval = time.Minute
)

// failure says how a message that was not accepted is answered.
type failure int

func classify(ctx context.Context, err error) failure {
	if ctx.Err() != nil {
		return failureConnection
	}
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok {
		return failureTemporary
	}
	switch ae.Code {
	case public.CodeNotFound:
		return failureUnavailable
	case public.CodeInvalidInput:
		return failureInvalid
	case public.CodeCredentialRevoked:
		return failureConnection
	default:
		return failureTemporary
	}
}

// snapshotOf converts a Hello. A terminal ID that cannot be read may name a
// terminal of the Workspace, so it makes the snapshot incomplete.
func (c *serverConn) snapshotOf(hello *linkv1.Hello) connection.Snapshot {
	snapshot := connection.Snapshot{
		TenantID: c.tenantID, CredentialID: c.credentialID,
		StartSequence: c.assignment.StartSequence, Epoch: c.assignment.Epoch, Complete: hello.GetComplete(),
	}
	read := func(raw string, list *[]domain.TerminalID) {
		id, err := domain.ParseTerminalID(raw)
		if err != nil {
			snapshot.Complete = false
			return
		}
		*list = append(*list, id)
	}
	for _, raw := range hello.GetLiveTerminalIds() {
		read(raw, &snapshot.Live)
	}
	for _, event := range hello.GetPendingEvents() {
		read(event.GetTerminalId(), &snapshot.Undelivered)
	}
	for _, event := range hello.GetQuarantinedEvents() {
		read(event.GetTerminalId(), &snapshot.Undelivered)
	}
	return snapshot
}

// answerEvent stores a final event and returns the answer to it. The daemon
// deletes an event only after an EventAck, so EventAck is returned only when
// this event with this content is the stored result.
func (c *serverConn) answerEvent(ctx context.Context, event *linkv1.FinalEvent) (*linkv1.ConnectResponse, error) {
	eventID := event.GetEventId()
	if eventID == "" {
		return nil, errors.New("workspace link: final event has no ID")
	}
	committed, err := c.storeEvent(ctx, event)
	if err == nil && committed {
		return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_EventAck{EventAck: &linkv1.EventAck{EventId: eventID, TerminalId: event.GetTerminalId()}}}, nil
	}
	if err == nil {
		return eventReject(eventID, linkv1.EventRejectReason_EVENT_REJECT_REASON_RESULT_CONFLICT), nil
	}
	switch classify(ctx, err) {
	case failureConnection:
		return nil, err
	case failureUnavailable:
		return eventReject(eventID, linkv1.EventRejectReason_EVENT_REJECT_REASON_TERMINAL_UNAVAILABLE), nil
	case failureInvalid:
		return eventReject(eventID, linkv1.EventRejectReason_EVENT_REJECT_REASON_INVALID_EVENT), nil
	case failureTemporary:
	}
	c.logTemporary(ctx, "final_event", slog.String("terminal_id", event.GetTerminalId()), slog.Any("error", err))
	return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_EventRetry{EventRetry: &linkv1.EventRetry{EventId: eventID}}}, nil
}

// logTemporary logs at most one failure per interval, because the daemon
// decides how many messages fail. Only the run goroutine calls it.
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

// storeEvent reports whether the event is the stored result of its terminal,
// storing it first if the terminal has none. A result that was received is
// stored even if the connection ends.
func (c *serverConn) storeEvent(ctx context.Context, event *linkv1.FinalEvent) (bool, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeTimeout)
	defer cancel()
	terminalID, err := parseTerminalID(event.GetTerminalId())
	if err != nil {
		return false, err
	}
	result, err := terminalResult(event)
	if err != nil {
		return false, err
	}
	err = validateEventID(event.GetEventId())
	var stored domain.Terminal
	if err == nil {
		stored, err = c.service.terminals.RecordExit(ctx, process.RecordExitInput{
			TenantID: c.tenantID, CredentialID: c.credentialID, TerminalID: terminalID, EventID: event.GetEventId(), Result: result,
		})
	}
	if err != nil {
		if classify(ctx, err) == failureInvalid {
			// The daemon will stop sending the event, so the terminal must be
			// known to have an undelivered result first.
			if markErr := c.reportUnresolved(ctx, []domain.TerminalID{terminalID}); markErr != nil {
				return false, markErr
			}
		}
		return false, err
	}
	committed := stored.CredentialID == c.credentialID && domain.StoresEvent(stored, event.GetEventId(), result)
	if committed && (result.StdoutOffset != nil || result.StderrOffset != nil) {
		c.service.output.Seal(ctx, stored)
	}
	return committed, nil
}

// answerOutput caches a chunk and returns the answer to it.
func (c *serverConn) answerOutput(ctx context.Context, chunk *linkv1.OutputChunk) (*linkv1.ConnectResponse, error) {
	accepted, length, err := c.cacheOutput(ctx, chunk)
	if err == nil {
		return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_OutputAck{OutputAck: &linkv1.OutputAck{
			TerminalId: chunk.GetTerminalId(), Channel: chunk.GetChannel(), Accepted: accepted, Length: length, RequestId: chunk.GetRequestId(),
		}}}, nil
	}
	reason := linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TEMPORARY
	switch classify(ctx, err) {
	case failureConnection:
		return nil, err
	case failureUnavailable:
		reason = linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TERMINAL_UNAVAILABLE
	case failureInvalid:
		reason = linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_INVALID_CHUNK
	case failureTemporary:
		c.logTemporary(ctx, "output_chunk", slog.String("terminal_id", chunk.GetTerminalId()), slog.Any("error", err))
	}
	return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_OutputReject{OutputReject: &linkv1.OutputReject{RequestId: chunk.GetRequestId(), Reason: reason}}}, nil
}

func (c *serverConn) cacheOutput(ctx context.Context, chunk *linkv1.OutputChunk) (bool, int64, error) {
	terminalID, err := parseTerminalID(chunk.GetTerminalId())
	if err != nil {
		return false, 0, err
	}
	channel, err := channelFromProto(chunk.GetChannel())
	if err != nil || chunk.GetOffset() < 0 {
		return false, 0, invalidMessage("invalid output channel or offset", "channel")
	}
	term := domain.Terminal{TenantID: c.tenantID, WorkspaceID: c.workspaceID, CredentialID: c.credentialID, ID: terminalID}
	if err = c.CheckOutputSource(ctx, term); err != nil {
		return false, 0, err
	}
	return c.service.output.Append(ctx, term, channel, chunk.GetOffset(), chunk.GetData())
}

// CheckOutputSource verifies that the connection is still authorized to introduce bytes for term.
func (c *serverConn) CheckOutputSource(ctx context.Context, term domain.Terminal) error {
	readCtx, cancel := context.WithTimeout(ctx, credentialCheckTimeout)
	defer cancel()
	return c.service.connections.CheckOutputSource(readCtx, term)
}

func (c *serverConn) reportUnresolved(ctx context.Context, ids []domain.TerminalID) error {
	return c.service.connections.ReportUnresolved(ctx, connection.ReportUnresolvedInput{
		TenantID: c.tenantID, CredentialID: c.credentialID, TerminalIDs: ids,
	})
}

func parseTerminalID(raw string) (domain.TerminalID, error) {
	id, err := domain.ParseTerminalID(raw)
	if err != nil {
		return domain.TerminalID{}, invalidMessage("invalid terminal ID", "terminal_id")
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

func eventReject(id string, reason linkv1.EventRejectReason) *linkv1.ConnectResponse {
	return &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_EventReject{EventReject: &linkv1.EventReject{EventId: id, Reason: reason}}}
}

func channelToProto(channel domain.Channel) linkv1.Channel {
	if channel == domain.ChannelStderr {
		return linkv1.Channel_CHANNEL_STDERR
	}
	return linkv1.Channel_CHANNEL_STDOUT
}

func channelFromProto(channel linkv1.Channel) (domain.Channel, error) {
	switch channel {
	case linkv1.Channel_CHANNEL_STDOUT:
		return domain.ChannelStdout, nil
	case linkv1.Channel_CHANNEL_STDERR:
		return domain.ChannelStderr, nil
	default:
		return "", errors.New("workspace link: unknown output channel")
	}
}

// terminalResult converts the result of an event. An event without a result
// kind converts to a result that validation rejects. A kind this server does
// not know is another error, because a newer server may store it.
func terminalResult(event *linkv1.FinalEvent) (domain.TerminalResult, error) {
	result := domain.TerminalResult{
		ExitCode: event.ExitCode, Signal: event.GetSignal(), FailureReason: event.GetFailureReason(),
		StdoutOffset: event.StdoutOffset, StderrOffset: event.StderrOffset,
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
		return domain.TerminalResult{}, fmt.Errorf("workspace link: unknown result kind %d", event.GetResult())
	}
	return result, nil
}
