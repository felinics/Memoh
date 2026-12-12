package projects

import (
	"context"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/felinics/memoh/internal/agent/runtime/session/ledger"
	"github.com/felinics/memoh/internal/botagents"
	"github.com/felinics/memoh/internal/bots"
	"github.com/felinics/memoh/internal/chat/thread"
	"github.com/felinics/memoh/internal/db"
	"github.com/felinics/memoh/internal/db/dbtest"
	postgresstore "github.com/felinics/memoh/internal/db/postgres/store"
)

// Exercise the same SQL, transaction, permissions and generation-aware run
// reader as the server. Independent IDs keep parallel test packages isolated.
func TestParallelProjectPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN is not set")
	}
	if os.Getenv("TEST_POSTGRES_BOOTSTRAP_SCHEMA") == "1" {
		require.NoError(t, dbtest.MigratePostgresUp(dsn))
	}
	ctx := t.Context()
	pool, err := db.OpenPostgresDSN(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	store, err := postgresstore.New(pool)
	require.NoError(t, err)
	q := postgresstore.NewQueriesWithPool(pool, store.SQLC())
	service := NewService(store, thread.NewService(nil, q, nil), ledger.NewPostgres(store.SQLC(), pool), bots.NewService(nil, q), botagents.NewService(nil, q))
	owner := Actor{ID: db.ParseUUIDOrEmpty(uuid.NewString())}
	other := Actor{ID: db.ParseUUIDOrEmpty(uuid.NewString())}
	plan := examplePlan()
	require.Nil(t, plan.Normalize())
	name := "parallel-" + uuid.NewString()

	var providerID, modelID pgtype.UUID
	t.Cleanup(func() {
		clean := context.WithoutCancel(ctx)
		_, _ = pool.Exec(clean, "DELETE FROM bots WHERE owner_user_id IN ($1,$2)", owner.ID, other.ID)
		_, _ = pool.Exec(clean, "DELETE FROM models WHERE id=$1", modelID)
		_, _ = pool.Exec(clean, "DELETE FROM providers WHERE id=$1", providerID)
		_, _ = pool.Exec(clean, "DELETE FROM users WHERE id IN ($1,$2)", owner.ID, other.ID)
	})
	for _, id := range []pgtype.UUID{owner.ID, other.ID} {
		_, err = pool.Exec(ctx, `WITH u AS (INSERT INTO users(id,username) VALUES($1,$2) RETURNING id)
		INSERT INTO team_members(user_id) SELECT id FROM u`, id, id.String())
		require.NoError(t, err)
	}
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO providers(name,config) VALUES($1,'{}') RETURNING id`, name).Scan(&providerID))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO models(provider_id,model_id,name,type) VALUES($1,$2,$2,'chat') RETURNING id`, providerID, name).Scan(&modelID))
	for _, task := range plan.Tasks {
		_, err = pool.Exec(ctx, `INSERT INTO bots(id,owner_user_id,name,chat_model_id) VALUES($1,$2,$3,$4)`, task.BotID, owner.ID, "project-"+task.BotID, modelID)
		require.NoError(t, err)
	}

	_, _, err = service.Create(ctx, other, plan)
	require.ErrorIs(t, err, ErrBotUnavailable)
	brief := Brief{BotID: plan.Tasks[0].BotID, Goal: "Only this goal", Count: 2}
	_, err = service.Propose(ctx, owner, brief, func(_ context.Context, user, model, prompt string) (string, error) {
		require.Equal(t, owner.ID.String(), user)
		require.Equal(t, modelID.String(), model)
		require.Contains(t, prompt, brief.Goal)
		require.NotContains(t, prompt, brief.BotID)
		return "invalid", nil
	})
	require.ErrorIs(t, err, ErrPlanFailed)

	type attempt struct {
		id      string
		created bool
		err     error
	}
	var results [4]attempt
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i].id, results[i].created, results[i].err = service.Create(ctx, owner, plan) })
	}
	wg.Wait()
	winners := 0
	for _, result := range results {
		require.NoError(t, result.err)
		require.Equal(t, results[0].id, result.id)
		if result.created {
			winners++
		}
	}
	require.Equal(t, 1, winners)
	id := db.ParseUUIDOrEmpty(results[0].id)
	project, err := service.Get(ctx, owner, id)
	require.NoError(t, err)
	require.Len(t, project.Tasks, 2)
	require.NotEqual(t, project.Tasks[0].SessionID, project.Tasks[1].SessionID)
	for i, task := range project.Tasks {
		require.Equal(t, StateReady, task.State)
		require.Equal(t, plan.Tasks[i].BotID, task.BotID)
		require.Equal(t, "/data/projects/"+project.ID+"/"+task.Filename, task.Path)
	}
	t.Run("only the last visible answer in the matching run is eligible", func(t *testing.T) {
		task := project.Tasks[0]
		task.RunID = uuid.NewString()
		turn := uuid.NewString()
		insert := func(role string, visible bool, seq int) {
			_, err := pool.Exec(ctx, `INSERT INTO bot_history_messages
                (bot_id, session_id, turn_id, run_id, role, content, turn_visible, turn_position, turn_message_seq)
                VALUES ($1,$2,$3,$4,$5,jsonb_build_object('role',$5::text,'content',$6::text),$7,1,$8)`,
				task.BotID, task.SessionID, turn, task.RunID, role, "\x60\x60\x60mjs\nexport const x = 1\n\x60\x60\x60", visible, seq)
			require.NoError(t, err)
		}
		check := func(input Task, expected bool) {
			reply, err := service.ReplyForMissing(ctx, input)
			require.NoError(t, err)
			if expected {
				require.NotNil(t, reply)
				require.Equal(t, "export const x = 1\n", reply.Content)
			} else {
				require.Nil(t, reply)
			}
		}
		insert("assistant", false, 1)
		check(task, false)
		insert("assistant", true, 2)
		check(task, true)
		otherRun := task
		otherRun.RunID = uuid.NewString()
		check(otherRun, false)
		wrongBot := task
		wrongBot.BotID = project.Tasks[1].BotID
		check(wrongBot, false)
		otherSession := task
		otherSession.SessionID = project.Tasks[1].SessionID
		check(otherSession, false)
		insert("tool", true, 3)
		check(task, false)
	})
	var sessions int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM bot_sessions WHERE created_by_user_id=$1", owner.ID).Scan(&sessions))
	require.Equal(t, 2, sessions)
	plan.Goal = "changed"
	_, _, err = service.Create(ctx, owner, plan)
	require.ErrorIs(t, err, ErrPlanConflict)
	_, err = service.Get(ctx, other, id)
	require.ErrorIs(t, err, pgx.ErrNoRows)
	require.ErrorIs(t, service.Archive(ctx, other, id, true), pgx.ErrNoRows)
	require.NoError(t, service.Archive(ctx, owner, id, true))
	page, err := service.List(ctx, owner, true, pgtype.UUID{})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.True(t, page.Items[0].Archived)

	// A departed owner loses all live details with the grant. A deleted chat
	// must not show up as a ready slot that could be restarted.
	_, err = pool.Exec(ctx, "UPDATE bots SET owner_user_id=$1 WHERE id=$2", other.ID, project.Tasks[0].BotID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "DELETE FROM bot_sessions WHERE id=$1", project.Tasks[1].SessionID)
	require.NoError(t, err)
	project, err = service.Get(ctx, owner, id)
	require.NoError(t, err)
	require.Len(t, project.Tasks, 2)
	for _, task := range project.Tasks {
		require.Equal(t, StateUnavailable, task.State)
		require.Empty(t, task.SessionID)
		require.Empty(t, task.BotID)
		require.Empty(t, task.RunID)
	}
}
