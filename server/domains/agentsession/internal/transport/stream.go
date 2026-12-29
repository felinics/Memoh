package transport

import (
	"context"

	"connectrpc.com/connect/v2"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// RegisterStreams mounts read-only subscriptions with the customer interceptors.
func (h *ChatHandler) RegisterStreams(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if reg == nil {
		return
	}
	sd := agentsessionv1.File_memoh_agentsession_v1_stream_proto.Services().ByName("AgentStreamService")
	reg.MountRouter(router, sd, func(srv *connect.Server) {
		agentsessionv1connect.RegisterAgentStreamServiceHandler(srv, h)
	})
}

// WatchTurn observes the original submission without resubmitting it.
func (h *ChatHandler) WatchTurn(
	ctx context.Context,
	req *agentsessionv1.WatchTurnRequest,
	stream agentsessionv1connect.AgentStreamServiceWatchTurnServerStream,
) error {
	ac, err := chatActor(ctx)
	if err != nil {
		return err
	}
	setNoStore(ctx)
	emit := func(event sessionoperator.Event) error {
		resp, convErr := toWatchTurnEvent(event)
		if convErr != nil {
			return convErr
		}
		return stream.Send(resp)
	}
	result, err := h.svc.WatchTurn(ctx, ac.TenantID, ac.ActorID, req.GetConversationId(), req.GetMessageId(), req.GetAfterOffset(), emit)
	if err != nil {
		return err
	}
	clock := result.CompletedTurnClock
	if clock == nil {
		return stream.Send(&agentsessionv1.WatchTurnResponse{
			Event: &agentsessionv1.WatchTurnResponse_ControlApplied{ControlApplied: &agentsessionv1.ControlApplied{}},
		})
	}
	if *clock <= 0 {
		return apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "invalid completed turn clock")
	}
	return stream.Send(&agentsessionv1.WatchTurnResponse{
		Event: &agentsessionv1.WatchTurnResponse_CompletedTurnClock{CompletedTurnClock: *clock},
	})
}

func toWatchTurnEvent(event sessionoperator.Event) (*agentsessionv1.WatchTurnResponse, error) {
	resp := &agentsessionv1.WatchTurnResponse{RequestIndex: event.RequestIndex, Offset: event.Offset}
	switch content := event.Content.(type) {
	case sessionoperator.FailureNotice:
		resp.Event = &agentsessionv1.WatchTurnResponse_FailureNotice{FailureNotice: string(content)}
	case sessionoperator.TextDelta:
		resp.RequestBaseCommitIndex = content.RequestBaseCommitIndex
		resp.OutputIndex = int64(content.OutputIndex)
		resp.Event = &agentsessionv1.WatchTurnResponse_TextDelta{TextDelta: content.Text}
	case sessionoperator.ReasoningDelta:
		resp.RequestBaseCommitIndex = content.RequestBaseCommitIndex
		resp.OutputIndex = int64(content.OutputIndex)
		resp.Event = &agentsessionv1.WatchTurnResponse_ReasoningDelta{ReasoningDelta: content.Text}
	case sessionoperator.RequestCommitted:
		resp.Event = &agentsessionv1.WatchTurnResponse_RequestCommitIndex{RequestCommitIndex: event.CommitIndex}
	case sessionoperator.Tool:
		resp.ToolCommitIndex = event.CommitIndex
		resp.Event = &agentsessionv1.WatchTurnResponse_Tool{Tool: toChatTool(content)}
	default:
		return nil, apperr.New(apperr.KindInternal, public.CodeInvalidPayload, "unexpected chat stream content")
	}
	return resp, nil
}

// Observe sends replacement snapshots, independent of the temporary output stream.
func (h *ChatHandler) Observe(ctx context.Context, req *agentsessionv1.ObserveRequest, stream agentsessionv1connect.AgentStreamServiceObserveServerStream) error {
	o, err := h.observer(ctx)
	if err != nil {
		return err
	}
	return o.Observe(ctx, req.GetConversationId(), func(view sessionoperator.Observation) error {
		return stream.Send(&agentsessionv1.ObserveResponse{State: toConversationState(view)})
	})
}
