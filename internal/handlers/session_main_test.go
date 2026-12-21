package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/labstack/echo/v4"

	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/bots"
	"github.com/felinics/memoh/internal/channel"
	session "github.com/felinics/memoh/internal/chat/thread"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	dbstore "github.com/felinics/memoh/internal/db/store"
)

const (
	mainTestBotID     = "11111111-1111-1111-1111-111111111111"
	mainTestUserID    = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	mainTestOtherUser = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	mainTestSessionA  = "22222222-2222-2222-2222-000000000001"
	mainTestSessionB  = "22222222-2222-2222-2222-000000000002"
	mainTestSessionC  = "22222222-2222-2222-2222-000000000003"
)

// sessionMainStore is an in-memory bot_sessions table for handler tests. It
// mirrors the main-session partial unique index and the SQL guards closely
// enough to exercise the handler's branches (retry, rollback, conflict).
type sessionMainStore struct {
	bot         sqlc.GetBotByIDRow
	permissions []byte
	rows        map[pgtype.UUID]sqlc.BotSession
	nextID      int

	createCalls  int
	createParams []sqlc.CreateSessionParams
	updateCalls  int
	updateParams []sqlc.UpdateSessionTypeAndMetadataParams
	inTxCalls    int
}

type sessionMainQueries struct {
	dbstore.Queries
	store *sessionMainStore
}

func newSessionMainTestHandler(store *sessionMainStore, role string) *SessionHandler {
	return NewSessionHandler(
		slog.Default(),
		session.NewService(nil, &sessionMainQueries{store: store}, nil),
		nil,
		bots.NewService(nil, &sessionMainQueries{store: store}),
		newTestAdminAccountService(role),
	)
}

func mainTestRow(botID, userID, sessionID, mode string) sqlc.BotSession {
	return sqlc.BotSession{
		ID:              testUUID(sessionID),
		BotID:           testUUID(botID),
		ChannelType:     pgtype.Text{String: "local", Valid: true},
		Type:            mode,
		SessionMode:     mode,
		RuntimeType:     session.RuntimeModel,
		Visibility:      string(session.VisibilityUser),
		CreatedByUserID: testUUID(userID),
		Metadata:        []byte(`{}`),
		RuntimeMetadata: []byte(`{}`),
		CreatedAt:       pgtype.Timestamptz{Time: time.Now(), Valid: true},
		UpdatedAt:       pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
}

func (q *sessionMainQueries) GetBotByID(context.Context, pgtype.UUID) (sqlc.GetBotByIDRow, error) {
	return q.store.bot, nil
}

func (*sessionMainQueries) ListSessionsByBot(context.Context, pgtype.UUID) ([]sqlc.ListSessionsByBotRow, error) {
	return nil, nil
}

func (q *sessionMainQueries) ListBotUserGrantsForUser(context.Context, sqlc.ListBotUserGrantsForUserParams) ([]sqlc.ListBotUserGrantsForUserRow, error) {
	permissions := q.store.permissions
	if permissions == nil {
		permissions = []byte(`["chat"]`)
	}
	return []sqlc.ListBotUserGrantsForUserRow{{Permissions: permissions}}, nil
}

func (q *sessionMainQueries) GetSessionByID(_ context.Context, id pgtype.UUID) (sqlc.BotSession, error) {
	row, ok := q.store.rows[id]
	if !ok {
		return sqlc.BotSession{}, pgx.ErrNoRows
	}
	return row, nil
}

func (q *sessionMainQueries) CreateSession(_ context.Context, arg sqlc.CreateSessionParams) (sqlc.BotSession, error) {
	q.store.createCalls++
	q.store.createParams = append(q.store.createParams, arg)
	if arg.IsMain {
		for _, row := range q.store.rows {
			if row.IsMain && !row.DeletedAt.Valid && row.BotID == arg.BotID && row.CreatedByUserID == arg.CreatedByUserID {
				return sqlc.BotSession{}, pgx.ErrNoRows
			}
		}
	}
	// Inserted rows use their own id range so they never replace a seeded row.
	q.store.nextID++
	visibility := arg.Visibility
	if visibility == "" {
		visibility = string(session.VisibilityUser)
	}
	row := sqlc.BotSession{
		ID:              testUUID(fmt.Sprintf("44444444-4444-4444-4444-%012d", q.store.nextID)),
		BotID:           arg.BotID,
		BotAgentID:      arg.BotAgentID,
		RouteID:         arg.RouteID,
		ChannelType:     arg.ChannelType,
		Type:            arg.Type,
		SessionMode:     arg.SessionMode,
		RuntimeType:     arg.RuntimeType,
		Visibility:      visibility,
		RuntimeMetadata: arg.RuntimeMetadata,
		Title:           arg.Title,
		Metadata:        arg.Metadata,
		ParentSessionID: arg.ParentSessionID,
		CreatedByUserID: arg.CreatedByUserID,
		WorkdirID:       arg.WorkdirID,
		IsMain:          arg.IsMain,
		CreatedAt:       pgtype.Timestamptz{Time: time.Now(), Valid: true},
		UpdatedAt:       pgtype.Timestamptz{Time: time.Now(), Valid: true},
	}
	if q.store.rows == nil {
		q.store.rows = map[pgtype.UUID]sqlc.BotSession{}
	}
	q.store.rows[row.ID] = row
	return row, nil
}

func (q *sessionMainQueries) GetMainSession(_ context.Context, arg sqlc.GetMainSessionParams) (sqlc.BotSession, error) {
	for _, row := range q.store.rows {
		if row.BotID == arg.BotID && row.CreatedByUserID == arg.CreatedByUserID && row.IsMain && !row.DeletedAt.Valid {
			return row, nil
		}
	}
	return sqlc.BotSession{}, pgx.ErrNoRows
}

func (q *sessionMainQueries) ReleaseMainSession(_ context.Context, arg sqlc.ReleaseMainSessionParams) (int64, error) {
	row, ok := q.store.rows[arg.ID]
	if !ok || row.BotID != arg.BotID || row.CreatedByUserID != arg.CreatedByUserID || !row.IsMain || row.DeletedAt.Valid {
		return 0, nil
	}
	row.IsMain = false
	q.store.rows[arg.ID] = row
	return 1, nil
}

func (q *sessionMainQueries) SelectMainSession(_ context.Context, arg sqlc.SelectMainSessionParams) (sqlc.BotSession, error) {
	row, ok := q.store.rows[arg.ID]
	if !ok || row.DeletedAt.Valid || row.BotID != arg.BotID || row.CreatedByUserID != arg.CreatedByUserID ||
		row.RouteID.Valid || row.ParentSessionID.Valid || row.Visibility != string(session.VisibilityUser) {
		return sqlc.BotSession{}, pgx.ErrNoRows
	}
	channelType := ""
	if row.ChannelType.Valid {
		channelType = row.ChannelType.String
	}
	switch channelType {
	case "", "local", "web", "cli":
	default:
		return sqlc.BotSession{}, pgx.ErrNoRows
	}
	if row.SessionMode != session.TypeChat && row.SessionMode != session.TypeDiscuss {
		return sqlc.BotSession{}, pgx.ErrNoRows
	}
	for id, other := range q.store.rows {
		if id != arg.ID && other.BotID == arg.BotID && other.CreatedByUserID == arg.CreatedByUserID && other.IsMain && !other.DeletedAt.Valid {
			return sqlc.BotSession{}, &pgconn.PgError{Code: "23505", ConstraintName: "idx_bot_sessions_main"}
		}
	}
	row.IsMain = true
	q.store.rows[arg.ID] = row
	return row, nil
}

func (q *sessionMainQueries) UpdateSessionTypeAndMetadata(_ context.Context, arg sqlc.UpdateSessionTypeAndMetadataParams) (sqlc.BotSession, error) {
	q.store.updateCalls++
	q.store.updateParams = append(q.store.updateParams, arg)
	row, ok := q.store.rows[arg.ID]
	if !ok || row.DeletedAt.Valid || (row.IsMain && arg.SessionMode != session.TypeChat && arg.SessionMode != session.TypeDiscuss) {
		return sqlc.BotSession{}, pgx.ErrNoRows
	}
	row.Type = arg.Type
	row.SessionMode = arg.SessionMode
	row.RuntimeType = arg.RuntimeType
	row.BotAgentID = arg.BotAgentID
	row.RuntimeMetadata = arg.RuntimeMetadata
	row.Metadata = arg.Metadata
	q.store.rows[arg.ID] = row
	return row, nil
}

func (*sessionMainQueries) SupportsTransactions() bool { return true }

func (q *sessionMainQueries) InTx(_ context.Context, fn func(dbstore.Queries) error) error {
	q.store.inTxCalls++
	backup := maps.Clone(q.store.rows)
	if err := fn(q); err != nil {
		q.store.rows = backup
		return err
	}
	return nil
}

func callSelectMainSession(handler *SessionHandler, botID, sessionID, previousID, userID string) (*httptest.ResponseRecorder, error) {
	e := echo.New()
	target := "/bots/" + botID + "/sessions/" + sessionID + "/main"
	if previousID != "" {
		target += "?previous_id=" + url.QueryEscape(previousID)
	}
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPut, target, nil)
	rec := httptest.NewRecorder()
	ctx := testAuthContext(e, req, rec, userID)
	ctx.SetPath("/bots/:bot_id/sessions/:session_id/main")
	ctx.SetParamNames("bot_id", "session_id")
	ctx.SetParamValues(botID, sessionID)
	return rec, handler.SelectMainSession(ctx)
}

func TestCreateSessionForwardsIsMainAndMarksChatEntry(t *testing.T) {
	store := &sessionMainStore{bot: testBotRow(mainTestBotID, map[string]any{})}
	handler := newSessionMainTestHandler(store, "admin")

	if err := callCreateSession(handler, mainTestBotID, `{"is_main":true,"title":"main"}`); err != nil {
		t.Fatalf("CreateSession(main) error = %v", err)
	}
	if len(store.createParams) != 1 {
		t.Fatalf("CreateSession calls = %d, want 1", len(store.createParams))
	}
	mainParams := store.createParams[0]
	if !mainParams.IsMain {
		t.Fatal("CreateSession did not forward is_main")
	}
	var metadata map[string]any
	if err := json.Unmarshal(mainParams.Metadata, &metadata); err != nil {
		t.Fatalf("decode main metadata: %v", err)
	}
	if metadata["chat_entry"] != "bot" {
		t.Fatalf("main chat_entry = %#v, want bot", metadata["chat_entry"])
	}

	if err := callCreateSession(handler, mainTestBotID, `{"title":"plain"}`); err != nil {
		t.Fatalf("CreateSession(plain) error = %v", err)
	}
	plainParams := store.createParams[1]
	if plainParams.IsMain {
		t.Fatal("plain CreateSession marked the session as main")
	}
	if err := json.Unmarshal(plainParams.Metadata, &metadata); err != nil {
		t.Fatalf("decode plain metadata: %v", err)
	}
	if metadata["chat_entry"] != "new" {
		t.Fatalf("plain chat_entry = %#v, want new", metadata["chat_entry"])
	}
}

func TestCreateSessionRejectsInvalidIsMain(t *testing.T) {
	store := &sessionMainStore{bot: testBotRow(mainTestBotID, map[string]any{})}
	handler := newSessionMainTestHandler(store, "admin")

	err := callCreateSession(handler, mainTestBotID, `{"is_main":true,"channel_type":"telegram","title":"bad"}`)
	requireFieldError(t, err, apperror.CodeRequestFieldInvalid, "is_main")
	if store.createCalls != 0 {
		t.Fatalf("CreateSession inserts = %d, want 0 for an invalid is_main", store.createCalls)
	}
}

func TestCreateSessionMainConflictAnswersSessionMainConflict(t *testing.T) {
	existing := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionA, session.TypeDiscuss)
	existing.IsMain = true
	store := &sessionMainStore{
		bot:  testBotRow(mainTestBotID, map[string]any{}),
		rows: map[pgtype.UUID]sqlc.BotSession{existing.ID: existing},
	}
	handler := newSessionMainTestHandler(store, "admin")

	err := callCreateSession(handler, mainTestBotID, `{"is_main":true,"title":"chat main"}`)
	if got := apperror.CodeOf(err); got != apperror.CodeSessionMainConflict {
		t.Fatalf("CreateSession conflict code = %q (err %v), want %s", got, err, apperror.CodeSessionMainConflict)
	}
	if len(store.rows) != 1 || !store.rows[existing.ID].IsMain {
		t.Fatalf("conflicting main create changed sessions: %#v", store.rows)
	}
}

func TestCreateSessionReleasesInaccessibleMainAndRetries(t *testing.T) {
	existing := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionA, session.TypeDiscuss)
	existing.IsMain = true
	store := &sessionMainStore{
		bot:         testBotRow(mainTestBotID, map[string]any{}),
		permissions: []byte(`["chat"]`),
		rows:        map[pgtype.UUID]sqlc.BotSession{existing.ID: existing},
	}
	handler := newSessionMainTestHandler(store, "user")

	if err := callCreateSession(handler, mainTestBotID, `{"is_main":true,"title":"fresh main"}`); err != nil {
		t.Fatalf("CreateSession with inaccessible main error = %v", err)
	}
	if store.rows[existing.ID].IsMain {
		t.Fatal("inaccessible main was not released")
	}
	var mainRow sqlc.BotSession
	mainCount := 0
	for _, row := range store.rows {
		if row.IsMain {
			mainRow = row
			mainCount++
		}
	}
	if mainCount != 1 || mainRow.ID == existing.ID {
		t.Fatalf("main rows after retry = %d, want one new main", mainCount)
	}
	if mainRow.SessionMode != session.TypeChat || mainRow.CreatedByUserID != testUUID(mainTestUserID) {
		t.Fatalf("new main = mode %q user %s", mainRow.SessionMode, mainRow.CreatedByUserID.String())
	}
	var metadata map[string]any
	if err := json.Unmarshal(mainRow.Metadata, &metadata); err != nil {
		t.Fatalf("decode new main metadata: %v", err)
	}
	if metadata["chat_entry"] != "bot" {
		t.Fatalf("new main chat_entry = %#v, want bot", metadata["chat_entry"])
	}
}

func TestListSessionsReportsMainSessionID(t *testing.T) {
	mainSessionRow := func(isMain bool) sqlc.ListSessionsByBotPagedRow {
		row := pagedRow(mainTestSessionA, time.Now())
		row.IsMain = isMain
		row.CreatedByUserID = testUUID(mainTestUserID)
		return row
	}

	t.Run("from first page item", func(t *testing.T) {
		queries := &sessionListQueries{
			bot:       testBotRow(mainTestBotID, nil),
			pagedRows: []sqlc.ListSessionsByBotPagedRow{mainSessionRow(true)},
		}
		handler := newListSessionHandler(t, queries)
		rec, err := callListSessions(handler, mainTestBotID, "")
		if err != nil {
			t.Fatalf("ListSessions() error = %v", err)
		}
		resp := decodeListResponse(t, rec)
		if resp.MainSessionID != mainTestSessionA {
			t.Fatalf("main_session_id = %q, want %q", resp.MainSessionID, mainTestSessionA)
		}
		if strings.Contains(rec.Body.String(), `"is_main"`) {
			t.Fatalf("per-session response must not expose is_main: %s", rec.Body.String())
		}
	})

	t.Run("falls back when main is on a later page", func(t *testing.T) {
		now := time.Now()
		mainRow := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionA, session.TypeChat)
		mainRow.IsMain = true
		queries := &sessionListQueries{
			bot: testBotRow(mainTestBotID, nil),
			pagedRows: []sqlc.ListSessionsByBotPagedRow{
				pagedRow(mainTestSessionB, now),
				pagedRow(mainTestSessionC, now.Add(-time.Minute)),
			},
			mainSession: &mainRow,
		}
		handler := newListSessionHandler(t, queries)
		rec, err := callListSessions(handler, mainTestBotID, "limit=1")
		if err != nil {
			t.Fatalf("ListSessions() error = %v", err)
		}
		resp := decodeListResponse(t, rec)
		if resp.MainSessionID != mainTestSessionA {
			t.Fatalf("main_session_id = %q, want quiet main %q", resp.MainSessionID, mainTestSessionA)
		}
		if len(resp.Items) != 1 || resp.NextCursor == "" {
			t.Fatalf("page = %d items, cursor %q; want one item and a next cursor", len(resp.Items), resp.NextCursor)
		}
	})

	t.Run("empty when no main exists", func(t *testing.T) {
		now := time.Now()
		queries := &sessionListQueries{
			bot: testBotRow(mainTestBotID, nil),
			pagedRows: []sqlc.ListSessionsByBotPagedRow{
				pagedRow(mainTestSessionB, now),
				pagedRow(mainTestSessionC, now.Add(-time.Minute)),
			},
		}
		handler := newListSessionHandler(t, queries)
		rec, err := callListSessions(handler, mainTestBotID, "limit=1")
		if err != nil {
			t.Fatalf("ListSessions() error = %v", err)
		}
		resp := decodeListResponse(t, rec)
		if resp.MainSessionID != "" {
			t.Fatalf("main_session_id = %q, want empty", resp.MainSessionID)
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("decode raw response: %v", err)
		}
		if _, ok := raw["main_session_id"]; !ok {
			t.Fatalf("response omits main_session_id: %s", rec.Body.String())
		}
	})

	t.Run("omitted for cursor, explicit types, and workdir filters", func(t *testing.T) {
		mainRow := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionA, session.TypeChat)
		mainRow.IsMain = true
		cursor := encodeSessionCursor(session.Cursor{UpdatedAt: time.Now(), ID: mainTestSessionB})
		cases := []struct {
			name     string
			rawQuery string
		}{
			{name: "cursor", rawQuery: "cursor=" + url.QueryEscape(cursor)},
			{name: "explicit types", rawQuery: "types=chat"},
			{name: "workdir none", rawQuery: "workdir_id=none"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				queries := &sessionListQueries{
					bot:         testBotRow(mainTestBotID, nil),
					pagedRows:   []sqlc.ListSessionsByBotPagedRow{mainSessionRow(true)},
					mainSession: &mainRow,
				}
				handler := newListSessionHandler(t, queries)
				rec, err := callListSessions(handler, mainTestBotID, tc.rawQuery)
				if err != nil {
					t.Fatalf("ListSessions(%s) error = %v", tc.rawQuery, err)
				}
				resp := decodeListResponse(t, rec)
				if resp.MainSessionID != "" {
					t.Fatalf("main_session_id = %q for %s, want empty", resp.MainSessionID, tc.rawQuery)
				}
			})
		}
	})
}

func TestSelectMainSessionSelectsAndSwitches(t *testing.T) {
	a := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionA, session.TypeChat)
	b := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionB, session.TypeChat)
	store := &sessionMainStore{
		bot:  testBotRow(mainTestBotID, map[string]any{}),
		rows: map[pgtype.UUID]sqlc.BotSession{a.ID: a, b.ID: b},
	}
	handler := newSessionMainTestHandler(store, "admin")

	rec, err := callSelectMainSession(handler, mainTestBotID, mainTestSessionA, "", mainTestUserID)
	if err != nil {
		t.Fatalf("SelectMainSession() error = %v", err)
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNoContent)
	}
	if !store.rows[a.ID].IsMain || store.rows[b.ID].IsMain {
		t.Fatalf("after select: a.main=%v b.main=%v, want true/false", store.rows[a.ID].IsMain, store.rows[b.ID].IsMain)
	}
	if store.inTxCalls != 1 {
		t.Fatalf("transaction calls = %d, want 1", store.inTxCalls)
	}

	// Selecting the current main is a no-op and does not open a transaction.
	rec, err = callSelectMainSession(handler, mainTestBotID, mainTestSessionA, "", mainTestUserID)
	if err != nil || rec.Code != http.StatusNoContent {
		t.Fatalf("reselect main = %d (err %v), want 204", rec.Code, err)
	}
	if store.inTxCalls != 1 {
		t.Fatalf("reselect opened transaction: calls = %d, want 1", store.inTxCalls)
	}

	rec, err = callSelectMainSession(handler, mainTestBotID, mainTestSessionB, mainTestSessionA, mainTestUserID)
	if err != nil || rec.Code != http.StatusNoContent {
		t.Fatalf("switch main = %d (err %v), want 204", rec.Code, err)
	}
	if store.rows[a.ID].IsMain || !store.rows[b.ID].IsMain {
		t.Fatalf("after switch: a.main=%v b.main=%v, want false/true", store.rows[a.ID].IsMain, store.rows[b.ID].IsMain)
	}
}

func TestSelectMainSessionConflictAndRollback(t *testing.T) {
	a := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionA, session.TypeChat)
	b := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionB, session.TypeChat)
	b.IsMain = true
	c := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionC, session.TypeChat)
	telegram := mainTestRow(mainTestBotID, mainTestUserID, "22222222-2222-2222-2222-000000000004", session.TypeChat)
	telegram.ChannelType = pgtype.Text{String: "telegram", Valid: true}
	store := &sessionMainStore{
		bot: testBotRow(mainTestBotID, map[string]any{}),
		rows: map[pgtype.UUID]sqlc.BotSession{
			a.ID: a, b.ID: b, c.ID: c, telegram.ID: telegram,
		},
	}
	handler := newSessionMainTestHandler(store, "admin")

	// Stale previous id: the caller saw A as main, but B is main now.
	_, err := callSelectMainSession(handler, mainTestBotID, mainTestSessionC, mainTestSessionA, mainTestUserID)
	if got := apperror.CodeOf(err); got != apperror.CodeSessionMainConflict {
		t.Fatalf("stale previous select code = %q (err %v), want %s", got, err, apperror.CodeSessionMainConflict)
	}
	if !store.rows[b.ID].IsMain || store.rows[c.ID].IsMain {
		t.Fatalf("stale previous select changed state: b.main=%v c.main=%v", store.rows[b.ID].IsMain, store.rows[c.ID].IsMain)
	}

	// Selecting without naming the current main conflicts with the active binding.
	_, err = callSelectMainSession(handler, mainTestBotID, mainTestSessionC, "", mainTestUserID)
	if got := apperror.CodeOf(err); got != apperror.CodeSessionMainConflict {
		t.Fatalf("unqualified select code = %q (err %v), want %s", got, err, apperror.CodeSessionMainConflict)
	}
	if !store.rows[b.ID].IsMain {
		t.Fatal("unqualified select released the active main")
	}

	// Releasing B and then failing to select an ineligible target rolls back.
	_, err = callSelectMainSession(handler, mainTestBotID, telegram.ID.String(), mainTestSessionB, mainTestUserID)
	if got := apperror.CodeOf(err); got != apperror.CodeSessionMainConflict {
		t.Fatalf("ineligible target select code = %q (err %v), want %s", got, err, apperror.CodeSessionMainConflict)
	}
	if !store.rows[b.ID].IsMain || store.rows[telegram.ID].IsMain {
		t.Fatalf("failed switch did not roll back: b.main=%v telegram.main=%v", store.rows[b.ID].IsMain, store.rows[telegram.ID].IsMain)
	}
}

func TestSelectMainSessionOtherUsersSessionIsNotFound(t *testing.T) {
	row := mainTestRow(mainTestBotID, mainTestOtherUser, mainTestSessionA, session.TypeChat)
	store := &sessionMainStore{
		bot:  testBotRow(mainTestBotID, map[string]any{}),
		rows: map[pgtype.UUID]sqlc.BotSession{row.ID: row},
	}
	handler := newSessionMainTestHandler(store, "admin")

	_, err := callSelectMainSession(handler, mainTestBotID, mainTestSessionA, "", mainTestUserID)
	if got := apperror.CodeOf(err); got != apperror.CodeSessionNotFound {
		t.Fatalf("select other user's session code = %q (err %v), want %s", got, err, apperror.CodeSessionNotFound)
	}
	if store.inTxCalls != 0 {
		t.Fatalf("other user's session reached selection: tx calls = %d", store.inTxCalls)
	}
}

func TestSelectMainSessionReleasesInaccessibleMain(t *testing.T) {
	a := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionA, session.TypeDiscuss)
	a.IsMain = true
	b := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionB, session.TypeChat)
	store := &sessionMainStore{
		bot:         testBotRow(mainTestBotID, map[string]any{}),
		permissions: []byte(`["chat"]`),
		rows:        map[pgtype.UUID]sqlc.BotSession{a.ID: a, b.ID: b},
	}
	handler := newSessionMainTestHandler(store, "user")

	rec, err := callSelectMainSession(handler, mainTestBotID, mainTestSessionB, "", mainTestUserID)
	if err != nil || rec.Code != http.StatusNoContent {
		t.Fatalf("select over inaccessible main = %d (err %v), want 204", rec.Code, err)
	}
	if store.rows[a.ID].IsMain || !store.rows[b.ID].IsMain {
		t.Fatalf("after release retry: a.main=%v b.main=%v, want false/true", store.rows[a.ID].IsMain, store.rows[b.ID].IsMain)
	}
}

func TestLocalChannelCreateWSChatSessionMain(t *testing.T) {
	t.Run("forwards is_main", func(t *testing.T) {
		store := &sessionMainStore{bot: testBotRow(mainTestBotID, map[string]any{})}
		queries := &sessionMainQueries{store: store}
		handler := &LocalChannelHandler{
			channelType:    channel.ChannelTypeLocal,
			sessionService: session.NewService(nil, queries, nil),
		}
		thread, err := handler.createWSChatSession(context.Background(), mainTestBotID, mainTestUserID, wsClientMessage{IsMain: true})
		if err != nil {
			t.Fatalf("createWSChatSession() error = %v", err)
		}
		if !thread.IsMain {
			t.Fatalf("created WS thread is_main = false")
		}
		params := store.createParams[0]
		if !params.IsMain {
			t.Fatal("createWSChatSession did not forward is_main")
		}
		var metadata map[string]any
		if err := json.Unmarshal(params.Metadata, &metadata); err != nil {
			t.Fatalf("decode metadata: %v", err)
		}
		if metadata["chat_entry"] != "bot" {
			t.Fatalf("WS main chat_entry = %#v, want bot", metadata["chat_entry"])
		}
	})

	t.Run("releases inaccessible main and retries", func(t *testing.T) {
		existing := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionA, session.TypeDiscuss)
		existing.IsMain = true
		store := &sessionMainStore{
			bot:         testBotRow(mainTestBotID, map[string]any{}),
			permissions: []byte(`["chat"]`),
			rows:        map[pgtype.UUID]sqlc.BotSession{existing.ID: existing},
		}
		queries := &sessionMainQueries{store: store}
		handler := &LocalChannelHandler{
			channelType:    channel.ChannelTypeLocal,
			sessionService: session.NewService(nil, queries, nil),
			botService:     bots.NewService(nil, queries),
			accountService: newTestAdminAccountService("user"),
		}
		thread, err := handler.createWSChatSession(context.Background(), mainTestBotID, mainTestUserID, wsClientMessage{IsMain: true})
		if err != nil {
			t.Fatalf("createWSChatSession() error = %v", err)
		}
		if !thread.IsMain || thread.ID == existing.ID.String() {
			t.Fatalf("retried WS main = %q (is_main %v), want a fresh main session", thread.ID, thread.IsMain)
		}
		if store.rows[existing.ID].IsMain {
			t.Fatal("WS path did not release the inaccessible main")
		}
	})

	t.Run("conflict maps to session.main_conflict", func(t *testing.T) {
		existing := mainTestRow(mainTestBotID, mainTestUserID, mainTestSessionA, session.TypeDiscuss)
		existing.IsMain = true
		store := &sessionMainStore{
			bot:  testBotRow(mainTestBotID, map[string]any{}),
			rows: map[pgtype.UUID]sqlc.BotSession{existing.ID: existing},
		}
		queries := &sessionMainQueries{store: store}
		handler := &LocalChannelHandler{
			channelType:    channel.ChannelTypeLocal,
			sessionService: session.NewService(nil, queries, nil),
			botService:     bots.NewService(nil, queries),
			accountService: newTestAdminAccountService("admin"),
		}
		_, err := handler.createWSChatSession(context.Background(), mainTestBotID, mainTestUserID, wsClientMessage{IsMain: true})
		if got := apperror.CodeOf(err); got != apperror.CodeSessionMainConflict {
			t.Fatalf("WS main conflict code = %q (err %v), want %s", got, err, apperror.CodeSessionMainConflict)
		}
	})
}

func TestUpdateSessionRejectsMainModeChange(t *testing.T) {
	queries := &sessionUpdateQueries{
		bot: testBotRow(mainTestBotID, map[string]any{}),
		session: sqlc.BotSession{
			ID:              testUUID(mainTestSessionA),
			BotID:           testUUID(mainTestBotID),
			Type:            session.TypeChat,
			SessionMode:     session.TypeChat,
			RuntimeType:     session.RuntimeModel,
			Visibility:      string(session.VisibilityUser),
			CreatedByUserID: testUUID(mainTestUserID),
			IsMain:          true,
			Metadata:        []byte(`{}`),
			RuntimeMetadata: []byte(`{}`),
		},
	}
	handler := NewSessionHandler(
		slog.Default(),
		newThreadServiceForTest(queries),
		&recordingRuntimeResets{},
		bots.NewService(nil, queries),
		newTestAdminAccountService("admin"),
	)

	_, err := callUpdateSessionAs(handler, mainTestBotID, mainTestSessionA, mainTestUserID, `{"session_mode":"schedule"}`)
	requireFieldError(t, err, apperror.CodeRequestFieldInvalid, "session_mode")
	if queries.updateCalled {
		t.Fatal("UpdateSession wrote a main session's mode change to schedule")
	}

	rec, err := callUpdateSessionAs(handler, mainTestBotID, mainTestSessionA, mainTestUserID, `{"session_mode":"discuss"}`)
	if err != nil {
		t.Fatalf("UpdateSession(main to discuss) error = %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("UpdateSession(main to discuss) status = %d, want 200", rec.Code)
	}
	if !queries.updateCalled || queries.updateParams.SessionMode != session.TypeDiscuss {
		t.Fatalf("UpdateSession main discuss update = called %v mode %q", queries.updateCalled, queries.updateParams.SessionMode)
	}
}
