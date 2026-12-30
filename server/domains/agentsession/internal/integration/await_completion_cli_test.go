package integration_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/eventbus"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/sweep"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination/paginationtest"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

// managedWaitHost runs `memoh event await` through the module that an execution host assembles.
type managedWaitHost struct {
	env    dualTestEnv
	cache  *redis.Client
	queue  kerneljobs.Enqueuer
	wakeup agentsession.WakeupConfig
	module *agentsession.Module
	turns  *store.TurnStore
	relay  *eventbus.CompletionRelay
}

// managedWaitCase has one running execution in the caller session and an answered target session of the same user.
type managedWaitCase struct {
	*managedWaitHost
	t              *testing.T
	tenant, actor  uuid.UUID
	caller, target *completionFixture
	execution      op.ManagedAskCaller
	toolCtx        context.Context
	address        string
	old            int64
}

type managedWaitReceipt struct {
	Status         string         `json:"status"`
	EventID        string         `json:"event_id"`
	Payload        jsontext.Value `json:"payload"`
	PendingCount   int            `json:"pending_count"`
	TimeoutSeconds int64          `json:"timeout_seconds"`
}

type managedWaitResult struct {
	receipt managedWaitReceipt
	err     error
}

func newManagedWaitHost(t *testing.T) *managedWaitHost {
	t.Helper()
	return managedWaitHostWithEvents(t, app.RoleCombined, true, nil)
}

func managedWaitHostWithEvents(t *testing.T, role app.Role, enabled bool, accept *bool) *managedWaitHost {
	t.Helper()
	h := &managedWaitHost{env: openDualTestEnv(t), cache: redistest.Connect(t).NewClient(t), wakeup: agentsession.DefaultWakeupConfig()}
	h.wakeup.WakeupRiverSchema = awaitRiverSchema
	h.queue = newRiverQueue(t, h.env, h.wakeup)
	enqueuer, err := kerneljobs.NewEnqueuer(h.env.PrimaryPools.App, kerneljobs.WithSchema(awaitRiverSchema))
	if err != nil {
		t.Fatal(err)
	}
	deps := agentsession.Dependencies{
		Role: role, Pool: h.env.PrimaryPools.App, Redis: h.cache,
		CursorSealer: paginationtest.NewSealer(), WakeupConfig: h.wakeup, WakeupEnqueuer: enqueuer,
	}
	if role == app.RoleCombined && enabled {
		deps.AgentEventsPool = h.env.EventPool
		deps.AcceptNewDynamicWaits = accept
	}
	h.module = agentsession.New(agentsession.DefaultConfig(), deps)
	t.Cleanup(func() { _ = h.module.Close() })
	h.turns = store.NewTurnStore(h.cache)
	h.relay = eventbus.NewCompletionRelay(h.env.PrimaryPools.Worker, h.env.Store, eventbus.New(h.env.EventPool, nil, nil, eventbus.Config{}), eventbus.RelayConfig{})
	return h
}

func (h *managedWaitHost) newCase(t *testing.T) *managedWaitCase {
	t.Helper()
	c := &managedWaitCase{managedWaitHost: h, t: t, tenant: uuid.NewV7(), actor: uuid.NewV7()}
	execution, workspaceID := workspace.NewExecutionID(), workspace.NewWorkspaceID().String()
	settings := domain.LlmSettingsSnapshotPayload{
		ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolACP, Cwd: &domain.WorkspaceCwd{EnvironmentID: workspaceID, Path: "."},
	}
	c.caller, c.target = c.openSession(settings), c.openSession(settings)
	c.old = c.target.append(true, domain.CompletedSuccessPayload{})
	c.address = mustCompletionEventID(t, c.target.session.ID).String()
	c.execution = op.ManagedAskCaller{
		TenantID: c.tenant, ActorID: c.actor, SessionID: c.caller.session.ID.String(), WorkspaceID: workspaceID, ExecutionID: execution.String(),
	}
	tool := authctxtest.Machine(execution.UUID(), c.tenant, authctx.CredentialMachine, workspace.PermTool)
	tool.CredentialID = "tool:" + c.execution.ExecutionID
	c.toolCtx = authctx.WithContext(t.Context(), tool)
	return c
}

// openSession leaves the first turn open on an unanswered message.
func (c *managedWaitCase) openSession(settings domain.LlmSettingsSnapshotPayload) *completionFixture {
	c.t.Helper()
	conversation := uuid.NewV7()
	id, err := turncontrol.SessionID(c.tenant, c.actor, conversation.String())
	if err != nil {
		c.t.Fatal(err)
	}
	f := &completionFixture{t: c.t, worker: c.env.PrimaryPools.Worker, st: c.env.Store, session: domain.Session{TenantID: c.tenant, ID: id}}
	f.tx(func(ctx context.Context, tx db.Tx) error {
		_, createErr := f.st.CreateSession(ctx, tx, store.CreateSessionParams{ID: id, TenantID: c.tenant, ActorID: &c.actor, ConversationID: &conversation})
		return createErr
	})
	f.begin()
	f.append(false, settings, textMessage("hi"))
	return f
}

// runCaller gives the caller session an acknowledged message, as while its script runs, and returns the message.
func (c *managedWaitCase) runCaller() string {
	c.t.Helper()
	ctx, id, key := c.t.Context(), uuid.NewV7().String(), store.TurnKey{TenantID: c.tenant, SessionID: c.caller.session.ID}
	if _, err := c.turns.AdmitControl(ctx, key, "", store.TurnControl{MessageID: id, ExpectedTurnClock: 1, Payload: `{"text":"run a script"}`}); err != nil {
		c.t.Fatal(err)
	}
	lease, ok, err := c.turns.Acquire(ctx, key)
	if err != nil || !ok {
		c.t.Fatalf("acquire the caller session: %t, %v", ok, err)
	}
	view, err := c.turns.Inspect(ctx, key)
	if err != nil || len(view.Pending) != 1 {
		c.t.Fatalf("caller queue = %+v, %v", view, err)
	}
	if view, err = c.turns.AckAndInspect(ctx, lease, view.Pending[0], 1); err != nil || view.MessageID != id || len(view.Pending) != 0 {
		c.t.Fatalf("running caller = %+v, %v", view, err)
	}
	return id
}

func (c *managedWaitCase) publish() {
	c.t.Helper()
	if _, err := c.relay.RelaySession(c.t.Context(), c.tenant, c.target.session.ID); err != nil {
		c.t.Fatal(err)
	}
}

func (c *managedWaitCase) key() store.TurnKey {
	return store.TurnKey{TenantID: c.tenant, SessionID: c.target.session.ID}
}

// await runs the command on events, or on the target's completion when none are given.
func (c *managedWaitCase) await(ctx context.Context, seconds int64, events ...string) <-chan managedWaitResult {
	if len(events) == 0 {
		events = []string{c.address}
	}
	return c.runAwait(ctx, seconds, events)
}

func (c *managedWaitCase) runAwait(ctx context.Context, seconds int64, events []string) <-chan managedWaitResult {
	c.t.Helper()
	commands, ok := c.module.ManagedAsks().(op.ManagedCommands)
	if !ok {
		c.t.Fatal("the module exposes no managed commands")
	}
	done := make(chan managedWaitResult, 1)
	go func() {
		var res managedWaitResult
		var raw []byte
		raw, res.err = commands.ManagedCommand(ctx, c.execution, op.ManagedRequest{Path: "event await", Events: events, Timeout: &seconds})
		if res.err == nil {
			res.err = json.Unmarshal(raw, &res.receipt)
		}
		done <- res
	}()
	return done
}

func (c *managedWaitCase) requireStatus(done <-chan managedWaitResult, status string) managedWaitReceipt {
	c.t.Helper()
	select {
	case res := <-done:
		if res.err != nil || res.receipt.Status != status {
			c.t.Fatalf("event await = (%+v, %v), want %s", res.receipt, res.err, status)
		}
		if n := c.listeners(); n != 0 {
			c.t.Fatalf("event await left %d listeners", n)
		}
		return res.receipt
	case <-time.After(10 * time.Second):
		c.t.Fatalf("event await did not return %s", status)
		return managedWaitReceipt{}
	}
}

func (c *managedWaitCase) requireCompletion(done <-chan managedWaitResult, commit int64) {
	c.t.Helper()
	receipt := c.requireStatus(done, "event")
	if receipt.EventID != c.address {
		c.t.Fatalf("event await returned %s, want %s", receipt.EventID, c.address)
	}
	requireCompletionResult(c.t, receipt.Payload, commit)
}

func (c *managedWaitCase) requireWaiting(done <-chan managedWaitResult, d time.Duration) {
	c.t.Helper()
	select {
	case res := <-done:
		c.t.Fatalf("event await returned early: %+v, %v", res.receipt, res.err)
	case <-time.After(d):
	}
}

// deferAnswer leaves the target's turn open on a new answer, which only the closing transaction can publish.
func (c *managedWaitCase) deferAnswer() int64 {
	c.t.Helper()
	c.publish()
	c.target.begin()
	c.target.append(false, textMessage("again"))
	answer := c.target.append(false, domain.CompletedSuccessPayload{})
	c.publish()
	return answer
}

// addTarget makes a new unanswered session the target and returns the completion address of the previous one.
func (c *managedWaitCase) addTarget() string {
	c.t.Helper()
	previous := c.address
	c.target = c.openSession(domain.LlmSettingsSnapshotPayload{ProviderID: llm.NewProviderID(), Protocol: llm.ProtocolResponses, Model: "gpt-test"})
	c.address = mustCompletionEventID(c.t, c.target.session.ID).String()
	return previous
}

func (c *managedWaitCase) answer() int64 {
	c.t.Helper()
	commit := c.target.append(true, domain.CompletedSuccessPayload{})
	c.publish()
	return commit
}

// queueMessage admits a message for the target without waking a worker.
func (c *managedWaitCase) queueMessage() string {
	c.t.Helper()
	id := uuid.NewV7().String()
	if _, err := c.turns.AdmitControl(c.t.Context(), c.key(), "", store.TurnControl{MessageID: id, ExpectedTurnClock: 1, Payload: `{"text":"new question"}`}); err != nil {
		c.t.Fatal(err)
	}
	return id
}

func (c *managedWaitCase) lockSession() func() {
	c.t.Helper()
	return c.lockRow(c.env.PrimaryDB, `SELECT 1 FROM public.agent_sessions WHERE id = $1 FOR UPDATE`, c.target.session.ID.UUID())
}

func (c *managedWaitCase) lockEvent() func() {
	c.t.Helper()
	return c.lockRow(c.env.EventsDB, `SELECT 1 FROM public.pending_events WHERE event_id = $1 FOR UPDATE`, c.address)
}

// lockRow holds the row that query locks until the returned function runs. It uses its own connection,
// because parallel cases that hold pooled ones can leave none for the work they wait for.
func (c *managedWaitCase) lockRow(database *dbtest.TestDatabase, query string, id any) func() {
	c.t.Helper()
	conn, err := pgx.Connect(c.t.Context(), database.Superuser)
	if err != nil {
		c.t.Fatal(err)
	}
	unlock := func() { _ = conn.Close(context.WithoutCancel(c.t.Context())) }
	var one int
	if _, err = conn.Exec(c.t.Context(), "BEGIN"); err == nil {
		err = conn.QueryRow(c.t.Context(), query, id).Scan(&one)
	}
	if err != nil {
		unlock()
		c.t.Fatalf("lock the row: %v", err)
	}
	return unlock
}

// requireDisconnect cancels a waiting command and checks that it returns that error within limit.
func (c *managedWaitCase) requireDisconnect(after, limit time.Duration) {
	c.t.Helper()
	ctx, cancel := context.WithCancel(c.toolCtx)
	defer cancel()
	done := c.await(ctx, 60)
	c.requireWaiting(done, after)
	cancel()
	requireCanceled(c.t, done, limit)
}

func requireCanceled(t *testing.T, done <-chan managedWaitResult, limit time.Duration) {
	t.Helper()
	select {
	case res := <-done:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("disconnected await = (%+v, %v)", res.receipt, res.err)
		}
	case <-time.After(limit):
		t.Fatalf("event await kept running for %v after its caller left", limit)
	}
}

// listeners counts the registrations of the caller session on the target's completion.
func (c *managedWaitCase) listeners() int {
	c.t.Helper()
	var n int
	if err := withRawTenantTx(c.t.Context(), c.env.EventPool, c.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(c.t.Context(), `SELECT count(*) FROM public.pending_events, jsonb_object_keys(listeners) AS k
			WHERE event_id = $1 AND k LIKE $2 || ':%'`, c.address, c.caller.session.ID.UUID().String()).Scan(&n)
	}); err != nil {
		c.t.Fatal(err)
	}
	return n
}

func subagentControl(t *testing.T, source string, kind domain.SubagentNotificationKind) store.TurnControl {
	t.Helper()
	ctrl, err := turncontrol.NewSubagentNotificationControl(source, string(kind))
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := turncontrol.EncodeSystemControl(ctrl)
	if err != nil {
		t.Fatal(err)
	}
	return control
}

func TestManagedEventAwaitCoversQueuedWork(t *testing.T) {
	t.Parallel()
	host := newManagedWaitHost(t)
	message, child := uuid.NewV7().String(), public.NewSessionID()
	for _, tc := range []struct {
		name    string
		control store.TurnControl
		source  string
		payload domain.CommitPayload // nil for work that never opens a turn
	}{
		{
			name: "message", source: message, payload: textMessage("new question"),
			control: store.TurnControl{MessageID: message, ExpectedTurnClock: 1, Payload: `{"text":"new question"}`},
		},
		{
			name: "subagent completed", source: "child-done", payload: domain.SubagentCompletedPayload{SubagentID: child, Outcome: domain.CompletionOutcomeSuccess},
			control: subagentControl(t, "child-done", domain.SubagentNotificationKindCompleted),
		},
		{
			name: "subagent ask", source: "child-ask",
			payload: domain.SubagentAskPayload{SubagentID: child, AskID: 1, Questions: jsontext.Value(`{"questions":[{"id":"q","question":"Which?"}]}`)},
			control: subagentControl(t, "child-ask", domain.SubagentNotificationKindAsk),
		},
		{name: "subagent created", control: subagentControl(t, "child-new", domain.SubagentNotificationKindCreated)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := host.newCase(t)
			c.publish()
			admit := func() (bool, error) { return c.turns.AdmitControl(t.Context(), c.key(), "", tc.control) }
			if tc.control.Scope == store.ScopeSystem {
				admit = func() (bool, error) { return c.turns.AdmitSystemControl(t.Context(), c.key(), tc.control) }
			}
			if _, err := admit(); err != nil {
				t.Fatal(err)
			}
			done := c.await(c.toolCtx, 60)
			if tc.payload == nil {
				c.requireCompletion(done, c.old)
				return
			}
			// The queue is read only at registration. Outlast one poll to show that later reads skip the old completion too.
			c.requireWaiting(done, 2500*time.Millisecond)
			if n := c.listeners(); n != 1 {
				t.Fatalf("parked wait has %d listeners", n)
			}
			c.target.begin()
			c.target.write(c.target.st, store.AppendCommitGroupParams{Commits: []store.CommitInput{{SourceEventID: tc.source, Payload: tc.payload}}})
			answer := c.target.append(true, domain.CompletedSuccessPayload{})
			c.publish()
			c.requireCompletion(done, answer)

			// The control is still queued, but history has it now. A new wait takes the current completion.
			c.requireCompletion(c.await(c.toolCtx, 60), answer)
		})
	}
}

func (c *managedWaitCase) waitForRegistration() {
	c.t.Helper()
	if !pollUntil(5*time.Second, 10*time.Millisecond, func() bool { return c.listeners() == 1 }) {
		c.t.Fatal("event await registered no listener")
	}
}

func (c *managedWaitCase) sweepListeners(cutoff time.Time) eventbus.DeliverySweepReport {
	c.t.Helper()
	worker := eventbus.NewDeliveryWorker(c.env.EventPool, nil, turncontrol.NewSystemDeliverer(c.turns, ignoreWakeup),
		eventbus.NewPrimaryWaitChecker(c.env.PrimaryPools.Worker, c.env.Store), eventbus.DeliveryWorkerConfig{})
	rep, err := worker.SweepListeners(c.t.Context(), &sweep.Cursor[store.EventListenerCursor]{Cutoff: cutoff})
	if err != nil {
		c.t.Fatal(err)
	}
	return rep
}

// Advance only the sweeper's clock to simulate a client that lost its lease.
func (c *managedWaitCase) sweepExpiredRegistration() {
	c.t.Helper()
	if rep := c.sweepListeners(time.Now().Add(time.Hour)); rep.PendingOrphansCleaned != 1 || c.listeners() != 0 {
		c.t.Fatalf("sweep = %+v and left %d listeners, want the expired listener removed", rep, c.listeners())
	}
}

// The command must remember its cutoff even if it outlives its registration.
func TestManagedEventAwaitSurvivesListenerSweep(t *testing.T) {
	t.Parallel()
	c := newManagedWaitHost(t).newCase(t)
	c.publish()
	message := c.queueMessage()
	done := c.await(c.toolCtx, 60)
	c.waitForRegistration()
	if rep := c.sweepListeners(time.Time{}); rep.PendingOrphansCleaned != 0 || c.listeners() != 1 {
		t.Fatalf("swept an active pending CLI wait: %+v", rep)
	}
	c.sweepExpiredRegistration()
	c.requireWaiting(done, 2500*time.Millisecond)

	c.target.begin()
	c.target.write(c.target.st, store.AppendCommitGroupParams{Commits: []store.CommitInput{{SourceEventID: message, Payload: textMessage("new question")}}})
	answer := c.target.append(true, domain.CompletedSuccessPayload{})
	c.publish()
	c.requireCompletion(done, answer)
}

// One target that cannot be read yet must not hide another that has already completed.
func TestManagedEventAwaitReturnsReadyTargetDespiteLag(t *testing.T) {
	t.Parallel()
	host := newManagedWaitHost(t)
	for _, lag := range []struct {
		name  string
		start func(*managedWaitCase)
	}{
		{name: "open turn", start: func(c *managedWaitCase) { c.deferAnswer() }},
		{name: "relay behind", start: func(*managedWaitCase) {}},
	} {
		for _, readyFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/ready first=%t", lag.name, readyFirst), func(t *testing.T) {
				t.Parallel()
				c := host.newCase(t)
				lag.start(c)
				lagging := c.addTarget()
				answer := c.answer()
				events := []string{c.address, lagging}
				if !readyFirst {
					events = []string{lagging, c.address}
				}
				c.requireCompletion(c.await(c.toolCtx, 1, events...), answer)
			})
		}
	}
}

// Reading around a lagging target must still exclude a completion that is older than queued input.
func TestManagedEventAwaitExcludesOldCompletionDespiteLag(t *testing.T) {
	t.Parallel()
	c := newManagedWaitHost(t).newCase(t)
	c.deferAnswer()
	lagging := c.addTarget()
	c.answer()
	c.queueMessage()
	c.requireStatus(c.await(c.toolCtx, 1, c.address, lagging), "timeout")
}

// Publishing an owed completion waits for that session's row, which must not hide a target that is
// ready or becomes ready before the deadline.
func TestManagedEventAwaitReturnsReadyTargetBesideLockedOne(t *testing.T) {
	t.Parallel()
	host := newManagedWaitHost(t)
	for _, early := range []bool{true, false} {
		for _, readyFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("ready at start=%t/ready first=%t", early, readyFirst), func(t *testing.T) {
				t.Parallel()
				c := host.newCase(t)
				c.deferAnswer()
				defer c.lockSession()()
				locked := c.addTarget()
				events := []string{c.address, locked}
				if !readyFirst {
					events = []string{locked, c.address}
				}
				if early {
					// The long timeout leaves the deadline out of it: the row lock may not be waited for at all.
					answer := c.answer()
					c.requireCompletion(c.await(c.toolCtx, 60, events...), answer)
					return
				}
				done := c.await(c.toolCtx, 2, events...)
				c.requireWaiting(done, 700*time.Millisecond)
				c.requireCompletion(done, c.answer())
			})
		}
	}
}

// A lagging wait backs off for longer and longer. A completion that arrives while it sleeps for the
// last time must still be returned at the deadline.
func TestManagedEventAwaitLooksAgainAtDeadline(t *testing.T) {
	t.Parallel()
	c := newManagedWaitHost(t).newCase(t)
	answer := c.deferAnswer()
	done := c.await(c.toolCtx, 3)
	// The delays add up to about 1.6 s here, and the next one ends after the deadline.
	c.requireWaiting(done, 2200*time.Millisecond)
	c.target.stop(c.target.st)
	c.publish()
	c.requireCompletion(done, answer)
}

// Another transaction can hold any row that the command needs. Neither the command's deadline nor its
// caller's cancellation may wait for that lock, not even to remove a listener.
func TestManagedEventAwaitStopsWhileRowIsLocked(t *testing.T) {
	t.Parallel()
	host := newManagedWaitHost(t)
	for _, row := range []struct {
		name string
		lock func(*managedWaitCase) func()
	}{
		{name: "session", lock: func(c *managedWaitCase) func() { c.deferAnswer(); return c.lockSession() }},
		{name: "event", lock: func(c *managedWaitCase) func() { c.publish(); return c.lockEvent() }},
	} {
		t.Run(row.name+"/deadline", func(t *testing.T) {
			t.Parallel()
			c := host.newCase(t)
			defer row.lock(c)()
			start := time.Now()
			done := c.await(c.toolCtx, 1)
			if row.name == "event" {
				c.requireUnknownProjection(done)
			} else {
				c.requireStatus(done, "timeout")
			}
			if elapsed := time.Since(start); elapsed < time.Second || elapsed > 1900*time.Millisecond {
				t.Fatalf("a one-second wait returned after %v", elapsed)
			}
		})
		t.Run(row.name+"/disconnected", func(t *testing.T) {
			t.Parallel()
			c := host.newCase(t)
			defer row.lock(c)()
			c.requireDisconnect(300*time.Millisecond, time.Second)
		})
	}
	t.Run("event/disconnected after registration", func(t *testing.T) {
		t.Parallel()
		c := host.newCase(t)
		c.publish()
		c.queueMessage()
		ctx, cancel := context.WithCancel(c.toolCtx)
		defer cancel()
		done := c.await(ctx, 60)
		c.waitForRegistration()
		defer c.lockEvent()()
		cancel()
		requireCanceled(t, done, 2*time.Second)
	})
}

// The target answered, but its result is not in the events database yet. The command waits for it
// like any other pending event and never reports the lag as a failure.
func TestManagedEventAwaitOutlastsProjectionLag(t *testing.T) {
	t.Parallel()
	host := newManagedWaitHost(t)
	t.Run("turn closes", func(t *testing.T) {
		t.Parallel()
		c := host.newCase(t)
		answer := c.deferAnswer()
		done := c.await(c.toolCtx, 60)
		c.requireWaiting(done, 400*time.Millisecond)
		c.target.stop(c.target.st)
		c.publish()
		c.requireCompletion(done, answer)
	})
	t.Run("relay catches up", func(t *testing.T) {
		t.Parallel()
		c := host.newCase(t)
		done := c.await(c.toolCtx, 60)
		c.requireWaiting(done, 400*time.Millisecond)
		c.publish()
		c.requireCompletion(done, c.old)
	})
	t.Run("deadline", func(t *testing.T) {
		t.Parallel()
		c := host.newCase(t)
		c.deferAnswer()
		if got := c.requireStatus(c.await(c.toolCtx, 1), "timeout"); got.TimeoutSeconds != 1 {
			t.Fatalf("timeout receipt = %+v", got)
		}
	})
	t.Run("steer", func(t *testing.T) {
		t.Parallel()
		c := host.newCase(t)
		c.deferAnswer()
		done := c.await(c.toolCtx, 60)
		c.requireWaiting(done, 200*time.Millisecond)
		if _, err := c.turns.AdmitControl(t.Context(), store.TurnKey{TenantID: c.tenant, SessionID: c.caller.session.ID}, "", store.TurnControl{
			MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"text":"stop waiting"}`,
		}); err != nil {
			t.Fatal(err)
		}
		if got := c.requireStatus(done, "steer"); got.PendingCount != 1 {
			t.Fatalf("steer receipt = %+v", got)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		c := host.newCase(t)
		c.deferAnswer()
		running := c.runCaller()
		done := c.await(c.toolCtx, 60)
		c.requireWaiting(done, 200*time.Millisecond)
		key := store.TurnKey{TenantID: c.tenant, SessionID: c.caller.session.ID}
		if err := c.turns.Cancel(t.Context(), key, running, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled}); err != nil {
			t.Fatal(err)
		}
		c.requireStatus(done, "cancelled")
	})
	t.Run("disconnected", func(t *testing.T) {
		t.Parallel()
		c := host.newCase(t)
		c.deferAnswer()
		c.requireDisconnect(200*time.Millisecond, 5*time.Second)
	})
}

func (c *managedWaitCase) closeWhileEventsDisabled() int64 {
	c.t.Helper()
	c.publish()
	c.target.begin()
	disabled := c.target.st.WithCompletionIntentsEnabled(false)
	c.target.write(disabled, store.AppendCommitGroupParams{Commits: []store.CommitInput{{Payload: textMessage("again")}}})
	answer := c.target.write(disabled, store.AppendCommitGroupParams{CloseTurn: true, Commits: []store.CommitInput{{Payload: domain.CompletedSuccessPayload{}}}})
	if got := c.target.baseline(); got.TurnOpen || !got.CompletionResetPending {
		c.t.Fatalf("disabled answer = %+v, want a closed turn owing its completion", got)
	}
	return answer
}

// The answer was written while the events database was disabled, so nobody published it. The command
// publishes it from the execution host and queues the relay job that a worker then runs.
func TestManagedEventAwaitPublishesCompletionOwedByDisabledEvents(t *testing.T) {
	t.Parallel()
	host := newManagedWaitHost(t)
	c := host.newCase(t)
	answer := c.closeWhileEventsDisabled()

	done := c.await(c.toolCtx, 60)
	// Check the job before any worker runs, because a starting worker also sweeps unpublished completions.
	waitForCondition(t, 10*time.Second, "completion relay job", func() (bool, error) {
		var queued bool
		err := host.env.PrimaryPools.App.RawPool().QueryRow(t.Context(),
			`SELECT EXISTS (SELECT 1 FROM `+awaitRiverSchema+`.river_job WHERE kind = $1)`, domain.CompletionRelayJobKind).Scan(&queued)
		return queued, err
	})

	worker := agentsession.New(agentsession.DefaultConfig(), agentsession.Dependencies{
		Worker: true, Pool: host.env.PrimaryPools.Worker, AgentEventsPool: host.env.EventPool, Redis: host.cache,
		WakeupConfig: host.wakeup, WakeupEnqueuer: host.queue,
	})
	cfg := kerneljobs.DefaultWorkerConfig()
	cfg.FetchPollInterval, cfg.FetchCooldown = 50*time.Millisecond, 25*time.Millisecond
	drain, err := worker.StartWakeupWorker(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		drain.Start(ctx)
		_ = drain.Wait(ctx)
		_ = worker.CloseContext(ctx)
	})
	c.requireCompletion(done, answer)
	if got := c.target.baseline(); got.CompletionSeq != 3 || got.CompletionResetPending {
		t.Fatalf("target = %+v, want one published reset and completion", got)
	}
}

// A missing projection is not proof of a timeout. An event may already
// have occurred before the command's deadline.
func (c *managedWaitCase) requireUnknownProjection(done <-chan managedWaitResult) {
	c.t.Helper()
	select {
	case result := <-done:
		_ = apperrtest.RequireError(c.t, result.err, apperr.KindDependency, public.CodeStoreFailed)
		if !errors.Is(result.err, store.ErrProjectionBehind) || result.receipt.Status != "" {
			c.t.Fatalf("unconfirmed completion = %+v, %v; want projection error", result.receipt, result.err)
		}
		if n := c.listeners(); n != 0 {
			c.t.Fatalf("unconfirmed registration leaked %d listeners", n)
		}
	case <-time.After(5 * time.Second):
		c.t.Fatal("projection check did not end")
	}
}

func TestManagedEventAwaitUnrelayedAtDeadline(t *testing.T) {
	t.Parallel()
	c := newManagedWaitHost(t).newCase(t)
	c.requireUnknownProjection(c.await(c.toolCtx, 1))
}

func TestManagedEventAwaitSkipsPredecessorOnTakeover(t *testing.T) {
	t.Parallel()
	c := newManagedWaitHost(t).newCase(t)
	c.publish()
	c.target.begin()
	c.target.append(false, textMessage("X"))
	c.publish()
	scheduleID := uuid.NewV7()
	delivery := turncontrol.NewSystemDeliverer(c.turns, ignoreWakeup)
	if err := delivery.DeliverScheduleDelivery(t.Context(), c.key(), turncontrol.ScheduleDeliveryControl{ScheduleID: scheduleID, FireSeq: 1}); err != nil {
		t.Fatal(err)
	}
	done := c.await(c.toolCtx, 30)
	c.requireWaiting(done, 350*time.Millisecond)
	if n := c.listeners(); n != 0 {
		t.Fatalf("bound %d listeners before the preceding turn could close", n)
	}
	// The next owner closes X while the schedule is still pending.
	c.target.append(false, domain.CompletedSuccessPayload{})
	c.target.stop(c.target.st)
	c.publish()
	if !pollUntil(5*time.Second, 10*time.Millisecond, func() bool { return c.listeners() == 1 }) {
		t.Fatal("listener did not register after the previous turn closed")
	}
	c.requireWaiting(done, 200*time.Millisecond)
	c.target.begin()
	schedule := store.ScheduleDelivery{ID: scheduleID, Sequence: 1}
	c.target.write(c.target.st, store.AppendCommitGroupParams{Commits: []store.CommitInput{{SourceEventID: schedule.SourceID(), Payload: domain.SchedulePayload{ScheduleID: scheduleID.String(), Message: "Y"}}}})
	c.requireCompletion(done, c.answer())
}

func TestManagedEventAwaitRechecksRegisteredProjection(t *testing.T) {
	t.Parallel()
	for _, swept := range []bool{false, true} {
		t.Run(fmt.Sprintf("swept=%t", swept), func(t *testing.T) {
			t.Parallel()
			c := newManagedWaitHost(t).newCase(t)
			c.publish()
			message := c.queueMessage()
			done := c.await(c.toolCtx, 1)
			c.waitForRegistration()
			if swept {
				c.sweepExpiredRegistration()
			}

			// The new question and answer are durable, but the relay has not advanced.
			before := c.target.baseline().CompletionSeq
			c.target.begin()
			c.target.write(c.target.st, store.AppendCommitGroupParams{Commits: []store.CommitInput{{SourceEventID: message, Payload: textMessage("new question")}}})
			c.target.append(true, domain.CompletedSuccessPayload{})
			if after := c.target.baseline(); after.TurnOpen || after.CompletionSeq <= before {
				t.Fatalf("expected a closed answer beyond sequence %d, got %+v", before, after)
			}
			c.requireUnknownProjection(done)
		})
	}
}

func TestManagedEventAwaitNoNewResultAtDeadline(t *testing.T) {
	t.Parallel()
	for _, open := range []bool{false, true} {
		t.Run(fmt.Sprintf("open=%t", open), func(t *testing.T) {
			t.Parallel()
			c := newManagedWaitHost(t).newCase(t)
			c.publish()
			c.queueMessage()
			done := c.await(c.toolCtx, 1)
			c.waitForRegistration()
			c.sweepExpiredRegistration()
			if open {
				c.deferAnswer()
			}
			// Neither the excluded answer nor an unclosed answer can satisfy the wait.
			c.requireStatus(done, "timeout")
		})
	}
}

func TestManagedEventAwaitBoundResultSurvivesLaterLag(t *testing.T) {
	t.Parallel()
	c := newManagedWaitHost(t).newCase(t)
	c.publish()
	c.queueMessage()
	done := c.await(c.toolCtx, 1)
	c.waitForRegistration()
	c.target.begin()
	c.target.append(false, textMessage("new question"))
	answer := c.answer()
	// A reset freezes the listener's answer. The following completion is still unrelayed.
	c.target.begin()
	c.target.append(false, textMessage("once more"))
	c.publish()
	if rep := c.sweepListeners(time.Time{}); rep.OccurredCleaned != 0 || rep.OccurredDelivered != 0 || c.listeners() != 1 {
		t.Fatalf("sweep changed a live CLI wait with a frozen result: %+v", rep)
	}
	c.target.append(true, domain.CompletedSuccessPayload{})
	c.requireCompletion(done, answer)
}

func TestManagedEventAwaitLockedEventBesideReadyTarget(t *testing.T) {
	t.Parallel()
	host := newManagedWaitHost(t)
	for _, phase := range []string{"registration", "poll", "deadline"} {
		for _, readyFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/ready first=%t", phase, readyFirst), func(t *testing.T) {
				t.Parallel()
				c := host.newCase(t)
				c.publish()
				c.queueMessage()
				locked := *c
				c.addTarget()
				events := []string{locked.address, c.address}
				if readyFirst {
					events[0], events[1] = events[1], events[0]
				}
				var done <-chan managedWaitResult
				if phase != "registration" {
					seconds := int64(60)
					if phase == "deadline" {
						seconds = 1
					}
					done = c.await(c.toolCtx, seconds, events...)
					c.waitForRegistration()
				}
				defer locked.lockEvent()()
				answer := c.answer()
				if phase == "registration" {
					done = c.await(c.toolCtx, 1, events...)
				}
				c.requireCompletion(done, answer)
			})
		}
	}
}

func TestManagedEventAwaitInterruptedWhileLocked(t *testing.T) {
	t.Parallel()
	host := newManagedWaitHost(t)
	for _, row := range []string{"session", "event"} {
		for _, status := range []string{"steer", "cancelled"} {
			t.Run(row+"/"+status, func(t *testing.T) {
				c := host.newCase(t)
				pool, query := c.env.PrimaryPools.App, "LockSessionForWrite"
				if row == "session" {
					c.closeWhileEventsDisabled()
					defer c.lockSession()()
				} else {
					c.publish()
					c.queueMessage()
					defer c.lockEvent()()
					pool, query = c.env.EventPool, "EnsurePendingEvents"
				}
				running := c.runCaller()
				done := c.await(c.toolCtx, 60)
				waitForPGQueryRowLock(t, pool, query)
				key := store.TurnKey{TenantID: c.tenant, SessionID: c.caller.session.ID}
				start := time.Now()
				var err error
				if status == "cancelled" {
					err = c.turns.Cancel(t.Context(), key, running, domain.CompletedFailurePayload{Kind: domain.FailureKindCancelled})
				} else {
					_, err = c.turns.AdmitControl(t.Context(), key, running, store.TurnControl{
						MessageID: uuid.NewV7().String(), ExpectedTurnClock: 1, Payload: `{"text":"stop waiting"}`,
					})
				}
				if err != nil {
					t.Fatal(err)
				}
				c.requireStatus(done, status)
				if elapsed := time.Since(start); elapsed > 2*time.Second {
					t.Fatalf("wait took %v to observe %s while the target was locked", elapsed, status)
				}
			})
		}
	}
}

func TestManagedEventAwaitRejectsForeignSessions(t *testing.T) {
	t.Parallel()
	host := newManagedWaitHost(t)
	for _, scope := range []string{"actor", "tenant"} {
		t.Run(scope, func(t *testing.T) {
			t.Parallel()
			c := host.newCase(t)
			other := &managedWaitCase{managedWaitHost: host, t: t, tenant: c.tenant, actor: uuid.NewV7()}
			if scope == "tenant" {
				other.tenant, other.actor = uuid.NewV7(), c.actor
			}
			other.addTarget()
			other.answer()
			c.address = other.address
			result := <-c.await(c.toolCtx, 1)
			_ = apperrtest.RequireError(t, result.err, apperr.KindPermissionDenied, authctx.CodeForbidden)
			if c.listeners() != 0 {
				t.Fatal("unauthorized wait registered a listener")
			}
		})
	}
}

func TestManagedEventAwaitAdmission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		role    app.Role
		enabled bool
		accept  *bool
	}{
		{"draining", app.RoleCombined, true, new(false)},
		{"disabled", app.RoleCombined, false, nil},
		{"connector", app.RoleClientConnector, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := managedWaitHostWithEvents(t, tc.role, tc.enabled, tc.accept).newCase(t)
			c.publish()
			result := <-c.await(c.toolCtx, 1)
			_ = apperrtest.RequireError(t, result.err, apperr.KindPrecondition, public.CodeInvalidInput)
			if c.listeners() != 0 {
				t.Fatal("disabled wait registered a listener")
			}
			c.requireStatus(c.runAwait(c.toolCtx, 1, nil), "timeout")
		})
	}
}

// A later open answer cannot erase the committed sequence of an earlier
// closed answer still in transit to an already registered listener.
func TestManagedEventAwaitUnrelayedBeforeDeferredAnswer(t *testing.T) {
	t.Parallel()
	c := newManagedWaitHost(t).newCase(t)
	c.publish()
	id := c.queueMessage()
	done := c.await(c.toolCtx, 2)
	c.waitForRegistration()
	c.target.begin()
	c.target.write(c.target.st, store.AppendCommitGroupParams{Commits: []store.CommitInput{{SourceEventID: id, Payload: textMessage("Y")}}})
	c.target.append(true, domain.CompletedSuccessPayload{})
	closed := c.target.baseline()
	c.target.begin()
	c.target.append(false, textMessage("Z"))
	c.target.append(false, domain.CompletedSuccessPayload{})
	later := c.target.baseline()
	if !later.TurnOpen || !later.CompletionResetPending || closed.CompletionSeq <= 1 || later.CompletionSeq <= closed.CompletionSeq {
		t.Fatalf("expected a deferred answer after a new completion: %+v, %+v", closed, later)
	}
	c.requireUnknownProjection(done)
}

// Hold the first row in reconciliation order throughout the wait. The
// other target needs a primary write before the relay can publish it.
func TestManagedEventAwaitReconcilesPastLockedTarget(t *testing.T) {
	t.Parallel()
	c := newManagedWaitHost(t).newCase(t)
	first := *c
	firstAnswer := first.closeWhileEventsDisabled()
	c.addTarget()
	c.answer()
	answer := c.closeWhileEventsDisabled()
	locked, ready := &first, c
	if first.address > c.address {
		locked, ready, answer = c, &first, firstAnswer
	}
	unlock := locked.lockSession()
	defer unlock()
	done := ready.await(ready.toolCtx, 10, locked.address, ready.address)
	waitForCondition(t, 5*time.Second, "second session reconciled while the first is locked", func() (bool, error) {
		return !ready.target.baseline().CompletionResetPending, nil
	})
	ready.publish()
	ready.requireCompletion(done, answer)
}

func TestManagedAwaitListenerSkipsImmediateDelivery(t *testing.T) {
	t.Parallel()
	c := newManagedWaitHost(t).newCase(t)
	callerKey := store.TurnKey{TenantID: c.tenant, SessionID: c.caller.session.ID}
	wakeCalls := 0
	delivery := turncontrol.NewSystemDeliverer(c.turns, func(context.Context, domain.WakeupRequest) error {
		wakeCalls++
		return nil
	})
	bus := eventbus.New(c.env.EventPool, nil, delivery, eventbus.Config{ImmediateDeliveryMaxListeners: 1})
	st := store.NewEventStore()
	now := time.Now().UTC().Truncate(time.Microsecond)
	deadline := now.Add(time.Minute)

	t.Run("one-shot occur binds without notifying", func(t *testing.T) {
		const eventID = "terminal:cli-only:exited"
		cliWait := domain.EventWaitKey{TenantID: c.tenant, SessionID: c.caller.session.ID, InstanceID: domain.NewManagedAwaitInstanceID()}
		if _, err := bus.RegisterAndRead(t.Context(), eventbus.RegisterAndReadRequest{
			Wait: cliWait, EventIDs: []string{eventID}, TimeoutAt: deadline,
		}); err != nil {
			t.Fatal(err)
		}
		res, err := bus.Occur(t.Context(), eventbus.OccurRequest{
			TenantID: c.tenant, EventID: eventID, Payload: jsontext.Value(`{"ok":true}`),
		})
		if err != nil || res.NotifiedListeners != 0 || res.DeliveredCount != 0 || res.DeferredCount != 0 || wakeCalls != 0 {
			t.Fatalf("CLI listener polluted immediate delivery: %+v, wakeCalls=%d, err=%v", res, wakeCalls, err)
		}
		if snap, inspErr := c.turns.Inspect(t.Context(), callerKey); inspErr != nil || len(snap.Pending) != 0 {
			t.Fatalf("caller queue must remain empty: %+v, %v", snap, inspErr)
		}
		ev, found, resErr := bus.ResolveWaitEvent(t.Context(), eventbus.ResolveWaitEventRequest{Wait: cliWait, EventID: eventID})
		if resErr != nil || !found || !ev.Occurred() {
			t.Fatalf("CLI listener was not bound: %+v, found=%t, err=%v", ev, found, resErr)
		}

		// Verify store-level ImmediateCandidates also excludes the CLI wait.
		const storeEventID = "terminal:cli-store:exited"
		storeWait := domain.EventWaitKey{TenantID: c.tenant, SessionID: c.caller.session.ID, InstanceID: domain.NewManagedAwaitInstanceID()}
		if _, err = bus.RegisterAndRead(t.Context(), eventbus.RegisterAndReadRequest{
			Wait: storeWait, EventIDs: []string{storeEventID}, TimeoutAt: deadline,
		}); err != nil {
			t.Fatal(err)
		}
		var storeRes store.OccurEventResult
		if err = c.env.EventPool.WithinTenantTx(t.Context(), c.tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			var occErr error
			storeRes, occErr = st.Occur(txCtx, tx, store.OccurEventParams{
				TenantID: c.tenant, EventID: storeEventID, Payload: jsontext.Value(`{"ok":true}`), ImmediateCandidateLimit: 1,
			})
			return occErr
		}); err != nil || storeRes.NotifiedCount != 0 || len(storeRes.ImmediateCandidates) != 0 {
			t.Fatalf("store Occur must exclude CLI wait from candidates: %+v, %v", storeRes, err)
		}
	})

	t.Run("completion occur freezes payload without notifying", func(t *testing.T) {
		c.addTarget()
		cliWait := domain.EventWaitKey{TenantID: c.tenant, SessionID: c.caller.session.ID, InstanceID: domain.NewManagedAwaitInstanceID()}
		if _, err := bus.RegisterAndRead(t.Context(), eventbus.RegisterAndReadRequest{
			Wait: cliWait, EventIDs: []string{c.address}, TimeoutAt: deadline,
		}); err != nil {
			t.Fatal(err)
		}
		var storeRes store.OccurCompletionResult
		if err := c.env.EventPool.WithinTenantTx(t.Context(), c.tenant, nil, func(txCtx context.Context, tx db.Tx) error {
			var occErr error
			storeRes, occErr = st.OccurCompletion(txCtx, tx, store.OccurCompletionParams{
				TenantID: c.tenant, SessionID: c.target.session.ID, Seq: 1,
				SourceEventID: "src-cli", Payload: jsontext.Value(`{"outcome":"success"}`), ImmediateCandidateLimit: 1,
			})
			return occErr
		}); err != nil || storeRes.NotifiedCount != 0 || len(storeRes.ImmediateCandidates) != 0 {
			t.Fatalf("store OccurCompletion must exclude CLI wait: %+v, %v", storeRes, err)
		}
		if _, err := bus.ResetCompletion(t.Context(), eventbus.ResetCompletionRequest{
			TenantID: c.tenant, SessionID: c.target.session.ID, Seq: 2,
		}); err != nil {
			t.Fatal(err)
		}
		if rep := c.sweepListeners(now); rep.OccurredCleaned != 0 || rep.OccurredDelivered != 0 || rep.PendingOrphansCleaned != 0 || c.listeners() != 1 {
			t.Fatalf("active sweep disturbed bound CLI listener: %+v, listeners=%d", rep, c.listeners())
		}
		ev, found, err := bus.ResolveWaitEvent(t.Context(), eventbus.ResolveWaitEventRequest{Wait: cliWait, EventID: c.address, CompletionSourceID: "src-cli"})
		if err != nil || !found || !ev.Occurred() || ev.CompletionSeq == nil || *ev.CompletionSeq != 1 {
			t.Fatalf("CLI frozen payload unreadable after reset and sweep: %+v, found=%t, err=%v", ev, found, err)
		}
		if snap, inspErr := c.turns.Inspect(t.Context(), callerKey); inspErr != nil || len(snap.Pending) != 0 {
			t.Fatalf("caller queue must remain empty after completion: %+v, %v", snap, inspErr)
		}
	})

	t.Run("mixed listeners keep immediate delivery slot for durable wait", func(t *testing.T) {
		c.addTarget()
		cliWait := domain.EventWaitKey{TenantID: c.tenant, SessionID: c.caller.session.ID, InstanceID: domain.NewManagedAwaitInstanceID()}
		// "cli_await_*" sorts before "zzz_durable_wait" on the same session.
		durableWait := domain.EventWaitKey{TenantID: c.tenant, SessionID: c.caller.session.ID, InstanceID: "zzz_durable_wait"}
		for _, wait := range []domain.EventWaitKey{cliWait, durableWait} {
			if _, err := bus.RegisterAndRead(t.Context(), eventbus.RegisterAndReadRequest{
				Wait: wait, EventIDs: []string{c.address}, TimeoutAt: deadline,
			}); err != nil {
				t.Fatal(err)
			}
		}
		beforeWakes := wakeCalls
		res, err := bus.OccurCompletion(t.Context(), eventbus.OccurCompletionRequest{
			TenantID: c.tenant, SessionID: c.target.session.ID, Seq: 1,
			SourceEventID: "src-mixed", Payload: jsontext.Value(`{"outcome":"success"}`),
		})
		if err != nil || res.NotifiedListeners != 1 || res.DeliveredCount != 1 || res.DeferredCount != 0 || wakeCalls != beforeWakes+1 {
			t.Fatalf("CLI wait consumed durable listener slot: %+v, wakes=%d->%d, err=%v", res, beforeWakes, wakeCalls, err)
		}
		requireReady(t, c.turns, durableWait, turncontrol.EventReadyControl{
			InstanceID: durableWait.InstanceID, EventID: c.address, CompletionSourceID: "src-mixed",
		})
		ev, found, resErr := bus.ResolveWaitEvent(t.Context(), eventbus.ResolveWaitEventRequest{Wait: cliWait, EventID: c.address, CompletionSourceID: "src-mixed"})
		if resErr != nil || !found || !ev.Occurred() {
			t.Fatalf("CLI wait was not bound alongside durable wait: %+v, found=%t, err=%v", ev, found, resErr)
		}
	})
}

func TestManagedAwaitSweepGraceBoundary(t *testing.T) {
	t.Parallel()
	validID := domain.NewManagedAwaitInstanceID()
	if !domain.IsManagedAwaitInstanceID(validID) {
		t.Fatalf("generated managed await ID rejected: %q", validID)
	}
	for _, invalid := range []string{
		"cli_await_not-a-uuid",
		"cli_await_00000000-0000-0000-0000-000000000000",
		"cli_await_01950000-0000-7000-8000-00000000000A",
		"other_" + validID,
	} {
		if domain.IsManagedAwaitInstanceID(invalid) {
			t.Fatalf("invalid managed await ID accepted: %q", invalid)
		}
	}

	ctx := t.Context()
	c := newManagedWaitHost(t).newCase(t)
	c.addTarget()
	bus := eventbus.New(c.env.EventPool, nil, turncontrol.NewSystemDeliverer(c.turns, ignoreWakeup), eventbus.Config{})
	deadline := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
	cliWait := domain.EventWaitKey{TenantID: c.tenant, SessionID: c.caller.session.ID, InstanceID: validID}
	if _, err := bus.RegisterAndRead(ctx, eventbus.RegisterAndReadRequest{
		Wait: cliWait, EventIDs: []string{c.address}, TimeoutAt: deadline,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.OccurCompletion(ctx, eventbus.OccurCompletionRequest{
		TenantID: c.tenant, SessionID: c.target.session.ID, Seq: 1,
		SourceEventID: "src-grace", Payload: jsontext.Value(`{"outcome":"success"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.ResetCompletion(ctx, eventbus.ResetCompletionRequest{
		TenantID: c.tenant, SessionID: c.target.session.ID, Seq: 2,
	}); err != nil {
		t.Fatal(err)
	}

	// Exact boundary (TimeoutAt + 5s) keeps the listener and its frozen payload.
	if rep := c.sweepListeners(deadline.Add(5 * time.Second)); rep.OccurredCleaned != 0 || rep.PendingOrphansCleaned != 0 || c.listeners() != 1 {
		t.Fatalf("swept CLI listener inside grace window: %+v, listeners=%d", rep, c.listeners())
	}
	if ev, found, err := bus.ResolveWaitEvent(ctx, eventbus.ResolveWaitEventRequest{Wait: cliWait, EventID: c.address, CompletionSourceID: "src-grace"}); err != nil || !found || !ev.Occurred() {
		t.Fatalf("frozen payload lost inside grace window: %+v, found=%t, err=%v", ev, found, err)
	}

	// Strictly past TimeoutAt + 5s removes the listener and its unreferenced frozen payload.
	if rep := c.sweepListeners(deadline.Add(5*time.Second + time.Microsecond)); rep.OccurredCleaned != 1 || c.listeners() != 0 {
		t.Fatalf("did not reclaim CLI listener past grace window: %+v, listeners=%d", rep, c.listeners())
	}
	var hasFrozen bool
	if err := withRawTenantTx(ctx, c.env.EventPool, c.tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT frozen_payloads ? '1' FROM public.pending_events WHERE event_id = $1`, c.address).Scan(&hasFrozen)
	}); err != nil {
		t.Fatal(err)
	}
	if hasFrozen {
		t.Fatal("unreferenced frozen payload remained after reclaiming expired CLI listener")
	}
}
