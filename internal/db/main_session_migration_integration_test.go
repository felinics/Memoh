//go:build integration

package db_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	"github.com/felinics/memoh/internal/team"
)

// 0174 adds bot_sessions.is_main and 0175 adds the partial unique index that
// enforces at most one active main session per (team, bot, user). The chain
// must step over both migrations in order and in reverse, both migration files
// must be safe to re-run, and the canonical init must already carry the final
// schema.
func TestMainSessionMigrationChain(t *testing.T) {
	ctx := context.Background()
	dsn := teamMigrationDSN(t)
	pool := freshMigratedDB(t)

	t.Run("fresh database reaches the chain head with column and index", func(t *testing.T) {
		var version int
		var dirty bool
		mustScan(t, pool.QueryRow(ctx, `SELECT version, dirty FROM schema_migrations`), &version, &dirty)
		if version != 175 || dirty {
			t.Fatalf("schema_migrations = version %d dirty %v, want 175 clean", version, dirty)
		}
		assertMainSessionSchema(t, ctx, pool, true)
	})

	t.Run("rollback to 0173 then step up through 0174 and 0175", func(t *testing.T) {
		migrateTo(t, dsn, 173)
		assertMainSessionSchema(t, ctx, pool, false)

		stepUp(t, dsn, 1)
		assertMainSessionColumn(t, ctx, pool, true)
		if def := mainSessionIndexDef(t, ctx, pool); def != "" {
			t.Fatalf("idx_bot_sessions_main exists before 0175: %s", def)
		}

		stepUp(t, dsn, 1)
		assertMainSessionSchema(t, ctx, pool, true)

		stepDown(t, dsn, 2)
		assertMainSessionSchema(t, ctx, pool, false)

		migrateUpAll(t, dsn)
		assertMainSessionSchema(t, ctx, pool, true)
	})

	t.Run("re-applying 0174 and 0175 is idempotent", func(t *testing.T) {
		migrations := postgresMigrationsFS(t)
		for _, name := range []string{"0174_main_sessions.up.sql", "0175_main_sessions_index.up.sql"} {
			up, err := fs.ReadFile(migrations, name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, string(up)); err != nil {
				t.Fatalf("re-applying %s: %v", name, err)
			}
		}
		assertMainSessionSchema(t, ctx, pool, true)
	})

	t.Run("canonical init already contains the final main session schema", func(t *testing.T) {
		initDSN := teamMigrationDSN(t)
		initPool := resetToEmpty(t)
		applyCanonicalInitOnly(t, initDSN)
		assertMainSessionSchema(t, ctx, initPool, true)
	})
}

func mainSessionColumn(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (dataType, isNullable, columnDefault string) {
	t.Helper()
	err := pool.QueryRow(ctx, `
SELECT data_type, is_nullable, COALESCE(column_default, '')
FROM information_schema.columns
WHERE table_schema = 'public' AND table_name = 'bot_sessions' AND column_name = 'is_main'`).Scan(&dataType, &isNullable, &columnDefault)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return dataType, isNullable, columnDefault
}

func mainSessionIndexDef(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	var def string
	err := pool.QueryRow(ctx, `
SELECT indexdef FROM pg_indexes
WHERE schemaname = 'public' AND tablename = 'bot_sessions' AND indexname = 'idx_bot_sessions_main'`).Scan(&def)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func assertMainSessionColumn(t *testing.T, ctx context.Context, pool *pgxpool.Pool, want bool) {
	t.Helper()
	dataType, isNullable, columnDefault := mainSessionColumn(t, ctx, pool)
	if !want {
		if dataType != "" {
			t.Fatalf("bot_sessions.is_main still present: type=%s nullable=%s default=%s", dataType, isNullable, columnDefault)
		}
		return
	}
	if dataType != "boolean" || isNullable != "NO" || columnDefault != "false" {
		t.Fatalf("bot_sessions.is_main = type %q nullable %q default %q, want boolean NOT NULL DEFAULT false", dataType, isNullable, columnDefault)
	}
}

func assertMainSessionSchema(t *testing.T, ctx context.Context, pool *pgxpool.Pool, want bool) {
	t.Helper()
	assertMainSessionColumn(t, ctx, pool, want)
	def := mainSessionIndexDef(t, ctx, pool)
	if !want {
		if def != "" {
			t.Fatalf("idx_bot_sessions_main still present: %s", def)
		}
		return
	}
	if def == "" {
		t.Fatal("idx_bot_sessions_main is missing")
	}
	for _, fragment := range []string{
		"CREATE UNIQUE INDEX",
		"(team_id, bot_id, created_by_user_id)",
		"WHERE",
		"is_main",
		"deleted_at IS NULL",
	} {
		if !strings.Contains(def, fragment) {
			t.Fatalf("idx_bot_sessions_main definition %q lacks %q", def, fragment)
		}
	}
}

// The main-session write queries are exercised against the migrated schema so
// the partial unique index predicate, the eligibility filter and the main-mode
// guard in UpdateSessionTypeAndMetadata are all checked by PostgreSQL itself.
func TestMainSessionWriteQueries(t *testing.T) {
	ctx := context.Background()
	pool := freshMigratedDB(t)

	t.Run("create main is idempotent at the partial unique index", func(t *testing.T) {
		f := newMainSessionFixture(t, ctx, pool)
		owner := f.insertUser("main-create-owner")
		otherUser := f.insertUser("main-create-other")
		bot := f.insertBot(owner, "main-create-bot")
		otherBot := f.insertBot(owner, "main-create-other-bot")

		mainRow := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, IsMain: true})
		if !mainRow.IsMain {
			t.Fatal("created main session is not marked main")
		}
		if mainRow.TeamID.String() != team.DefaultTeamID {
			t.Fatalf("team_id = %v, want default team %s", mainRow.TeamID, team.DefaultTeamID)
		}

		// ON CONFLICT ... WHERE is_main AND deleted_at IS NULL DO NOTHING:
		// a second active main for the same scope returns no row.
		_, err := f.q.CreateSession(ctx, f.createParams(mainSessionSeed{BotID: bot, UserID: owner, Mode: "discuss", IsMain: true}))
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("duplicate main create error = %v, want pgx.ErrNoRows", err)
		}
		if got := f.requireMain(bot, owner); got.ID != mainRow.ID {
			t.Fatalf("main session id = %v, want original %v", got.ID, mainRow.ID)
		}
		if n := f.activeMainCount(bot, owner); n != 1 {
			t.Fatalf("active main count = %d, want 1", n)
		}

		// Non-main sessions in the same scope are unrestricted.
		for _, title := range []string{"plain-1", "plain-2"} {
			row := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, Title: title})
			if row.IsMain {
				t.Fatalf("non-main create %s has is_main=true", title)
			}
		}
		if n := f.activeMainCount(bot, owner); n != 1 {
			t.Fatalf("active main count after non-main creates = %d, want 1", n)
		}

		// The uniqueness scope is per (team, bot, user): another user on the
		// same bot and the same user on another bot each get their own slot.
		otherUserMain := f.createSession(mainSessionSeed{BotID: bot, UserID: otherUser, IsMain: true})
		if got := f.requireMain(bot, otherUser); got.ID != otherUserMain.ID {
			t.Fatalf("other user's main = %v, want %v", got.ID, otherUserMain.ID)
		}
		otherBotMain := f.createSession(mainSessionSeed{BotID: otherBot, UserID: owner, IsMain: true})
		if got := f.requireMain(otherBot, owner); got.ID != otherBotMain.ID {
			t.Fatalf("other bot's main = %v, want %v", got.ID, otherBotMain.ID)
		}
		if got := f.requireMain(bot, owner); got.ID != mainRow.ID {
			t.Fatalf("original main changed to %v, want %v", got.ID, mainRow.ID)
		}
	})

	t.Run("release main is scoped by id, bot and user", func(t *testing.T) {
		f := newMainSessionFixture(t, ctx, pool)
		owner := f.insertUser("main-release-owner")
		otherUser := f.insertUser("main-release-other")
		bot := f.insertBot(owner, "main-release-bot")
		otherBot := f.insertBot(owner, "main-release-other-bot")

		mainRow := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, IsMain: true})
		plain := f.createSession(mainSessionSeed{BotID: bot, UserID: owner})

		for name, arg := range map[string]sqlc.ReleaseMainSessionParams{
			"wrong user": {ID: mainRow.ID, BotID: bot, CreatedByUserID: otherUser},
			"wrong bot":  {ID: mainRow.ID, BotID: otherBot, CreatedByUserID: owner},
			"non-main":   {ID: plain.ID, BotID: bot, CreatedByUserID: owner},
		} {
			if n, err := f.q.ReleaseMainSession(ctx, arg); err != nil || n != 0 {
				t.Fatalf("release %s updated %d rows (err=%v), want 0", name, n, err)
			}
		}
		if got := f.requireMain(bot, owner); got.ID != mainRow.ID {
			t.Fatalf("main changed after scoped releases: %v", got.ID)
		}

		scoped := sqlc.ReleaseMainSessionParams{ID: mainRow.ID, BotID: bot, CreatedByUserID: owner}
		if n, err := f.q.ReleaseMainSession(ctx, scoped); err != nil || n != 1 {
			t.Fatalf("release main updated %d rows (err=%v), want 1", n, err)
		}
		if _, err := f.mainRow(bot, owner); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("GetMainSession after release error = %v, want pgx.ErrNoRows", err)
		}
		if f.rawIsMain(mainRow.ID) {
			t.Fatal("released session still has is_main=true")
		}
		if n, err := f.q.ReleaseMainSession(ctx, scoped); err != nil || n != 0 {
			t.Fatalf("second release updated %d rows (err=%v), want 0", n, err)
		}

		// The freed slot can be claimed again.
		replacement := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, IsMain: true})
		if got := f.requireMain(bot, owner); got.ID != replacement.ID {
			t.Fatalf("replacement main = %v, want %v", got.ID, replacement.ID)
		}
	})

	t.Run("select main enforces eligibility and the unique index", func(t *testing.T) {
		f := newMainSessionFixture(t, ctx, pool)
		owner := f.insertUser("main-select-owner")
		otherUser := f.insertUser("main-select-other")
		bot := f.insertBot(owner, "main-select-bot")
		otherBot := f.insertBot(owner, "main-select-other-bot")
		routeID := f.insertRoute(bot)

		text := func(v string) *string { return &v }
		eligible := []struct {
			name string
			seed mainSessionSeed
		}{
			{name: "null channel chat", seed: mainSessionSeed{BotID: bot, UserID: owner}},
			{name: "empty channel chat", seed: mainSessionSeed{BotID: bot, UserID: owner, ChannelType: text("")}},
			{name: "web channel discuss", seed: mainSessionSeed{BotID: bot, UserID: owner, ChannelType: text("web"), Mode: "discuss"}},
			{name: "cli channel chat", seed: mainSessionSeed{BotID: bot, UserID: owner, ChannelType: text("cli")}},
			{name: "local channel discuss", seed: mainSessionSeed{BotID: bot, UserID: owner, ChannelType: text("local"), Mode: "discuss"}},
		}
		for _, tc := range eligible {
			row := f.createSession(tc.seed)
			selected, err := f.q.SelectMainSession(ctx, sqlc.SelectMainSessionParams{ID: row.ID, BotID: bot, CreatedByUserID: owner})
			if err != nil {
				t.Fatalf("select %s: %v", tc.name, err)
			}
			if !selected.IsMain || selected.ID != row.ID {
				t.Fatalf("select %s returned id=%v is_main=%v", tc.name, selected.ID, selected.IsMain)
			}
			if got := f.requireMain(bot, owner); got.ID != row.ID {
				t.Fatalf("GetMainSession after selecting %s = %v, want %v", tc.name, got.ID, row.ID)
			}
			if _, err := f.q.ReleaseMainSession(ctx, sqlc.ReleaseMainSessionParams{ID: row.ID, BotID: bot, CreatedByUserID: owner}); err != nil {
				t.Fatalf("release %s: %v", tc.name, err)
			}
		}

		// Ineligible targets return no row and stay is_main=false.
		telegram := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, ChannelType: text("telegram")})
		routeSession := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, RouteID: routeID})
		internal := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, Visibility: "internal"})
		scheduled := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, Mode: "schedule"})
		parent := f.createSession(mainSessionSeed{BotID: bot, UserID: owner})
		child := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, ParentID: parent.ID})
		otherUserSession := f.createSession(mainSessionSeed{BotID: bot, UserID: otherUser})
		otherBotSession := f.createSession(mainSessionSeed{BotID: otherBot, UserID: owner})
		deleted := f.createSession(mainSessionSeed{BotID: bot, UserID: owner})
		if _, err := f.tx.Exec(ctx, `UPDATE bot_sessions SET deleted_at = now() WHERE id = $1`, deleted.ID); err != nil {
			t.Fatal(err)
		}

		ineligible := []struct {
			name   string
			id     pgtype.UUID
			botID  pgtype.UUID
			userID pgtype.UUID
		}{
			{name: "telegram channel", id: telegram.ID, botID: bot, userID: owner},
			{name: "bound route", id: routeSession.ID, botID: bot, userID: owner},
			{name: "child session", id: child.ID, botID: bot, userID: owner},
			{name: "internal visibility", id: internal.ID, botID: bot, userID: owner},
			{name: "schedule mode", id: scheduled.ID, botID: bot, userID: owner},
			{name: "other user's session", id: otherUserSession.ID, botID: bot, userID: owner},
			{name: "other bot's session", id: otherBotSession.ID, botID: bot, userID: owner},
			{name: "soft-deleted session", id: deleted.ID, botID: bot, userID: owner},
		}
		for _, tc := range ineligible {
			_, err := f.q.SelectMainSession(ctx, sqlc.SelectMainSessionParams{ID: tc.id, BotID: tc.botID, CreatedByUserID: tc.userID})
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("select %s error = %v, want pgx.ErrNoRows", tc.name, err)
			}
			if f.rawIsMain(tc.id) {
				t.Fatalf("ineligible %s was marked main", tc.name)
			}
		}
		if _, err := f.mainRow(bot, owner); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("GetMainSession after ineligible selects error = %v, want pgx.ErrNoRows", err)
		}
	})

	t.Run("select main reports a unique violation while another main is active", func(t *testing.T) {
		f := newMainSessionFixture(t, ctx, pool)
		owner := f.insertUser("main-conflict-owner")
		bot := f.insertBot(owner, "main-conflict-bot")

		active := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, IsMain: true})
		candidate := f.createSession(mainSessionSeed{BotID: bot, UserID: owner})

		// Postgres aborts the transaction after a constraint violation, so the
		// rejected statement runs inside a savepoint.
		sp, err := f.tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = sqlc.New(sp).SelectMainSession(ctx, sqlc.SelectMainSessionParams{ID: candidate.ID, BotID: bot, CreatedByUserID: owner})
		if sqlState(err) != "23505" {
			t.Fatalf("select over active main error = %v (state %q), want unique violation 23505", err, sqlState(err))
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != "idx_bot_sessions_main" {
			t.Fatalf("unique violation constraint = %v, want idx_bot_sessions_main", err)
		}
		if err := sp.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if got := f.requireMain(bot, owner); got.ID != active.ID {
			t.Fatalf("main changed after rejected select: %v", got.ID)
		}
		if f.rawIsMain(candidate.ID) {
			t.Fatal("rejected candidate has is_main=true")
		}

		// Soft-deleting the active main releases the slot for the candidate:
		// the partial index only covers non-deleted rows.
		if _, err := f.tx.Exec(ctx, `UPDATE bot_sessions SET deleted_at = now() WHERE id = $1`, active.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.mainRow(bot, owner); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("GetMainSession after soft-delete error = %v, want pgx.ErrNoRows", err)
		}
		selected, err := f.q.SelectMainSession(ctx, sqlc.SelectMainSessionParams{ID: candidate.ID, BotID: bot, CreatedByUserID: owner})
		if err != nil {
			t.Fatalf("select candidate after soft-delete: %v", err)
		}
		if !selected.IsMain || selected.ID != candidate.ID {
			t.Fatalf("selected = id %v is_main %v, want %v", selected.ID, selected.IsMain, candidate.ID)
		}
		if got := f.requireMain(bot, owner); got.ID != candidate.ID {
			t.Fatalf("main after soft-delete replacement = %v, want %v", got.ID, candidate.ID)
		}

		// Restoring the soft-deleted row violates the unique index, so a
		// deleted main can never silently coexist with a new one.
		sp, err = f.tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, err = sp.Exec(ctx, `UPDATE bot_sessions SET deleted_at = NULL WHERE id = $1`, active.ID)
		if sqlState(err) != "23505" {
			t.Fatalf("restoring soft-deleted main error = %v (state %q), want 23505", err, sqlState(err))
		}
		if err := sp.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("update session type rejects leaving chat or discuss for a main session", func(t *testing.T) {
		f := newMainSessionFixture(t, ctx, pool)
		owner := f.insertUser("main-update-owner")
		bot := f.insertBot(owner, "main-update-bot")

		mainRow := f.createSession(mainSessionSeed{BotID: bot, UserID: owner, IsMain: true})
		plain := f.createSession(mainSessionSeed{BotID: bot, UserID: owner})

		update := func(id pgtype.UUID, mode string) (sqlc.BotSession, error) {
			return f.q.UpdateSessionTypeAndMetadata(ctx, sqlc.UpdateSessionTypeAndMetadataParams{
				ID:              id,
				Type:            mode,
				SessionMode:     mode,
				RuntimeType:     "model",
				RuntimeMetadata: []byte("{}"),
				Metadata:        []byte("{}"),
			})
		}

		if _, err := update(mainRow.ID, "schedule"); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("main -> schedule error = %v, want pgx.ErrNoRows", err)
		}
		unchanged := f.requireSession(mainRow.ID)
		if unchanged.SessionMode != "chat" || unchanged.Type != "chat" || !unchanged.IsMain {
			t.Fatalf("rejected update changed row: mode=%s type=%s is_main=%v", unchanged.SessionMode, unchanged.Type, unchanged.IsMain)
		}

		discussed, err := update(mainRow.ID, "discuss")
		if err != nil {
			t.Fatalf("main -> discuss: %v", err)
		}
		if discussed.SessionMode != "discuss" || discussed.Type != "discuss" || !discussed.IsMain {
			t.Fatalf("main -> discuss result: mode=%s type=%s is_main=%v", discussed.SessionMode, discussed.Type, discussed.IsMain)
		}

		scheduled, err := update(plain.ID, "schedule")
		if err != nil {
			t.Fatalf("non-main -> schedule: %v", err)
		}
		if scheduled.SessionMode != "schedule" || scheduled.Type != "schedule" || scheduled.IsMain {
			t.Fatalf("non-main -> schedule result: mode=%s type=%s is_main=%v", scheduled.SessionMode, scheduled.Type, scheduled.IsMain)
		}
	})
}

type mainSessionFixture struct {
	t   *testing.T
	ctx context.Context
	tx  pgx.Tx
	q   *sqlc.Queries
}

type mainSessionSeed struct {
	BotID       pgtype.UUID
	UserID      pgtype.UUID
	ChannelType *string
	Mode        string
	Visibility  string
	Title       string
	RouteID     pgtype.UUID
	ParentID    pgtype.UUID
	IsMain      bool
}

func newMainSessionFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *mainSessionFixture {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	if _, err := tx.Exec(ctx, "SELECT set_config('memoh.team_id', $1, true)", team.DefaultTeamID); err != nil {
		t.Fatal(err)
	}
	return &mainSessionFixture{t: t, ctx: ctx, tx: tx, q: sqlc.New(tx)}
}

func (f *mainSessionFixture) insertUser(username string) pgtype.UUID {
	f.t.Helper()
	var id pgtype.UUID
	mustScan(f.t, f.tx.QueryRow(f.ctx, `INSERT INTO users (username) VALUES ($1) RETURNING id`, username), &id)
	if _, err := f.tx.Exec(f.ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, team.DefaultTeamID, id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *mainSessionFixture) insertBot(owner pgtype.UUID, name string) pgtype.UUID {
	f.t.Helper()
	var id pgtype.UUID
	mustScan(f.t, f.tx.QueryRow(f.ctx,
		`INSERT INTO bots (team_id, owner_user_id, name) VALUES ($1, $2, $3) RETURNING id`,
		team.DefaultTeamID, owner, name), &id)
	return id
}

func (f *mainSessionFixture) insertRoute(botID pgtype.UUID) pgtype.UUID {
	f.t.Helper()
	var id pgtype.UUID
	mustScan(f.t, f.tx.QueryRow(f.ctx,
		`INSERT INTO bot_channel_routes (team_id, bot_id, channel_type, external_conversation_id) VALUES ($1, $2, 'telegram', 'conv-1') RETURNING id`,
		team.DefaultTeamID, botID), &id)
	return id
}

func (*mainSessionFixture) createParams(seed mainSessionSeed) sqlc.CreateSessionParams {
	mode := seed.Mode
	if mode == "" {
		mode = "chat"
	}
	visibility := seed.Visibility
	if visibility == "" {
		visibility = "user"
	}
	title := seed.Title
	if title == "" {
		title = "main session"
	}
	channel := pgtype.Text{}
	if seed.ChannelType != nil {
		channel = pgtype.Text{String: *seed.ChannelType, Valid: true}
	}
	return sqlc.CreateSessionParams{
		BotID:           seed.BotID,
		RouteID:         seed.RouteID,
		ChannelType:     channel,
		Type:            mode,
		SessionMode:     mode,
		RuntimeType:     "model",
		Visibility:      visibility,
		RuntimeMetadata: []byte("{}"),
		Title:           title,
		Metadata:        []byte("{}"),
		ParentSessionID: seed.ParentID,
		CreatedByUserID: seed.UserID,
		IsMain:          seed.IsMain,
	}
}

func (f *mainSessionFixture) createSession(seed mainSessionSeed) sqlc.BotSession {
	f.t.Helper()
	row, err := f.q.CreateSession(f.ctx, f.createParams(seed))
	if err != nil {
		f.t.Fatalf("create session: %v", err)
	}
	return row
}

func (f *mainSessionFixture) mainRow(botID, userID pgtype.UUID) (sqlc.BotSession, error) {
	return f.q.GetMainSession(f.ctx, sqlc.GetMainSessionParams{BotID: botID, CreatedByUserID: userID})
}

func (f *mainSessionFixture) requireMain(botID, userID pgtype.UUID) sqlc.BotSession {
	f.t.Helper()
	row, err := f.mainRow(botID, userID)
	if err != nil {
		f.t.Fatalf("GetMainSession(%v, %v): %v", botID, userID, err)
	}
	if !row.IsMain {
		f.t.Fatalf("GetMainSession(%v, %v) returned is_main=false", botID, userID)
	}
	return row
}

func (f *mainSessionFixture) requireSession(id pgtype.UUID) sqlc.BotSession {
	f.t.Helper()
	row, err := f.q.GetSessionByID(f.ctx, id)
	if err != nil {
		f.t.Fatalf("GetSessionByID(%v): %v", id, err)
	}
	return row
}

func (f *mainSessionFixture) rawIsMain(id pgtype.UUID) bool {
	f.t.Helper()
	var isMain bool
	mustScan(f.t, f.tx.QueryRow(f.ctx, `SELECT is_main FROM bot_sessions WHERE id = $1`, id), &isMain)
	return isMain
}

func (f *mainSessionFixture) activeMainCount(botID, userID pgtype.UUID) int {
	f.t.Helper()
	var n int
	mustScan(f.t, f.tx.QueryRow(f.ctx, `
SELECT count(*) FROM bot_sessions
WHERE team_id = public.memoh_current_team_id()
  AND bot_id = $1 AND created_by_user_id = $2 AND is_main AND deleted_at IS NULL`,
		botID, userID), &n)
	return n
}
