package thread

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	dbpkg "github.com/felinics/memoh/internal/db"
	dbsqlc "github.com/felinics/memoh/internal/db/postgres/sqlc"
	postgresstore "github.com/felinics/memoh/internal/db/postgres/store"
	"github.com/felinics/memoh/internal/runtimekind"
	"github.com/felinics/memoh/internal/team"
)

// mainSessionPostgresHarness runs main-session tests against a real database.
// Main-session claims and switches commit, so these tests share the migrated
// test database with committed fixtures instead of the rollback transaction
// used by the fork tests.
type mainSessionPostgresHarness struct {
	pool        *pgxpool.Pool
	svc         *Service
	userID      string
	otherUserID string
	botID       string
	otherBotID  string
}

func newMainSessionPostgresHarness(t *testing.T) *mainSessionPostgresHarness {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("skip postgres integration test: TEST_POSTGRES_DSN is not set")
	}
	pool, err := dbpkg.OpenPostgresDSN(ctx, dsn)
	if err != nil {
		t.Skipf("skip postgres integration test: cannot connect to database: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("skip postgres integration test: database ping failed: %v", err)
	}

	h := &mainSessionPostgresHarness{pool: pool}
	h.userID = h.insertUser(t, "main-owner")
	h.otherUserID = h.insertUser(t, "main-other")
	h.botID = h.insertBot(t, h.userID, "main-bot")
	h.otherBotID = h.insertBot(t, h.userID, "main-bot-2")
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM bots WHERE id = ANY($1::uuid[])`, []string{h.botID, h.otherBotID})
		_, _ = pool.Exec(bg, `DELETE FROM users WHERE id = ANY($1::uuid[])`, []string{h.userID, h.otherUserID})
	})
	h.svc = NewService(nil, postgresstore.NewQueriesWithPool(pool, dbsqlc.New(pool)), nil)
	return h
}

func (h *mainSessionPostgresHarness) insertUser(t *testing.T, prefix string) string {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	var id pgtype.UUID
	if err := h.pool.QueryRow(ctx, `INSERT INTO users (username) VALUES ($1) RETURNING id`, name).Scan(&id); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id, role) VALUES ($1, $2, 'member')`, team.DefaultTeamID, id); err != nil {
		t.Fatalf("insert team member: %v", err)
	}
	return id.String()
}

func (h *mainSessionPostgresHarness) insertBot(t *testing.T, ownerID, prefix string) string {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	var id pgtype.UUID
	if err := h.pool.QueryRow(ctx, `INSERT INTO bots (owner_user_id, name) VALUES ($1, $2) RETURNING id`, ownerID, name).Scan(&id); err != nil {
		t.Fatalf("insert bot: %v", err)
	}
	return id.String()
}

func (h *mainSessionPostgresHarness) createMain(t *testing.T, userID, botID string) Thread {
	t.Helper()
	thread, err := h.svc.Create(context.Background(), CreateInput{
		IsMain:          true,
		BotID:           botID,
		CreatedByUserID: userID,
		ChannelType:     "local",
		Type:            TypeChat,
		Title:           "main",
	})
	if err != nil {
		t.Fatalf("create main session: %v", err)
	}
	return thread
}

func (h *mainSessionPostgresHarness) createSession(t *testing.T, input CreateInput) Thread {
	t.Helper()
	if input.BotID == "" {
		input.BotID = h.botID
	}
	if input.CreatedByUserID == "" {
		input.CreatedByUserID = h.userID
	}
	if input.ChannelType == "" {
		input.ChannelType = "local"
	}
	if input.Type == "" {
		input.Type = TypeChat
	}
	thread, err := h.svc.Create(context.Background(), input)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return thread
}

func (h *mainSessionPostgresHarness) activeMainCount(t *testing.T, botID, userID string) int {
	t.Helper()
	var count int
	if err := h.pool.QueryRow(context.Background(), `
		SELECT count(*)
		FROM bot_sessions
		WHERE bot_id = $1 AND created_by_user_id = $2 AND is_main AND deleted_at IS NULL
	`, botID, userID).Scan(&count); err != nil {
		t.Fatalf("count active main sessions: %v", err)
	}
	return count
}

func (h *mainSessionPostgresHarness) assertMain(t *testing.T, botID, userID, wantID string) {
	t.Helper()
	main, err := h.svc.Main(context.Background(), botID, userID)
	if err != nil {
		t.Fatalf("read main session: %v", err)
	}
	if main.ID != wantID {
		t.Fatalf("main session = %q, want %q", main.ID, wantID)
	}
}

func requireDescriptorField(t *testing.T, err error, wantField string) {
	t.Helper()
	var descErr *DescriptorError
	if !errors.As(err, &descErr) {
		t.Fatalf("error = %v, want *DescriptorError on %s", err, wantField)
	}
	if descErr.Field != wantField {
		t.Fatalf("DescriptorError.Field = %q, want %q", descErr.Field, wantField)
	}
}

func TestPostgresMainSessionCreateIsIdempotentUnderConcurrency(t *testing.T) {
	h := newMainSessionPostgresHarness(t)
	ctx := context.Background()

	const workers = 8
	start := make(chan struct{})
	type createResult struct {
		thread Thread
		err    error
	}
	results := make(chan createResult, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			thread, err := h.svc.Create(ctx, CreateInput{
				IsMain:          true,
				BotID:           h.botID,
				CreatedByUserID: h.userID,
				ChannelType:     "local",
				Type:            TypeChat,
				Title:           fmt.Sprintf("main %d", i),
			})
			results <- createResult{thread: thread, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	var winner Thread
	for res := range results {
		if res.err != nil {
			t.Fatalf("concurrent main create: %v", res.err)
		}
		if !res.thread.IsMain {
			t.Fatalf("created thread %q is not marked main", res.thread.ID)
		}
		if winner.ID == "" {
			winner = res.thread
			continue
		}
		if res.thread.ID != winner.ID {
			t.Fatalf("concurrent main creates returned different sessions: %q and %q", winner.ID, res.thread.ID)
		}
	}
	if winner.ID == "" {
		t.Fatal("no main session returned")
	}
	if got := winner.Metadata["chat_entry"]; got != "bot" {
		t.Fatalf("main session chat_entry = %#v, want bot", got)
	}
	if got := h.activeMainCount(t, h.botID, h.userID); got != 1 {
		t.Fatalf("active main session rows = %d, want 1", got)
	}
	h.assertMain(t, h.botID, h.userID, winner.ID)
}

func TestPostgresMainSessionExternalProjectPath(t *testing.T) {
	h := newMainSessionPostgresHarness(t)
	claim := CreateInput{
		BotID:           h.botID,
		CreatedByUserID: h.userID,
		ChannelType:     "local",
		Type:            TypeChat,
		RuntimeType:     string(runtimekind.Codex),
		IsMain:          true,
		Metadata:        map[string]any{"project_path": "/data/app"},
	}
	first := h.createSession(t, claim)
	claim.Metadata = nil
	claim.RuntimeMetadata = map[string]any{"project_path": " /data/app "}
	if got := h.createSession(t, claim); got.ID != first.ID {
		t.Fatalf("same project returned %q, want %q", got.ID, first.ID)
	}
	claim.RuntimeMetadata = map[string]any{"project_path": "/data/other"}
	if _, err := h.svc.Create(t.Context(), claim); !errors.Is(err, ErrMainSessionConflict) {
		t.Fatalf("different project returned %v, want ErrMainSessionConflict", err)
	}
	h.assertMain(t, h.botID, h.userID, first.ID)
}

func TestPostgresMainSessionCreateConflictsOnDifferentDescriptor(t *testing.T) {
	h := newMainSessionPostgresHarness(t)
	ctx := context.Background()

	type createResult struct {
		thread Thread
		err    error
	}
	start := make(chan struct{})
	results := make(chan createResult, 2)
	for _, mode := range []string{TypeChat, TypeDiscuss} {
		go func(mode string) {
			<-start
			thread, err := h.svc.Create(ctx, CreateInput{
				IsMain:          true,
				BotID:           h.botID,
				CreatedByUserID: h.userID,
				ChannelType:     "local",
				Type:            mode,
				Title:           mode,
			})
			results <- createResult{thread: thread, err: err}
		}(mode)
	}
	close(start)

	var winner Thread
	conflicts := 0
	for i := 0; i < 2; i++ {
		res := <-results
		switch {
		case res.err == nil:
			if winner.ID != "" {
				t.Fatalf("both descriptor variants claimed main: %q and %q", winner.ID, res.thread.ID)
			}
			winner = res.thread
		case errors.Is(res.err, ErrMainSessionConflict):
			conflicts++
		default:
			t.Fatalf("concurrent main create: unexpected error %v", res.err)
		}
	}
	if winner.ID == "" || conflicts != 1 {
		t.Fatalf("winner=%q conflicts=%d, want one winner and one conflict", winner.ID, conflicts)
	}
	if got := h.activeMainCount(t, h.botID, h.userID); got != 1 {
		t.Fatalf("active main session rows = %d, want 1", got)
	}
	h.assertMain(t, h.botID, h.userID, winner.ID)
	got, err := h.svc.Get(ctx, winner.ID)
	if err != nil {
		t.Fatalf("read winner: %v", err)
	}
	if got.SessionMode != winner.SessionMode {
		t.Fatalf("stored session_mode = %q, want %q", got.SessionMode, winner.SessionMode)
	}

	// A later different descriptor still conflicts and leaves the winner alone.
	otherMode := TypeChat
	if winner.SessionMode == TypeChat {
		otherMode = TypeDiscuss
	}
	if _, err := h.svc.Create(ctx, CreateInput{
		IsMain:          true,
		BotID:           h.botID,
		CreatedByUserID: h.userID,
		ChannelType:     "local",
		Type:            otherMode,
		Title:           "late " + otherMode,
	}); !errors.Is(err, ErrMainSessionConflict) {
		t.Fatalf("sequential conflicting main create error = %v, want ErrMainSessionConflict", err)
	}
	h.assertMain(t, h.botID, h.userID, winner.ID)

	// Personal conversations that do not claim main are never blocked.
	plain := h.createSession(t, CreateInput{Title: "plain"})
	if plain.IsMain {
		t.Fatalf("non-main create returned main session %q", plain.ID)
	}
	if got := plain.Metadata["chat_entry"]; got != "new" {
		t.Fatalf("non-main personal chat_entry = %#v, want new", got)
	}
}

func TestPostgresMainSessionCreateValidatesDescriptor(t *testing.T) {
	h := newMainSessionPostgresHarness(t)
	parent := h.createSession(t, CreateInput{Title: "parent"})

	cases := []struct {
		name  string
		input CreateInput
	}{
		{
			name: "external channel",
			input: CreateInput{
				IsMain: true, BotID: h.botID, CreatedByUserID: h.userID, ChannelType: "telegram", Type: TypeChat,
			},
		},
		{
			name: "bound route",
			input: CreateInput{
				IsMain: true, BotID: h.botID, CreatedByUserID: h.userID, ChannelType: "local", RouteID: uuid.NewString(), Type: TypeChat,
			},
		},
		{
			name: "child session",
			input: CreateInput{
				IsMain: true, BotID: h.botID, CreatedByUserID: h.userID, ChannelType: "local", ParentThreadID: parent.ID, Type: TypeChat,
			},
		},
		{
			name: "internal visibility",
			input: CreateInput{
				IsMain: true, BotID: h.botID, CreatedByUserID: h.userID, ChannelType: "local", Visibility: VisibilityInternal, Type: TypeChat,
			},
		},
		{
			name: "schedule mode",
			input: CreateInput{
				IsMain: true, BotID: h.botID, CreatedByUserID: h.userID, ChannelType: "local", Type: TypeSchedule, SessionMode: TypeSchedule,
			},
		},
		{
			name: "missing owner",
			input: CreateInput{
				IsMain: true, BotID: h.botID, ChannelType: "local", Type: TypeChat,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := h.svc.Create(context.Background(), tc.input)
			requireDescriptorField(t, err, "is_main")
		})
	}
	var rows int
	if err := h.pool.QueryRow(context.Background(), `SELECT count(*) FROM bot_sessions WHERE bot_id = $1`, h.botID).Scan(&rows); err != nil {
		t.Fatalf("count bot sessions: %v", err)
	}
	if rows != 1 {
		t.Fatalf("rejected main creates left %d session rows, want only the parent fixture", rows)
	}

	// The product's own inbound surfaces canonicalize to local and may claim main.
	for _, tc := range []struct {
		channelType string
		userID      string
	}{
		{channelType: "web", userID: h.userID},
		{channelType: "cli", userID: h.otherUserID},
	} {
		thread, err := h.svc.Create(context.Background(), CreateInput{
			IsMain:          true,
			BotID:           h.botID,
			CreatedByUserID: tc.userID,
			ChannelType:     tc.channelType,
			Type:            TypeChat,
		})
		if err != nil {
			t.Fatalf("main create over %s: %v", tc.channelType, err)
		}
		if thread.ChannelType != "local" {
			t.Fatalf("stored channel_type = %q, want local", thread.ChannelType)
		}
		if got := thread.Metadata["chat_entry"]; got != "bot" {
			t.Fatalf("main chat_entry = %#v, want bot", got)
		}
	}
}

func TestPostgresMainSessionSelectSwitchAndRelease(t *testing.T) {
	h := newMainSessionPostgresHarness(t)
	ctx := context.Background()

	a := h.createSession(t, CreateInput{Title: "a"})
	b := h.createSession(t, CreateInput{Title: "b"})
	c := h.createSession(t, CreateInput{Title: "c"})

	h.assertMain(t, h.botID, h.userID, "")

	if err := h.svc.SelectMain(ctx, h.botID, h.userID, a.ID, ""); err != nil {
		t.Fatalf("select first main: %v", err)
	}
	h.assertMain(t, h.botID, h.userID, a.ID)

	if err := h.svc.SelectMain(ctx, h.botID, h.userID, b.ID, a.ID); err != nil {
		t.Fatalf("switch main: %v", err)
	}
	h.assertMain(t, h.botID, h.userID, b.ID)
	if got, err := h.svc.Get(ctx, a.ID); err != nil || got.IsMain {
		t.Fatalf("previous main after switch = %v (err %v), want non-main", got.IsMain, err)
	}

	// A stale previous id must not release or replace the current binding.
	if err := h.svc.SelectMain(ctx, h.botID, h.userID, c.ID, a.ID); !errors.Is(err, ErrMainSessionConflict) {
		t.Fatalf("stale previous select error = %v, want ErrMainSessionConflict", err)
	}
	h.assertMain(t, h.botID, h.userID, b.ID)
	if got, err := h.svc.Get(ctx, c.ID); err != nil || got.IsMain {
		t.Fatalf("stale previous target is_main = %v (err %v), want false", got.IsMain, err)
	}

	// Claiming without naming the current main loses the race loudly.
	if err := h.svc.SelectMain(ctx, h.botID, h.userID, c.ID, ""); !errors.Is(err, ErrMainSessionConflict) {
		t.Fatalf("unqualified select over existing main error = %v, want ErrMainSessionConflict", err)
	}
	h.assertMain(t, h.botID, h.userID, b.ID)

	if err := h.svc.SelectMain(ctx, h.botID, h.userID, c.ID, b.ID); err != nil {
		t.Fatalf("switch main to c: %v", err)
	}
	h.assertMain(t, h.botID, h.userID, c.ID)

	// Re-selecting the current main is idempotent in both spellings.
	if err := h.svc.SelectMain(ctx, h.botID, h.userID, c.ID, ""); err != nil {
		t.Fatalf("reselect current main: %v", err)
	}
	if err := h.svc.SelectMain(ctx, h.botID, h.userID, c.ID, c.ID); err != nil {
		t.Fatalf("reselect current main with previous: %v", err)
	}
	h.assertMain(t, h.botID, h.userID, c.ID)

	// Release is scoped to the owning user and bot.
	if released, err := h.svc.ReleaseMain(ctx, h.botID, h.otherUserID, c.ID); err != nil || released {
		t.Fatalf("release by other user = %v (err %v), want false", released, err)
	}
	if released, err := h.svc.ReleaseMain(ctx, uuid.NewString(), h.userID, c.ID); err != nil || released {
		t.Fatalf("release on other bot = %v (err %v), want false", released, err)
	}
	h.assertMain(t, h.botID, h.userID, c.ID)
	if released, err := h.svc.ReleaseMain(ctx, h.botID, h.userID, c.ID); err != nil || !released {
		t.Fatalf("release main = %v (err %v), want true", released, err)
	}
	h.assertMain(t, h.botID, h.userID, "")
	if released, err := h.svc.ReleaseMain(ctx, h.botID, h.userID, c.ID); err != nil || released {
		t.Fatalf("second release = %v (err %v), want false", released, err)
	}
	if got, err := h.svc.Get(ctx, c.ID); err != nil || got.IsMain {
		t.Fatalf("released session is_main = %v (err %v), want false", got.IsMain, err)
	}

	// After release the user can claim a fresh main conversation.
	if err := h.svc.SelectMain(ctx, h.botID, h.userID, a.ID, ""); err != nil {
		t.Fatalf("claim after release: %v", err)
	}
	h.assertMain(t, h.botID, h.userID, a.ID)
	if released, err := h.svc.ReleaseMain(ctx, h.botID, h.userID, a.ID); err != nil || !released {
		t.Fatalf("release second main = %v (err %v)", released, err)
	}
	d := h.createMain(t, h.userID, h.botID)
	if got := d.Metadata["chat_entry"]; got != "bot" {
		t.Fatalf("new main chat_entry = %#v, want bot", got)
	}
	h.assertMain(t, h.botID, h.userID, d.ID)

	// Selecting another user's or an unknown session cannot steal the binding.
	other := h.createSession(t, CreateInput{CreatedByUserID: h.otherUserID, Title: "other"})
	if err := h.svc.SelectMain(ctx, h.botID, h.userID, other.ID, ""); !errors.Is(err, ErrMainSessionConflict) {
		t.Fatalf("select other user's session error = %v, want ErrMainSessionConflict", err)
	}
	if err := h.svc.SelectMain(ctx, h.botID, h.userID, uuid.NewString(), ""); !errors.Is(err, ErrMainSessionConflict) {
		t.Fatalf("select unknown session error = %v, want ErrMainSessionConflict", err)
	}
	h.assertMain(t, h.botID, h.userID, d.ID)

	// Ineligible targets fail, and a failure after releasing the previous main
	// must roll the release back.
	telegram := h.createSession(t, CreateInput{ChannelType: "telegram", Title: "telegram"})
	child := h.createSession(t, CreateInput{ParentThreadID: a.ID, Title: "child"})
	internal := h.createSession(t, CreateInput{Visibility: VisibilityInternal, Title: "internal"})
	schedule := h.createSession(t, CreateInput{Type: TypeSchedule, SessionMode: TypeSchedule, Title: "schedule"})
	for _, target := range []Thread{telegram, child, internal, schedule, other} {
		if err := h.svc.SelectMain(ctx, h.botID, h.userID, target.ID, ""); !errors.Is(err, ErrMainSessionConflict) {
			t.Fatalf("select ineligible session %q error = %v, want ErrMainSessionConflict", target.Title, err)
		}
		if err := h.svc.SelectMain(ctx, h.botID, h.userID, target.ID, d.ID); !errors.Is(err, ErrMainSessionConflict) {
			t.Fatalf("select ineligible session %q with previous error = %v, want ErrMainSessionConflict", target.Title, err)
		}
		h.assertMain(t, h.botID, h.userID, d.ID)
		if got, err := h.svc.Get(ctx, target.ID); err != nil || got.IsMain {
			t.Fatalf("ineligible session %q is_main = %v (err %v), want false", target.Title, got.IsMain, err)
		}
	}
}

func TestPostgresMainSessionUpdateGuards(t *testing.T) {
	h := newMainSessionPostgresHarness(t)
	ctx := context.Background()

	plain := h.createSession(t, CreateInput{Title: "plain"})
	m := h.createMain(t, h.userID, h.botID)

	if _, err := h.svc.UpdateDescriptorAndMetadataWithOwner(ctx, m.ID, TypeChat, TypeSchedule, RuntimeModel, map[string]any{}, nil, nil, h.userID); !errors.Is(err, ErrMainSessionConflict) {
		t.Fatalf("main update to schedule via service error = %v, want ErrMainSessionConflict", err)
	}
	got, err := h.svc.Get(ctx, m.ID)
	if err != nil {
		t.Fatalf("read main after rejected update: %v", err)
	}
	if got.SessionMode != TypeChat || !got.IsMain {
		t.Fatalf("main after rejected update = mode %q is_main %v, want chat/true", got.SessionMode, got.IsMain)
	}

	if _, err := h.svc.UpdateDescriptorAndMetadataWithOwner(ctx, m.ID, TypeChat, TypeDiscuss, RuntimeModel, map[string]any{}, nil, nil, h.userID); err != nil {
		t.Fatalf("main update to discuss: %v", err)
	}
	got, err = h.svc.Get(ctx, m.ID)
	if err != nil {
		t.Fatalf("read main after discuss update: %v", err)
	}
	if got.SessionMode != TypeDiscuss || !got.IsMain {
		t.Fatalf("main after discuss update = mode %q is_main %v, want discuss/true", got.SessionMode, got.IsMain)
	}

	if _, err := h.svc.UpdateDescriptorAndMetadataWithOwner(ctx, plain.ID, TypeChat, TypeSchedule, RuntimeModel, map[string]any{}, nil, nil, h.userID); err != nil {
		t.Fatalf("non-main update to schedule: %v", err)
	}
	got, err = h.svc.Get(ctx, plain.ID)
	if err != nil {
		t.Fatalf("read plain after schedule update: %v", err)
	}
	if got.SessionMode != TypeSchedule {
		t.Fatalf("plain session_mode = %q, want schedule", got.SessionMode)
	}

	// The SQL statement itself also refuses to move a main session out of
	// chat/discuss, even when called without the service pre-check.
	raw := dbsqlc.New(h.pool)
	_, err = raw.UpdateSessionTypeAndMetadata(ctx, dbsqlc.UpdateSessionTypeAndMetadataParams{
		ID:              pgUUID(t, m.ID),
		Type:            TypeSchedule,
		SessionMode:     TypeSchedule,
		RuntimeType:     RuntimeModel,
		RuntimeMetadata: []byte(`{}`),
		Metadata:        []byte(`{}`),
	})
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("raw main update to schedule error = %v, want pgx.ErrNoRows", err)
	}

	updated, err := raw.UpdateSessionTypeAndMetadata(ctx, dbsqlc.UpdateSessionTypeAndMetadataParams{
		ID:              pgUUID(t, m.ID),
		Type:            TypeDiscuss,
		SessionMode:     TypeDiscuss,
		RuntimeType:     RuntimeModel,
		RuntimeMetadata: []byte(`{}`),
		Metadata:        []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("raw main update within discuss: %v", err)
	}
	if !updated.IsMain || updated.SessionMode != TypeDiscuss {
		t.Fatalf("raw main update = is_main %v mode %q, want true/discuss", updated.IsMain, updated.SessionMode)
	}
}

func TestPostgresMainSessionScopeAndSoftDelete(t *testing.T) {
	h := newMainSessionPostgresHarness(t)
	ctx := context.Background()

	own := h.createMain(t, h.userID, h.botID)
	other := h.createMain(t, h.otherUserID, h.botID)
	otherBot := h.createMain(t, h.userID, h.otherBotID)

	h.assertMain(t, h.botID, h.userID, own.ID)
	h.assertMain(t, h.botID, h.otherUserID, other.ID)
	h.assertMain(t, h.otherBotID, h.userID, otherBot.ID)
	if got := h.activeMainCount(t, h.botID, h.userID); got != 1 {
		t.Fatalf("main rows for user = %d, want 1", got)
	}

	// Soft-deleting the main releases the slot without erasing the row.
	if _, err := h.pool.Exec(ctx, `UPDATE bot_sessions SET deleted_at = now() WHERE id = $1`, own.ID); err != nil {
		t.Fatalf("soft delete main: %v", err)
	}
	h.assertMain(t, h.botID, h.userID, "")
	if err := h.svc.SelectMain(ctx, h.botID, h.userID, otherBot.ID, ""); !errors.Is(err, ErrMainSessionConflict) {
		// otherBot belongs to another bot, so it is not selectable here.
		t.Fatalf("select session from another bot error = %v, want ErrMainSessionConflict", err)
	}
	replacement := h.createMain(t, h.userID, h.botID)
	if got := h.activeMainCount(t, h.botID, h.userID); got != 1 {
		t.Fatalf("main rows after replacement = %d, want 1", got)
	}
	h.assertMain(t, h.botID, h.userID, replacement.ID)

	// A soft-deleted session is not selectable either.
	spare := h.createSession(t, CreateInput{Title: "spare"})
	if _, err := h.pool.Exec(ctx, `UPDATE bot_sessions SET deleted_at = now() WHERE id = $1`, spare.ID); err != nil {
		t.Fatalf("soft delete spare: %v", err)
	}
	if err := h.svc.SelectMain(ctx, h.botID, h.userID, spare.ID, replacement.ID); !errors.Is(err, ErrMainSessionConflict) {
		t.Fatalf("select soft-deleted session error = %v, want ErrMainSessionConflict", err)
	}
	h.assertMain(t, h.botID, h.userID, replacement.ID)
}

func pgUUID(t *testing.T, value string) pgtype.UUID {
	t.Helper()
	var id pgtype.UUID
	if err := id.Scan(value); err != nil {
		t.Fatalf("parse uuid %q: %v", value, err)
	}
	return id
}
