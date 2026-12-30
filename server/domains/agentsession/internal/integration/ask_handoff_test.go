package integration_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/agentcore/statemachine"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/client"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/runner"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sessionoperator"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/wire"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// Block only after the answer transaction has committed, before the runner
// can acknowledge its opening input or join it to an existing stream.
type askCommitGate struct {
	db.TenantTransactor
	key       store.TurnKey
	messageID string
	committed chan struct{}
}

func (g *askCommitGate) WithinTenantTx(ctx context.Context, tenant uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	var found bool
	err := g.TenantTransactor.WithinTenantTx(ctx, tenant, opts, func(txCtx context.Context, tx db.Tx) error {
		if applyErr := fn(txCtx, tx); applyErr != nil {
			return applyErr
		}
		var readErr error
		_, found, readErr = store.New().FindInput(txCtx, tx, tenant, g.key.SessionID, g.messageID)
		return readErr
	})
	if err != nil || !found {
		return err
	}
	close(g.committed)
	<-ctx.Done()
	return ctx.Err()
}

func TestAskAnswerLeaseHandoff(t *testing.T) {
	t.Parallel()
	t.Run("before_ack", func(t *testing.T) { testAskAnswerHandoff(t, false) })
	t.Run("before_join", func(t *testing.T) { testAskAnswerHandoff(t, true) })
}

func testAskAnswerHandoff(t *testing.T, join bool) {
	t.Helper()
	_, pools, st := openTestEnv(t)
	turns := store.NewTurnStore(redistest.Connect(t).NewClient(t))
	tenant, actor, conv := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	run, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ctx := authctxtest.WithCustomer(run, actor, tenant, public.PermChatUse, public.PermProvidersRead)
	sid, err := turncontrol.SessionID(tenant, actor, conv.String())
	if err != nil {
		t.Fatal(err)
	}
	key := store.TurnKey{TenantID: tenant, SessionID: sid}
	successor := &openingGate{
		TenantTransactor: pools.Worker, committed: make(chan struct{}), ack: make(chan struct{}), advance: make(chan struct{}),
	}
	upstream := newMockResponsesProbeServer(t, successor)
	// Client starts the in-memory server and initializes URL before provider creation.
	httpClient := upstream.Client()
	cfg := agentsession.DefaultConfig()
	cfg.AllowInsecureCustomBaseURL = true
	api := agentsession.New(cfg, agentsession.Dependencies{Pool: pools.App, HTTPClient: httpClient})
	t.Cleanup(api.DrainObservers)
	provider, err := api.Providers().CreateProvider(modelAdmin(ctx, tenant), llm.CreateProviderInput{
		TenantID: tenant, DisplayName: "Local gateway", AuthMode: llm.AuthModeNone,
		Config: llm.ResponsesConfig{BaseURL: upstream.URL + "/keyless", DefaultModel: "local"},
		Models: []llm.ModelSpec{{ID: "local", ContextWindow: new(int64(256000))}},
	})
	if err != nil {
		t.Fatal(err)
	}
	models := client.WorkerModels(client.New(client.Dependencies{
		TenantTx: pools.Worker, Store: st, AllowInsecureCustomBaseURL: cfg.AllowInsecureCustomBaseURL,
		Wire: wire.NewExecutor(wire.Options{AllowInsecureCustomBaseURL: cfg.AllowInsecureCustomBaseURL, HTTPClient: httpClient}),
	}))
	form := op.AskForm{Questions: []op.AskQuestion{
		{ID: "choice", Question: "Pick", Options: []op.AskOption{{Label: "A"}, {Label: "B"}}},
		{ID: "text", Question: "Note", IsSecret: true},
	}}
	owner := seedAskHandoff(ctx, t, pools.Worker, turns, key, actor, conv, provider.ID, form, join)
	note := uuid.NewV7().String()
	answer := op.Submission{
		TenantID: tenant, ActorID: actor, ConversationID: conv.String(), MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1,
		Action: &op.AnswerCommand{AskID: 1, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{
			"choice": {Answers: []string{"B"}}, "text": {UserNote: &note},
		}}},
	}
	// Deliver the operator's wake and the departing runner's handoff separately.
	wakes := make(chan domain.WakeupRequest, 1)
	enqueue := func(wakeCtx context.Context, req domain.WakeupRequest) error {
		select {
		case wakes <- req:
			return nil
		case <-wakeCtx.Done():
			return wakeCtx.Err()
		}
	}
	chat := sessionoperator.New(pools.App, st, turns, enqueue, nil)
	t.Cleanup(chat.BindObservationDrain())
	nextWake := func(reason domain.WakeupReason) domain.WakeupRequest {
		t.Helper()
		select {
		case wake := <-wakes:
			if wake.Reason != reason || wake.TenantID != tenant || wake.SessionID != sid {
				t.Fatalf("unexpected wake: %s", wake.Reason)
			}
			return wake
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return domain.WakeupRequest{}
		}
	}
	start := func(pool db.TenantTransactor, wake domain.WakeupRequest) *runner.Runner {
		t.Helper()
		worker := runner.New(pool, st, models, turns, enqueue, nil, 1)
		if startErr := worker.Start(run); startErr != nil {
			t.Fatal(startErr)
		}
		t.Cleanup(func() {
			stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(run), 5*time.Second)
			defer stopCancel()
			if stopErr := worker.Stop(stopCtx); stopErr != nil {
				t.Error(stopErr)
			}
		})
		if wakeErr := worker.Wake(ctx, wake); wakeErr != nil {
			t.Fatal(wakeErr)
		}
		return worker
	}
	admit := func(req op.Submission) domain.WakeupRequest {
		t.Helper()
		got, submitErr := chat.SubmitControl(ctx, req)
		if submitErr != nil || got != (op.Admission{ConversationID: req.ConversationID, MessageID: req.MessageID}) {
			t.Fatalf("answer admission: %+v, %v", got, submitErr)
		}
		return nextWake(domain.WakeupReasonSteer)
	}
	wake := admit(answer)
	queued := []string{answer.MessageID}
	var rivalID, rivalNote string
	if join {
		// The open turn accepts both answers before either worker runs. One
		// session wake drains both commands in their original queue order.
		rivalID, rivalNote = uuid.NewV7().String(), uuid.NewV7().String()
		rival := answer
		rival.MessageID = rivalID
		rival.Action = &op.AnswerCommand{AskID: 1, Response: op.AskResponse{Answers: map[string]op.QuestionAnswer{
			"choice": {Answers: []string{"A"}}, "text": {UserNote: &rivalNote},
		}}}
		admit(rival)
		queued = append(queued, rivalID)
	}
	checkQueue := func() {
		t.Helper()
		live, inspectErr := turns.Inspect(ctx, key)
		if inspectErr != nil || live.Running || live.MessageID != owner || len(live.Pending) != len(queued) {
			t.Fatalf("expected %d unconsumed answers without a lease: %v", len(queued), inspectErr)
		}
		for i, id := range queued {
			if live.Pending[i].MessageID != id {
				t.Fatalf("unexpected answer at queue position %d", i)
			}
		}
	}
	checkQueue()
	gate := &askCommitGate{TenantTransactor: pools.Worker, key: key, messageID: answer.MessageID, committed: make(chan struct{})}
	first := start(gate, wake)
	select {
	case <-gate.committed:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	baseline := func() store.SessionBaseline {
		t.Helper()
		var base store.SessionBaseline
		if readErr := pools.App.WithinTenantRead(ctx, tenant, func(readCtx context.Context, r db.Reader) error {
			var baseErr error
			base, baseErr = st.GetSessionBaseline(readCtx, r, tenant, sid)
			return baseErr
		}); readErr != nil || !base.TurnOpen || base.LeaseTokenHash == "" {
			t.Fatalf("missing fenced open turn: %v", readErr)
		}
		return base
	}
	old := baseline()
	committed := readHandoffAnswer(ctx, t, pools.App, key, answer.MessageID, note)
	if err = first.Stop(ctx); err != nil || !first.HandedOff() {
		t.Fatalf("worker did not hand off the committed answer: %v", err)
	}
	checkQueue()
	receipt, err := turns.Read(ctx, key, answer.MessageID, "")
	if err != nil || receipt.Result != nil || receipt.StreamID != answer.MessageID || successor.modelCalls.Load() != 0 {
		t.Fatalf("answer settled, joined or ran inference before takeover: %v", err)
	}
	start(successor, nextWake(domain.WakeupReasonHandoff))
	successor.waitForCommit(ctx, t)
	current := baseline()
	if current.LeaseTokenHash == old.LeaseTokenHash || current.TurnClock <= old.TurnClock {
		t.Fatal("successor did not replace the worker fence")
	}
	close(successor.ack)
	close(successor.advance)
	settled, err := chat.WatchTurn(ctx, tenant, actor, conv.String(), answer.MessageID, "", func(op.Event) error { return nil })
	if err != nil || settled.CompletedTurnClock == nil || *settled.CompletedTurnClock != current.TurnClock {
		t.Fatalf("original answer did not complete on the successor: %v", err)
	}
	if !join {
		owner = answer.MessageID
	}
	receipt, err = turns.Read(ctx, key, answer.MessageID, "")
	if err != nil || receipt.StreamID != owner || receipt.Result == nil || receipt.Result.Clock != current.TurnClock {
		t.Fatalf("answer did not resolve to the original stream: %v", err)
	}
	if join {
		lost, watchErr := chat.WatchTurn(ctx, tenant, actor, conv.String(), rivalID, "", func(op.Event) error {
			t.Error("the losing answer received a stream event")
			return nil
		})
		if !hasErrCode(watchErr, public.CodeClockConflict) || lost.CompletedTurnClock != nil {
			t.Fatalf("expected a worker conflict for the competing answer: %v", watchErr)
		}
		rejected, readErr := turns.Read(ctx, key, rivalID, "")
		if readErr != nil || rejected.StreamID != rivalID || len(rejected.Frames) != 0 || rejected.Result == nil ||
			rejected.Result.Code != public.CodeClockConflict || rejected.Result.Clock != 0 {
			t.Fatalf("expected an independent conflict receipt, not a joined stream: %v", readErr)
		}
	}
	if got := readHandoffAnswer(ctx, t, pools.App, key, answer.MessageID, note); !reflect.DeepEqual(got, committed) {
		t.Fatal("takeover replaced the committed answer or its snapshot")
	}
	page, err := chat.GetConversation(ctx, tenant, actor, op.ConversationRequest{ConversationID: conv.String()})
	if err != nil || page.State.TurnOpen || page.State.Outcome != op.OutcomeSuccess || len(page.PendingAsks) != 0 || successor.modelCalls.Load() != 1 {
		t.Fatalf("expected one successful inference, got %d: %v", successor.modelCalls.Load(), err)
	}
	raw, err := json.Marshal(page.Items)
	if err != nil || bytes.Contains(raw, []byte(note)) || join && bytes.Contains(raw, []byte(rivalNote)) {
		t.Fatal("customer history leaked the secret answer")
	}
	var visible int
	for _, item := range page.Items {
		if a, ok := item.Content.(op.AnsweredAsk); ok {
			visible++
			if a.MessageID != answer.MessageID || a.AskID != 1 || a.Response.Answers["text"].UserNote != nil {
				t.Fatal("unexpected answer identity or unredacted note")
			}
		}
	}
	if visible != 1 {
		t.Fatalf("expected one redacted answer in history, got %d", visible)
	}
	for _, frame := range receipt.Frames {
		if strings.Contains(frame.Payload, note) || join && strings.Contains(frame.Payload, rivalNote) {
			t.Fatal("turn stream leaked the secret answer")
		}
	}
	request := *successor.lastRequest.Load()
	verifyAnswerRequest(t, request, form, note)
	if join && bytes.Contains(request, []byte(rivalNote)) {
		t.Fatal("the losing answer reached the model")
	}
}

// Leave the form pending either on a closed turn or alongside an acknowledged
// input. The answer itself is always submitted to the operator and run by a worker.
func seedAskHandoff(
	ctx context.Context, t *testing.T, pool *db.Pool, turns *store.TurnStore, key store.TurnKey,
	actor, conv uuid.UUID, provider llm.ProviderID, form op.AskForm, join bool,
) string {
	t.Helper()
	opening := uuid.NewV7().String()
	st := store.New()
	var lease store.TurnLease
	if join {
		if _, err := turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: opening, Payload: `{"text":"start"}`}); err != nil {
			t.Fatal(err)
		}
		var ok bool
		var err error
		lease, ok, err = turns.Acquire(ctx, key)
		if err != nil || !ok {
			t.Fatalf("acquire opening lease: %v", err)
		}
		st = st.WithLease(lease.Token)
	}
	if seedErr := pool.WithinTenantTx(ctx, key.TenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		commits := statemachine.InputCommits(opening, "start", "", nil, &domain.LlmSettingsSnapshotPayload{
			ProviderID: provider, Protocol: llm.ProtocolResponses, Model: "local",
		})
		session, _, err := st.CreateSessionAndOpenTurn(txCtx, tx, store.CreateSessionParams{
			ID: key.SessionID, TenantID: key.TenantID, ActorID: &actor, ConversationID: &conv,
		}, commits)
		if err != nil {
			return err
		}
		if err = st.CreateAskLocked(txCtx, tx, session, uuid.NewV7().String(), &op.CreateAskCommand{Form: form}); err != nil || join {
			return err
		}
		_, err = st.AppendCommitGroup(txCtx, tx, store.AppendCommitGroupParams{
			TenantID: key.TenantID, SessionID: key.SessionID, Fence: session.Fence(), CloseTurn: true,
			Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}},
		})
		return err
	}); seedErr != nil {
		t.Fatal(seedErr)
	}
	if !join {
		return ""
	}
	ackOpeningControl(ctx, t, turns, lease, opening)
	if ok, err := turns.Relinquish(ctx, lease, true); err != nil || !ok {
		t.Fatalf("release opening lease: %v", err)
	}
	return opening
}

func readHandoffAnswer(ctx context.Context, t *testing.T, pool *db.Pool, key store.TurnKey, id, note string) []domain.CommitRecord {
	t.Helper()
	var records []domain.CommitRecord
	if err := pool.WithinTenantRead(ctx, key.TenantID, func(readCtx context.Context, r db.Reader) error {
		var readErr error
		records, readErr = store.New().ListCommitsRange(readCtx, r, store.ListCommitsRangeParams{
			TenantID: key.TenantID, SessionID: key.SessionID,
			Range: store.CommitRange{CommitTypes: []domain.CommitType{domain.CommitTypeSnapshotAskUser, domain.CommitTypeIndexEventSteer}},
		})
		return readErr
	}); err != nil {
		t.Fatal(err)
	}
	if len(records) != 4 {
		t.Fatalf("expected opening input, form and one answer pair, got %d records", len(records))
	}
	pair := records[2:]
	event, ok := pair[1].Payload.(domain.AskUserAnsweredPayload)
	if !ok || pair[0].CommitIndex != pair[1].CommitIndex || pair[0].SourceEventID != "ask_snapshot:"+id || pair[1].SourceEventID != id ||
		event.AskID != 1 || !bytes.Contains(event.Answer, []byte(note)) {
		t.Fatal("missing original answer or paired source")
	}
	return pair
}
