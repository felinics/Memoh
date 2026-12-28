package integration_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestAskAnswerThroughWorker(t *testing.T) {
	t.Parallel()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermChatUse, public.PermProvidersRead)
	api, gate, start, prompt := openOperator(t, ac)
	close(gate.ack)
	close(gate.advance)
	start()
	srv := rpckittest.NewEdgeServer(t, api.RegisterBusiness, rpckittest.WithStaticAuth(ac))
	chat := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 25*time.Second)
	defer cancel()
	conversation := uuid.NewV7().String()
	watch := func(id string) (op.Settlement, error) {
		return api.Operator().WatchTurn(ctx, ac.TenantID, ac.ActorID, conversation, id, "", func(op.Event) error { return nil })
	}
	submit := func(cmd op.Command) (op.Submission, op.Settlement) {
		t.Helper()
		req := op.Submission{TenantID: ac.TenantID, ActorID: ac.ActorID, ConversationID: conversation, MessageID: uuid.NewV7().String(), Action: cmd}
		if _, err := api.Operator().SubmitControl(ctx, req); err != nil {
			t.Fatal(err)
		}
		result, err := watch(req.MessageID)
		if err != nil {
			t.Fatal(err)
		}
		return req, result
	}
	first, initial := submit(prompt)
	if initial.CompletedTurnClock == nil || gate.modelCalls.Load() != 1 {
		t.Fatal("expected a single opening inference")
	}
	form := op.AskForm{Questions: []op.AskQuestion{
		{ID: "choice", Question: "Pick", Options: []op.AskOption{{Label: "A"}, {Label: "B"}}},
		{ID: "text", Question: "Note", IsSecret: true},
	}}
	create, created := submit(&op.CreateAskCommand{Form: form})
	if created.CompletedTurnClock != nil || gate.modelCalls.Load() != 1 {
		t.Fatal("creating a form must not run the model")
	}
	read := func(known *int64) *pb.GetConversationResponse {
		t.Helper()
		res, err := chat.GetConversation(ctx, &pb.GetConversationRequest{
			ConversationId: conversation, ExpectedRevertClock: new(int64), KnownHeadCommitIndex: known,
		})
		return rpckittest.Must(t, res, err)
	}
	page := read(nil)
	pending := page.GetPendingAsks()
	if len(pending) != 1 || pending[0].GetAskId() != 1 || len(pending[0].GetQuestions()) != 2 || !pending[0].GetQuestions()[1].GetIsSecret() {
		t.Fatal("pending form missing")
	}
	if page.GetState().GetTurnOpen() || page.GetState().GetTurnClock() != *initial.CompletedTurnClock {
		t.Fatal("creating a form changed the turn")
	}
	notes := [2]string{uuid.NewV7().String(), uuid.NewV7().String()}
	response := &pb.SubmitAskResponse{
		AskId: pending[0].GetAskId(), ExpectedRevertClock: new(page.GetState().GetRevertClock()),
		Answers: map[string]*pb.QuestionAnswer{
			"choice": {Answers: []string{"B"}}, "text": {UserNote: &notes[0]},
		},
	}
	req := &pb.SubmitControlRequest{
		ConversationId: conversation, ExpectedTurnClock: page.GetState().GetTurnClock(), MessageId: uuid.NewV7().String(),
		Action: &pb.SubmitControlRequest_SubmitAskResponse{SubmitAskResponse: response},
	}
	// Matching the owner and permissions does not replace an interactive session.
	token := authctxtest.Machine(ac.ActorID, ac.TenantID, authctx.CredentialPAT, public.PermChatUse, public.PermProvidersRead)
	pat := rpckittest.NewEdgeServer(t, api.RegisterBusiness, rpckittest.WithStaticAuth(token))
	patChat := agentsessionv1connect.NewAgentChatServiceClient(pat.ConnectClient())
	_, err := patChat.SubmitControl(ctx, req)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	head := page.GetState().GetHeadCommitIndex()
	if cached := read(&head); !cached.GetUnchanged() || cached.GetState().GetTurnOpen() || len(cached.GetPendingAsks()) != 1 ||
		!proto.Equal(cached.GetPendingAsks()[0], pending[0]) || gate.modelCalls.Load() != 1 {
		t.Fatal("conditional refresh after PAT rejection lost or advanced the pending form")
	}
	requests := [2]*pb.SubmitControlRequest{req, proto.CloneOf(req)}
	requests[1].MessageId = uuid.NewV7().String()
	requests[1].GetSubmitAskResponse().GetAnswers()["text"].UserNote = &notes[1]
	winner, answered := raceAskAnswers(ctx, t, srv, requests, watch)
	req, note := requests[winner], notes[winner]
	after := read(nil)
	if answered.CompletedTurnClock == nil || *answered.CompletedTurnClock != *initial.CompletedTurnClock+1 ||
		after.GetState().GetOutcome() != pb.ChatOutcome_CHAT_OUTCOME_SUCCESS {
		t.Fatal("expected the answer to complete one new turn")
	}
	if len(after.GetPendingAsks()) != 0 || gate.modelCalls.Load() != 2 {
		t.Fatalf("pending=%d requests=%d", len(after.GetPendingAsks()), gate.modelCalls.Load())
	}
	request := *gate.lastRequest.Load()
	verifyAnswerRequest(t, request, form, note)
	if bytes.Contains(request, []byte(notes[1-winner])) {
		t.Fatal("the losing answer reached the model")
	}
	span := &pb.GetConversationHistoryRequest{
		Range: &pb.ConversationRange{ConversationId: conversation, AfterCommitIndex: head},
	}
	patObserver := agentsessionv1connect.NewAgentObservationServiceClient(pat.ConnectClient())
	_, err = patObserver.GetConversationHistory(ctx, span)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	observer := agentsessionv1connect.NewAgentObservationServiceClient(srv.ConnectClient())
	history, err := observer.GetConversationHistory(ctx, span)
	if err != nil || history.GetNext() != nil || strings.Contains(history.String(), note) || strings.Contains(after.String(), note) {
		t.Fatalf("expected complete history without the secret answer: %v", err)
	}
	want := &pb.AnsweredAsk{Form: pending[0], MessageId: req.GetMessageId(), Answers: map[string]*pb.QuestionAnswer{
		"choice": {Answers: []string{"B"}}, "text": {},
	}}
	verifyAnswerProjection(t, after.GetItems(), want)
	messages := make([]*pb.ChatItem, 0, len(history.GetItems()))
	for _, record := range history.GetItems() {
		messages = append(messages, record.GetMessage())
	}
	verifyAnswerProjection(t, messages, want)
	_, err = patChat.SubmitControl(ctx, req)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	if _, err = chat.SubmitControl(ctx, req); err != nil {
		t.Fatalf("retry original answer: %v", err)
	}
	if _, err = api.Operator().SubmitControl(ctx, create); err != nil {
		t.Fatalf("retry original creation: %v", err)
	}
	ids := []string{first.MessageID, create.MessageID, req.GetMessageId()}
	req.MessageId = uuid.NewV7().String()
	req.ExpectedTurnClock = after.GetState().GetTurnClock()
	_, err = chat.SubmitControl(ctx, req)
	rpckittest.RequireCode(t, err, connect.CodeAlreadyExists, public.CodeClockConflict)

	query := &pb.GetConversationRequest{ConversationId: conversation, CheckMessageIds: ids}
	_, err = patChat.GetConversation(ctx, query)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeCustomerOnly)
	status, err := chat.GetConversation(ctx, query)
	if err != nil {
		t.Fatal(err)
	}
	if got := status.GetRecordedMessageIds(); !slices.Equal(got, []string{first.MessageID}) {
		t.Fatalf("expected only the original text message receipt, got %v", got)
	}
	if state := status.GetState(); state.GetTurnOpen() || state.GetHeadCommitIndex() != after.GetState().GetHeadCommitIndex() || gate.modelCalls.Load() != 2 {
		t.Fatal("replay changed history or triggered inference")
	}
	if strings.Contains(status.String(), note) {
		t.Fatal("conversation with message receipts leaked the secret answer")
	}
}

func raceAskAnswers(
	ctx context.Context, t *testing.T, srv *rpckittest.EdgeServer,
	requests [2]*pb.SubmitControlRequest, watch func(string) (op.Settlement, error),
) (int, op.Settlement) {
	t.Helper()
	var ready, done sync.WaitGroup
	var errs [2]error
	ready.Add(len(requests))
	for i, req := range requests {
		client := agentsessionv1connect.NewAgentChatServiceClient(srv.ConnectClient())
		done.Go(func() {
			ready.Done()
			ready.Wait()
			_, errs[i] = client.SubmitControl(ctx, req)
		})
	}
	done.Wait()

	// A competing command may lose at admission or when the worker settles it.
	winner := -1
	var result op.Settlement
	for i, err := range errs {
		if err != nil {
			rpckittest.RequireCode(t, err, connect.CodeAlreadyExists, public.CodeClockConflict)
			continue
		}
		settled, watchErr := watch(requests[i].GetMessageId())
		if hasErrCode(watchErr, public.CodeClockConflict) {
			continue
		}
		if watchErr != nil || settled.CompletedTurnClock == nil || winner != -1 {
			t.Fatalf("expected exactly one completed answer, prior winner=%d, watch error=%v", winner, watchErr)
		}
		winner, result = i, settled
	}
	if winner == -1 {
		t.Fatal("neither answer completed")
	}
	return winner, result
}

func verifyAnswerProjection(t *testing.T, items []*pb.ChatItem, want *pb.AnsweredAsk) {
	t.Helper()
	var count int
	for _, item := range items {
		if answer := item.GetAnsweredAsk(); answer != nil {
			count++
			if !proto.Equal(answer, want) {
				t.Fatal("expected the original form, selected option and empty secret answer")
			}
		}
	}
	if count != 1 {
		t.Fatalf("expected one answer in history, got %d", count)
	}
}

func verifyAnswerRequest(t *testing.T, request []byte, form op.AskForm, note string) {
	t.Helper()
	if bytes.Count(request, []byte(note)) != 1 || bytes.Count(request, []byte(domain.PayloadTypeAskUserAnswered)) != 1 {
		t.Fatal("expected one original response in the model request")
	}
	var wire struct {
		Input []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(request, &wire); err != nil {
		t.Fatal(err)
	}
	var raw string
	for _, item := range wire.Input {
		for _, part := range item.Content {
			if item.Role == "user" && part.Type == "input_text" && strings.Contains(part.Text, note) {
				raw = part.Text
			}
		}
	}
	var event struct {
		Type      string         `json:"type"`
		AskID     int64          `json:"ask_id"`
		Questions op.AskForm     `json:"questions"`
		Answer    op.AskResponse `json:"answer"`
	}
	if json.Unmarshal([]byte(raw), &event) != nil || event.Type != domain.PayloadTypeAskUserAnswered || event.AskID != 1 ||
		!reflect.DeepEqual(event.Questions, form) || !slices.Equal(event.Answer.Answers["choice"].Answers, []string{"B"}) ||
		!reflect.DeepEqual(event.Answer.Answers["text"].UserNote, &note) {
		t.Fatal("expected the original form and both answers in a user input")
	}
}

func TestAskReceiptsAfterRedisLossAndRevert(t *testing.T) {
	t.Parallel()
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	ac := authctxtest.Customer(actor, tenant, public.PermChatUse, public.PermProvidersRead)
	stack := openKodexStack(t, ac, false)
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), ac), 25*time.Second)
	defer cancel()
	seedClosedKodexSession(ctx, t, stack, tenant, actor, conv, stack.appendSuccess)
	stack.start()
	chat := stack.api.Operator()
	read := func(svc op.Service) op.Conversation {
		t.Helper()
		page, err := svc.GetConversation(ctx, tenant, actor, op.ConversationRequest{ConversationID: conv.String()})
		if err != nil {
			t.Fatal(err)
		}
		return page
	}
	apply := func(req op.Submission) op.Conversation {
		t.Helper()
		if _, err := chat.SubmitControl(ctx, req); err != nil {
			t.Fatal(err)
		}
		if _, err := chat.WatchTurn(ctx, tenant, actor, conv.String(), req.MessageID, "", func(op.Event) error { return nil }); err != nil {
			t.Fatal(err)
		}
		return read(chat)
	}
	form := op.AskForm{Questions: []op.AskQuestion{{ID: "q", Question: "Which target?"}}}
	create := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: conv.String(), MessageID: uuid.NewV7().String(),
		ExpectedTurnClock: read(chat).State.TurnClock, Action: &op.CreateAskCommand{Form: form},
	}
	first := apply(create)
	if len(first.PendingAsks) != 1 {
		t.Fatal("expected one pending form")
	}
	id := first.PendingAsks[0].AskID
	answer := create
	answer.MessageID = uuid.NewV7().String()
	answer.Action = &op.AnswerCommand{AskID: id, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{
		"q": {UserNote: new("local")},
	}}}
	answered := apply(answer)
	if len(answered.PendingAsks) != 0 || answered.State.TurnClock != answer.ExpectedTurnClock+1 {
		t.Fatal("answer did not advance the turn")
	}
	next := create
	next.MessageID, next.ExpectedTurnClock = uuid.NewV7().String(), answered.State.TurnClock
	before := apply(next)
	if len(before.PendingAsks) != 1 || before.PendingAsks[0].AskID <= id {
		t.Fatal("expected a distinct second form")
	}

	// With no Redis receipts, only the committed sources can identify the retries.
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	cold := sessionoperator.New(stack.pools.App, stack.store, turns, func(context.Context, domain.WakeupRequest) error {
		t.Error("replaying a settled request woke the worker")
		return nil
	}, nil)
	changedClock, changedPayload := answer, answer
	changedClock.ExpectedTurnClock++
	changedPayload.Action = &op.AnswerCommand{AskID: id, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{
		"q": {Skipped: true},
	}}}
	for _, changed := range []op.Submission{changedClock, changedPayload} {
		if got, err := cold.SubmitControl(ctx, changed); !hasErrCode(err, public.CodeClockConflict) || got != (op.Admission{}) {
			t.Errorf("expected a conflict for changed retry at clock %d: %+v, %v", changed.ExpectedTurnClock, got, err)
		}
	}
	for _, original := range []op.Submission{create, answer} {
		got, err := cold.SubmitControl(ctx, original)
		want := op.Admission{ConversationID: original.ConversationID, MessageID: original.MessageID}
		if err != nil || got != want {
			t.Errorf("recover %T receipt: %+v, %v", original.Action, got, err)
		}
	}
	if state := read(cold).State; state.TurnOpen || state.TurnClock != before.State.TurnClock ||
		state.HistoryHead != before.State.HistoryHead || stack.upstreamHits.Load() != 1 {
		t.Fatal("receipt recovery changed history or triggered inference")
	}

	// Reopen the original form and discard the second one in the same truncation.
	sid, err := turncontrol.SessionID(tenant, actor, conv.String())
	if err != nil {
		t.Fatal(err)
	}
	if err = stack.pools.App.WithinTenantTx(ctx, tenant, nil, func(ctx context.Context, tx db.Tx) error {
		_, revertErr := stack.store.RevertTo(ctx, tx, store.RevertToParams{
			TenantID: tenant, SessionID: sid, TargetCommitIndex: first.State.HeadCommitIndex, AllowClosedTurn: true,
			Fence: domain.SessionFence{TurnClock: before.State.TurnClock, RevertClock: before.State.RevertClock},
		})
		return revertErr
	}); err != nil {
		t.Fatal(err)
	}
	reverted := read(chat)
	if reverted.State.RevertClock != before.State.RevertClock+1 || len(reverted.PendingAsks) != 1 || reverted.PendingAsks[0].AskID != id {
		t.Fatal("revert did not restore the original pending form in a new revision")
	}
	// A fresh message ID and current turn clock isolate the stale revision check.
	stale := answer
	stale.MessageID, stale.ExpectedTurnClock = uuid.NewV7().String(), reverted.State.TurnClock
	if got, err := chat.SubmitControl(ctx, stale); !hasErrCode(err, public.CodeClockConflict) || got != (op.Admission{}) {
		t.Fatalf("stale answer after revert: %+v, %v", got, err)
	}
	next.MessageID, next.ExpectedTurnClock = uuid.NewV7().String(), reverted.State.TurnClock
	next.Action = &op.CreateAskCommand{ExpectedRevertClock: reverted.State.RevertClock, Form: form}
	after := apply(next)
	if len(after.PendingAsks) != 2 || after.PendingAsks[0].AskID != id ||
		after.PendingAsks[1].AskID <= before.PendingAsks[0].AskID || stack.upstreamHits.Load() != 1 {
		t.Fatal("revert reused a discarded form ID or allowed a stale answer")
	}
}
