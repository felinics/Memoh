package transport

import (
	"context"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type segmentChatOperator struct {
	op.Service
	convReq  op.ConversationRequest
	workReq  op.WorkRequest
	page     op.Conversation
	workPage op.WorkPage
}

func (s *segmentChatOperator) GetConversation(_ context.Context, _, _ uuid.UUID, req op.ConversationRequest) (op.Conversation, error) {
	s.convReq = req
	return s.page, nil
}

func (s *segmentChatOperator) GetChatWork(_ context.Context, _, _ uuid.UUID, req op.WorkRequest) (op.WorkPage, error) {
	s.workReq = req
	return s.workPage, nil
}

func TestConversationOpenWorkAndNestedProgressMapping(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	convID := uuid.NewV7().String()
	groupFirst := &public.CommitPos{CommitIndex: 2, PartIndex: 0}
	groupLast := &public.CommitPos{CommitIndex: 12, PartIndex: 3}
	noteFirst := &public.CommitPos{CommitIndex: 2, PartIndex: 0}
	noteLast := &public.CommitPos{CommitIndex: 7, PartIndex: 1}
	notePos := &public.CommitPos{CommitIndex: 8, PartIndex: 0}
	nextBefore := &public.CommitPos{CommitIndex: 5, PartIndex: 0}
	toolPos := &public.CommitPos{CommitIndex: 9, PartIndex: 0}
	reasonPos := &public.CommitPos{CommitIndex: 10, PartIndex: 0}
	leafPos := &public.CommitPos{CommitIndex: 11, PartIndex: 0}
	before := &public.CommitPos{CommitIndex: 20, PartIndex: 1}

	svc := &segmentChatOperator{
		page: op.Conversation{
			Items: []op.Item{{
				Pos: groupFirst,
				Content: op.WorkGroup{
					First: groupFirst, Last: groupLast,
					ToolCount: 4, ProgressCount: 2, ReasoningCount: 1,
					OpenPage: &op.WorkPage{
						Segmented:  true,
						NextBefore: nextBefore,
						Items: []op.Item{
							{
								Pos: notePos,
								ProgressWork: &op.WorkGroup{
									First: noteFirst, Last: noteLast,
									ToolCount: 3, ProgressCount: 1, ReasoningCount: 0,
								},
								Content: op.Progress("step done"),
							},
							{
								Pos: toolPos,
								Content: op.Tool{
									InstanceID: "call-1", Name: "lookup",
									ArgumentsJSON: `{"q":"hi"}`, ResultJSON: `{"ok":true}`,
								},
							},
							{Pos: reasonPos, Content: op.ReasoningText("tail thought")},
							{Pos: leafPos, Content: op.Progress("leaf note")},
						},
					},
				},
			}},
		},
	}
	srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(ac))
	client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())

	conv, err := client.GetConversation(t.Context(), &agentsessionv1.GetConversationRequest{
		ConversationId:       convID,
		Before:               toChatPosition(before),
		ExpectedRevertClock:  new(int64(3)),
		KnownHeadCommitIndex: new(int64(15)),
		CheckMessageIds:      []string{"msg-1"},
		IncludeOpenWork:      true,
	})
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if !svc.convReq.IncludeOpenWork {
		t.Fatalf("IncludeOpenWork not forwarded: %+v", svc.convReq)
	}
	if got := svc.convReq.Before; got == nil || *got != *before {
		t.Fatalf("Before = %v, want %v", got, before)
	}
	if len(conv.GetItems()) != 1 {
		t.Fatalf("items = %d, want 1", len(conv.GetItems()))
	}
	wantWork := &agentsessionv1.ChatWorkGroup{
		First: toChatPosition(groupFirst), Last: toChatPosition(groupLast),
		ToolCount: 4, ProgressCount: 2, ReasoningCount: 1,
		OpenPage: &agentsessionv1.GetChatWorkResponse{
			Segmented:  true,
			NextBefore: toChatPosition(nextBefore),
			Items: []*agentsessionv1.ChatItem{
				{
					Pos: toChatPosition(notePos),
					ProgressWork: &agentsessionv1.ChatWorkGroup{
						First: toChatPosition(noteFirst), Last: toChatPosition(noteLast),
						ToolCount: 3, ProgressCount: 1, ReasoningCount: 0,
					},
					Content: &agentsessionv1.ChatItem_Progress{Progress: "step done"},
				},
				{
					Pos: toChatPosition(toolPos),
					Content: &agentsessionv1.ChatItem_Tool{Tool: &agentsessionv1.ChatTool{
						InstanceId: "call-1", Name: "lookup",
						ArgumentsJson: `{"q":"hi"}`, ResultJson: `{"ok":true}`,
					}},
				},
				{
					Pos:     toChatPosition(reasonPos),
					Content: &agentsessionv1.ChatItem_ReasoningText{ReasoningText: "tail thought"},
				},
				{
					Pos:     toChatPosition(leafPos),
					Content: &agentsessionv1.ChatItem_Progress{Progress: "leaf note"},
				},
			},
		},
	}
	gotWork := conv.GetItems()[0].GetWork()
	if !proto.Equal(gotWork, wantWork) {
		t.Fatalf("work group = %v, want %v", gotWork, wantWork)
	}
	openItems := gotWork.GetOpenPage().GetItems()
	if openItems[0].GetProgressWork().GetOpenPage() != nil {
		t.Fatalf("nested progress_work unexpectedly populated open_page: %v", openItems[0].GetProgressWork())
	}
	if openItems[1].GetProgressWork() != nil || openItems[2].GetProgressWork() != nil || openItems[3].GetProgressWork() != nil {
		t.Fatalf("direct tail items unexpectedly populated progress_work: %v", openItems[1:])
	}
	if gotWork.GetOpenPage().GetNextFirst() != nil {
		t.Fatalf("segmented open_page unexpectedly populated next_first: %v", gotWork.GetOpenPage().GetNextFirst())
	}
}

func TestGetChatWorkSegmentedAndTailPageMapping(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	convID := uuid.NewV7().String()
	first := &public.CommitPos{CommitIndex: 1, PartIndex: 0}
	last := &public.CommitPos{CommitIndex: 14, PartIndex: 2}
	before := &public.CommitPos{CommitIndex: 10, PartIndex: 0}
	nextBefore := &public.CommitPos{CommitIndex: 4, PartIndex: 1}
	nextFirst := &public.CommitPos{CommitIndex: 6, PartIndex: 2}
	notePos := &public.CommitPos{CommitIndex: 8, PartIndex: 0}
	spanFirst := &public.CommitPos{CommitIndex: 5, PartIndex: 0}
	spanLast := &public.CommitPos{CommitIndex: 7, PartIndex: 2}
	toolPos := &public.CommitPos{CommitIndex: 9, PartIndex: 0}

	t.Run("segmented page forwards before and returns next_before", func(t *testing.T) {
		t.Parallel()
		svc := &segmentChatOperator{
			workPage: op.WorkPage{
				Segmented:  true,
				NextBefore: nextBefore,
				Items: []op.Item{
					{
						Pos: notePos,
						ProgressWork: &op.WorkGroup{
							First: spanFirst, Last: spanLast,
							ToolCount: 2, ProgressCount: 0, ReasoningCount: 1,
						},
						Content: op.Progress("checkpoint"),
					},
					{
						Pos:     toolPos,
						Content: op.Tool{InstanceID: "call-2", Name: "run"},
					},
				},
			},
		}
		srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(ac))
		client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())

		resp, err := client.GetChatWork(t.Context(), &agentsessionv1.GetChatWorkRequest{
			ConversationId:      convID,
			ExpectedRevertClock: 7,
			First:               toChatPosition(first),
			Last:                toChatPosition(last),
			Segmented:           true,
			Before:              toChatPosition(before),
		})
		if err != nil {
			t.Fatalf("GetChatWork: %v", err)
		}
		if !svc.workReq.Segmented || svc.workReq.Before == nil || *svc.workReq.Before != *before {
			t.Fatalf("WorkRequest = %+v, want segmented=true before=%v", svc.workReq, before)
		}
		if svc.workReq.First == nil || *svc.workReq.First != *first || svc.workReq.Last == nil || *svc.workReq.Last != *last {
			t.Fatalf("bounds not forwarded: %+v", svc.workReq)
		}
		want := &agentsessionv1.GetChatWorkResponse{
			Segmented:  true,
			NextBefore: toChatPosition(nextBefore),
			Items: []*agentsessionv1.ChatItem{
				{
					Pos: toChatPosition(notePos),
					ProgressWork: &agentsessionv1.ChatWorkGroup{
						First: toChatPosition(spanFirst), Last: toChatPosition(spanLast),
						ToolCount: 2, ProgressCount: 0, ReasoningCount: 1,
					},
					Content: &agentsessionv1.ChatItem_Progress{Progress: "checkpoint"},
				},
				{
					Pos:     toChatPosition(toolPos),
					Content: &agentsessionv1.ChatItem_Tool{Tool: &agentsessionv1.ChatTool{InstanceId: "call-2", Name: "run"}},
				},
			},
		}
		if !proto.Equal(resp, want) {
			t.Fatalf("GetChatWorkResponse = %v, want %v", resp, want)
		}
		if resp.GetNextFirst() != nil {
			t.Fatalf("unexpected next_first: %v", resp.GetNextFirst())
		}
	})

	t.Run("tail page when server declines segmentation", func(t *testing.T) {
		t.Parallel()
		svc := &segmentChatOperator{
			workPage: op.WorkPage{
				Segmented: false,
				NextFirst: nextFirst,
				Items: []op.Item{
					{Pos: first, Content: op.ReasoningText("plan")},
				},
			},
		}
		srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(ac))
		client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())

		resp, err := client.GetChatWork(t.Context(), &agentsessionv1.GetChatWorkRequest{
			ConversationId:      convID,
			ExpectedRevertClock: 7,
			First:               toChatPosition(first),
			Last:                toChatPosition(last),
			Segmented:           true,
		})
		if err != nil {
			t.Fatalf("GetChatWork: %v", err)
		}
		if !svc.workReq.Segmented || svc.workReq.Before != nil {
			t.Fatalf("WorkRequest = %+v, want segmented=true before=nil", svc.workReq)
		}
		want := &agentsessionv1.GetChatWorkResponse{
			Segmented: false,
			NextFirst: toChatPosition(nextFirst),
			Items: []*agentsessionv1.ChatItem{
				{Pos: toChatPosition(first), Content: &agentsessionv1.ChatItem_ReasoningText{ReasoningText: "plan"}},
			},
		}
		if !proto.Equal(resp, want) {
			t.Fatalf("GetChatWorkResponse = %v, want %v", resp, want)
		}
		if resp.GetNextBefore() != nil || resp.GetItems()[0].GetProgressWork() != nil {
			t.Fatalf("unexpected segmented fields on fallback response: %v", resp)
		}
	})
}

func TestChatHistoryLegacyCompatibility(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	first := &public.CommitPos{CommitIndex: 1, PartIndex: 0}
	last := &public.CommitPos{CommitIndex: 3, PartIndex: 1}
	nextFirst := &public.CommitPos{CommitIndex: 2, PartIndex: 0}

	svc := &segmentChatOperator{
		page: op.Conversation{
			Items: []op.Item{{
				Pos: first,
				Content: op.WorkGroup{
					First: first, Last: last, ToolCount: 1, ProgressCount: 1, ReasoningCount: 1,
				},
			}},
		},
		workPage: op.WorkPage{
			NextFirst: nextFirst,
			Items:     []op.Item{{Pos: first, Content: op.Progress("legacy note")}},
		},
	}
	srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(ac))
	client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())

	conv, err := client.GetConversation(t.Context(), &agentsessionv1.GetConversationRequest{
		ConversationId: uuid.NewV7().String(),
	})
	if err != nil {
		t.Fatalf("GetConversation: %v", err)
	}
	if svc.convReq.IncludeOpenWork {
		t.Fatalf("legacy GetConversation set IncludeOpenWork")
	}
	gotWork := conv.GetItems()[0].GetWork()
	wantWork := &agentsessionv1.ChatWorkGroup{
		First: toChatPosition(first), Last: toChatPosition(last),
		ToolCount: 1, ProgressCount: 1, ReasoningCount: 1,
	}
	if !proto.Equal(gotWork, wantWork) || gotWork.GetOpenPage() != nil {
		t.Fatalf("legacy work group = %v, want %v", gotWork, wantWork)
	}

	work, err := client.GetChatWork(t.Context(), &agentsessionv1.GetChatWorkRequest{
		ConversationId: uuid.NewV7().String(),
		First:          toChatPosition(first),
		Last:           toChatPosition(last),
	})
	if err != nil {
		t.Fatalf("GetChatWork: %v", err)
	}
	if svc.workReq.Segmented || svc.workReq.Before != nil {
		t.Fatalf("legacy WorkRequest = %+v, want segmented=false before=nil", svc.workReq)
	}
	wantPage := &agentsessionv1.GetChatWorkResponse{
		NextFirst: toChatPosition(nextFirst),
		Items: []*agentsessionv1.ChatItem{
			{Pos: toChatPosition(first), Content: &agentsessionv1.ChatItem_Progress{Progress: "legacy note"}},
		},
	}
	if !proto.Equal(work, wantPage) || work.GetSegmented() || work.GetNextBefore() != nil || work.GetItems()[0].GetProgressWork() != nil {
		t.Fatalf("legacy work page = %v, want %v", work, wantPage)
	}
}

func TestChatSegmentHelpersNilAndErrors(t *testing.T) {
	t.Parallel()
	if got, err := toChatWorkGroup(op.WorkGroup{}); err != nil || got.GetOpenPage() != nil {
		t.Fatalf("absent open page = (%v, %v)", got, err)
	}
	if got, err := toChatItems([]op.Item{{Content: op.Progress("leaf")}}); err != nil || len(got) != 1 || got[0].GetProgressWork() != nil {
		t.Fatalf("leaf progress work = (%v, %v)", got, err)
	}
	if _, err := toChatWorkGroup(op.WorkGroup{
		OpenPage: &op.WorkPage{Items: []op.Item{{}}},
	}); err == nil {
		t.Fatalf("expected error from invalid item inside open_page")
	}

	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse)
	t.Run("GetConversation propagates open_page conversion error", func(t *testing.T) {
		t.Parallel()
		svc := &segmentChatOperator{
			page: op.Conversation{
				Items: []op.Item{{
					Content: op.WorkGroup{
						OpenPage: &op.WorkPage{Items: []op.Item{{}}},
					},
				}},
			},
		}
		srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(ac))
		client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())
		_, err := client.GetConversation(t.Context(), &agentsessionv1.GetConversationRequest{
			ConversationId: uuid.NewV7().String(), IncludeOpenWork: true,
		})
		rpckittest.RequireCode(t, err, connect.CodeInternal, "")
	})

	t.Run("GetChatWork propagates progress_work conversion error", func(t *testing.T) {
		t.Parallel()
		svc := &segmentChatOperator{
			workPage: op.WorkPage{
				Items: []op.Item{{
					ProgressWork: &op.WorkGroup{
						OpenPage: &op.WorkPage{Items: []op.Item{{}}},
					},
					Content: op.Progress("bad nested"),
				}},
			},
		}
		srv := rpckittest.NewEdgeServer(t, NewChatHandler(svc).RegisterBusiness, rpckittest.WithStaticAuth(ac))
		client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())
		_, err := client.GetChatWork(t.Context(), &agentsessionv1.GetChatWorkRequest{
			ConversationId: uuid.NewV7().String(), Segmented: true,
		})
		rpckittest.RequireCode(t, err, connect.CodeInternal, "")
	})
}
