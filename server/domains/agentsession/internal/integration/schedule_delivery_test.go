package integration_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	schedules "github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/schedule"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	kerneljobs "github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/schedule"
)

type capturedResponsesServer struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []string
}

func newCapturedResponsesServer(t *testing.T) *capturedResponsesServer {
	t.Helper()
	c := &capturedResponsesServer{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		idx := len(c.seen) + 1
		c.seen = append(c.seen, string(body))
		c.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		reply := fmt.Sprintf("ack-%d", idx)
		itemPayload, _ := json.Marshal(map[string]any{
			"type":   "message",
			"id":     fmt.Sprintf("msg_%d", idx),
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{
				{"type": "output_text", "text": reply},
			},
		})
		_, _ = fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", itemPayload)
		_, _ = fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_%d\",\"status\":\"completed\",\"model\":\"gpt-test\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5,\"total_tokens\":15}}}\n\n", idx)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *capturedResponsesServer) requests() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.seen))
	copy(out, c.seen)
	return out
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, check func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ok, err := check()
		if err != nil {
			t.Fatalf("%s: %v", desc, err)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestScheduleAutoDeliveryEndToEnd(t *testing.T) {
	testDB, pools, st := openTestEnv(t)
	ctx := t.Context()
	mig := db.DefaultMigrateConfig()
	mig.DSN = config.NewSecret(testDB.Migrator)
	wakeupCfg := agentsession.DefaultWakeupConfig()
	if err := kerneljobs.MigrateWithConfig(ctx, mig, wakeupCfg.RiverMigrateOptions(app.IsolatedWorkerRiverMigrateOptions())); err != nil {
		t.Fatalf("migrate isolated wakeup river: %v", err)
	}

	redisClient := redistest.Connect(t).NewClient(t)
	enqueuer, err := kerneljobs.NewEnqueuer(pools.App, kerneljobs.WithSchema(wakeupCfg.WakeupRiverSchema))
	if err != nil {
		t.Fatalf("NewEnqueuer(app): %v", err)
	}
	workerEnqueuer, err := kerneljobs.NewEnqueuer(pools.Worker, kerneljobs.WithSchema(wakeupCfg.WakeupRiverSchema))
	if err != nil {
		t.Fatalf("NewEnqueuer(worker): %v", err)
	}

	mockLLM := newCapturedResponsesServer(t)
	modCfg := agentsession.DefaultConfig()
	modCfg.AllowInsecureCustomBaseURL = true

	apiMod := agentsession.New(modCfg, agentsession.Dependencies{
		Pool:           pools.App,
		Redis:          redisClient,
		WakeupEnqueuer: enqueuer,
	})
	t.Cleanup(func() { _ = apiMod.Close() })

	tenantID, actorID, conversationID := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	sessionID, err := turncontrol.SessionID(tenantID, actorID, conversationID.String())
	if err != nil {
		t.Fatal(err)
	}
	memberCtx := authctxtest.WithCustomer(ctx, actorID, tenantID, public.PermChatUse, public.PermProvidersRead, public.PermProvidersWrite)

	prov, err := apiMod.Providers().CreateProvider(memberCtx, llm.CreateProviderInput{
		TenantID:    tenantID,
		DisplayName: "Schedule E2E Mock",
		AuthMode:    llm.AuthModeNone,
		Config: llm.ResponsesConfig{
			BaseURL:      mockLLM.srv.URL,
			DefaultModel: "gpt-test",
		},
		Models: []llm.ModelSpec{{
			ID:            "gpt-test",
			ContextWindow: new(int64(256000)),
		}},
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}

	workerMod := agentsession.New(modCfg, agentsession.Dependencies{
		Pool:           pools.Worker,
		Redis:          redisClient,
		Worker:         true,
		WakeupConfig:   wakeupCfg,
		WakeupEnqueuer: workerEnqueuer,
		AuthorizeSchedule: func(_ context.Context, tenant, owner, conversation uuid.UUID) error {
			if tenant != tenantID || owner != actorID || conversation != conversationID {
				return fmt.Errorf("unexpected schedule target %s/%s/%s", tenant, owner, conversation)
			}
			return nil
		},
	})
	workerBase := kerneljobs.DefaultWorkerConfig()
	workerBase.FetchPollInterval = 50 * time.Millisecond
	workerBase.FetchCooldown = 5 * time.Millisecond
	drainStop, err := workerMod.StartWakeupWorker(ctx, workerBase)
	if err != nil {
		t.Fatalf("StartWakeupWorker: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = drainStop.Wait(stopCtx)
		_ = workerMod.CloseContext(stopCtx)
	})

	// 1. Open the conversation with an initial customer message and wait for completion.
	if _, err = apiMod.Operator().SubmitControl(memberCtx, op.Submission{
		TenantID:       tenantID,
		ActorID:        actorID,
		ConversationID: conversationID.String(),
		MessageID:      uuid.NewV7().String(),
		Action: &op.InputCommand{
			ProviderID: prov.ID,
			Model:      "gpt-test",
			Text:       "initial hello",
		},
	}); err != nil {
		t.Fatalf("initial SubmitControl: %v", err)
	}

	listCommits := func() ([]domain.CommitRecord, error) {
		var out []domain.CommitRecord
		readErr := pools.App.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
			sess, getErr := st.GetSession(rCtx, r, tenantID, sessionID)
			if getErr != nil {
				if turncontrol.MissingSession(getErr) {
					return nil
				}
				return getErr
			}
			recs, _, e := st.ListCommitPage(rCtx, r, store.ListCommitsRangeParams{
				TenantID:            tenantID,
				SessionID:           sessionID,
				GroupLimit:          100,
				ExpectedRevertClock: &sess.RevertClock,
				Range:               store.CommitRange{AfterCommitIndex: 0, UpToCommitIndex: &sess.HeadCommitIndex},
			})
			out = recs
			return e
		})
		return out, readErr
	}

	pendingDeliveries := func() ([]store.ScheduleDelivery, error) {
		var out []store.ScheduleDelivery
		readErr := pools.Worker.WithinTenantRead(ctx, tenantID, func(rCtx context.Context, r db.Reader) error {
			var e error
			out, e = st.PendingScheduleDeliveries(rCtx, r, tenantID, nil)
			return e
		})
		return out, readErr
	}

	countCompletedSuccess := func(recs []domain.CommitRecord) int {
		n := 0
		for _, rec := range recs {
			if _, ok := rec.Payload.(domain.CompletedSuccessPayload); ok {
				n++
			}
		}
		return n
	}

	waitForCondition(t, 10*time.Second, "initial turn completion", func() (bool, error) {
		recs, e := listCommits()
		return countCompletedSuccess(recs) >= 1, e
	})

	schedSvc := schedules.New(pools.App, st, nil)

	// 2. Create a paused schedule and a deleted schedule to verify neither fires.
	pausedItem, err := schedSvc.ChangeSchedule(memberCtx, conversationID, uuid.NewV7(), domain.ScheduleChange{
		Action:      domain.ScheduleCreate,
		Description: new("paused reminder"),
		Message:     new("SHOULD_NOT_FIRE_PAUSED"),
		Trigger:     &schedule.Trigger{DelaySeconds: new(int64(1))},
	})
	if err != nil {
		t.Fatalf("create paused schedule: %v", err)
	}
	if _, err = schedSvc.ChangeSchedule(memberCtx, conversationID, uuid.NewV7(), domain.ScheduleChange{
		Action:  domain.ScheduleUpdate,
		ID:      pausedItem.ID,
		Enabled: new(false),
	}); err != nil {
		t.Fatalf("pause schedule: %v", err)
	}
	deletedItem, err := schedSvc.ChangeSchedule(memberCtx, conversationID, uuid.NewV7(), domain.ScheduleChange{
		Action:      domain.ScheduleCreate,
		Description: new("deleted reminder"),
		Message:     new("SHOULD_NOT_FIRE_DELETED"),
		Trigger:     &schedule.Trigger{DelaySeconds: new(int64(1))},
	})
	if err != nil {
		t.Fatalf("create deleted schedule: %v", err)
	}
	if _, err = schedSvc.ChangeSchedule(memberCtx, conversationID, uuid.NewV7(), domain.ScheduleChange{
		Action: domain.ScheduleDelete,
		ID:     deletedItem.ID,
	}); err != nil {
		t.Fatalf("delete schedule: %v", err)
	}

	// 3. Create a one-shot delay_seconds=1 schedule and verify automatic trigger + LLM reply.
	oneShot, err := schedSvc.ChangeSchedule(memberCtx, conversationID, uuid.NewV7(), domain.ScheduleChange{
		Action:      domain.ScheduleCreate,
		Description: new("one-shot ping"),
		Message:     new("ONE_SHOT_PING_PAYLOAD"),
		Trigger:     &schedule.Trigger{DelaySeconds: new(int64(1))},
	})
	if err != nil {
		t.Fatalf("create one-shot schedule: %v", err)
	}

	waitForCondition(t, 15*time.Second, "one-shot schedule auto-delivery and LLM reply", func() (bool, error) {
		recs, e := listCommits()
		if e != nil {
			return false, e
		}
		return countCompletedSuccess(recs) >= 2, nil
	})
	waitForCondition(t, 5*time.Second, "one-shot delivery row cleaned up", func() (bool, error) {
		rows, e := pendingDeliveries()
		return len(rows) == 0, e
	})

	recs, err := listCommits()
	if err != nil {
		t.Fatal(err)
	}
	var foundOneShot bool
	for _, rec := range recs {
		if p, ok := rec.Payload.(domain.SchedulePayload); ok && p.ScheduleID == oneShot.ID.String() && p.Message == "ONE_SHOT_PING_PAYLOAD" {
			foundOneShot = true
		}
	}
	if !foundOneShot {
		t.Fatalf("expected committed SchedulePayload for one-shot %s, got commits: %+v", oneShot.ID, recs)
	}
	reqs := mockLLM.requests()
	if len(reqs) < 2 || !strings.Contains(reqs[1], "ONE_SHOT_PING_PAYLOAD") {
		t.Fatalf("expected LLM request to contain scheduled message, got %d requests: %v", len(reqs), reqs)
	}
	// Verify one-shot definition was retired (only pausedItem remains).
	remaining, err := schedSvc.ListSchedules(memberCtx, conversationID, nil, 10)
	if err != nil || len(remaining) != 1 || remaining[0].ID != pausedItem.ID {
		t.Fatalf("expected only paused schedule remaining, got %+v err=%v", remaining, err)
	}

	// 4. Create a recurring cron schedule, make it due now, and verify automatic fire + next trigger advance.
	cronItem, err := schedSvc.ChangeSchedule(memberCtx, conversationID, uuid.NewV7(), domain.ScheduleChange{
		Action:      domain.ScheduleCreate,
		Description: new("hourly check"),
		Message:     new("CRON_RECURRING_PING"),
		Trigger:     &schedule.Trigger{Cron: "CRON_TZ=UTC 0 * * * *"},
	})
	if err != nil {
		t.Fatalf("create cron schedule: %v", err)
	}
	adminPool, err := pgx.Connect(ctx, testDB.Superuser)
	if err != nil {
		t.Fatalf("pgx.Connect(superuser): %v", err)
	}
	t.Cleanup(func() { _ = adminPool.Close(context.WithoutCancel(ctx)) })
	if _, err = adminPool.Exec(ctx, `UPDATE public.sys_dynamic_schedules SET trigger_at = now() - interval '2 seconds' WHERE id = $1`, cronItem.ID); err != nil {
		t.Fatalf("backdate cron trigger_at: %v", err)
	}

	waitForCondition(t, 15*time.Second, "cron schedule auto-delivery and LLM reply", func() (bool, error) {
		cur, e := listCommits()
		if e != nil {
			return false, e
		}
		return countCompletedSuccess(cur) >= 3, nil
	})
	waitForCondition(t, 5*time.Second, "cron delivery row cleaned up", func() (bool, error) {
		rows, e := pendingDeliveries()
		return len(rows) == 0, e
	})

	// Verify cron schedule still exists and advanced into the future.
	remaining, err = schedSvc.ListSchedules(memberCtx, conversationID, nil, 10)
	if err != nil {
		t.Fatalf("ListSchedules after cron fire: %v", err)
	}
	var foundCron bool
	for _, item := range remaining {
		if item.ID == cronItem.ID {
			foundCron = true
			if item.Paused() || !item.Time.TriggerAt.After(time.Now().UTC()) {
				t.Fatalf("expected cron schedule to advance into future, got %+v", item.Time)
			}
		}
	}
	if !foundCron {
		t.Fatalf("expected cron schedule %s to remain after firing, got %+v", cronItem.ID, remaining)
	}

	// 5. Verify fallback delivery sweep recovers a pending delivery row that missed immediate dispatch.
	fallbackID := uuid.NewV7()
	if _, err = adminPool.Exec(ctx, `INSERT INTO public.agent_session_schedule_deliveries
		(tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message)
		VALUES ($1, $2, $3, 1, 0, now(), 'fallback recovery', 'FALLBACK_SWEEP_MESSAGE')`,
		tenantID, sessionID.UUID(), fallbackID); err != nil {
		t.Fatalf("seed fallback delivery: %v", err)
	}
	waitForCondition(t, 15*time.Second, "fallback delivery sweep and LLM reply", func() (bool, error) {
		cur, e := listCommits()
		if e != nil {
			return false, e
		}
		return countCompletedSuccess(cur) >= 4, nil
	})
	waitForCondition(t, 5*time.Second, "fallback delivery cleaned up", func() (bool, error) {
		rows, e := pendingDeliveries()
		return len(rows) == 0, e
	})

	// 6. Verify stale revert_clock delivery is dropped cleanly without triggering LLM.
	staleID := uuid.NewV7()
	if _, err = adminPool.Exec(ctx, `INSERT INTO public.agent_session_schedule_deliveries
		(tenant_id, agent_session_id, schedule_id, fire_seq, target_revert_clock, due_at, description, message)
		VALUES ($1, $2, $3, 1, 99, now(), 'stale revert', 'SHOULD_NOT_FIRE_STALE_REVERT')`,
		tenantID, sessionID.UUID(), staleID); err != nil {
		t.Fatalf("seed stale revert delivery: %v", err)
	}
	waitForCondition(t, 15*time.Second, "stale revert delivery cleaned up", func() (bool, error) {
		rows, e := pendingDeliveries()
		return len(rows) == 0, e
	})

	// 7. Verify paused/deleted/stale messages never reached commits or LLM.
	recs, err = listCommits()
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range recs {
		if p, ok := rec.Payload.(domain.SchedulePayload); ok {
			if strings.HasPrefix(p.Message, "SHOULD_NOT_FIRE_") {
				t.Fatalf("unexpected forbidden schedule payload committed: %+v", p)
			}
		}
	}
	if got := countCompletedSuccess(recs); got != 4 {
		t.Fatalf("expected exactly 4 completed turns (initial + oneshot + cron + fallback), got %d", got)
	}
}
