package store

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"strings"
	"testing"
	"unicode/utf8"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
)

func TestSessionSQLCompiler(t *testing.T) {
	t.Parallel()
	for _, example := range sqlExamples {
		if _, _, ok := compileSelect(example); !ok {
			t.Errorf("schema example rejected: %s", example)
		}
	}
	q, args, ok := compileSelect(`/* comment */ SeLeCt count(*) FROM sessions WHERE title = 'a''; DELETE FROM secrets;--' LIMIT 9000; -- ok`)
	if !ok || q != `select pg_catalog.count( * ) from public.agent_sql_sessions AS "sessions" where "title" = $1 LIMIT 1001` ||
		len(args) != 1 || args[0] != "a'; DELETE FROM secrets;--" {
		t.Fatalf("compiled statement: %s %#v", q, args)
	}
}

func TestSessionSQLRejectBeforePool(t *testing.T) {
	t.Parallel()
	tx := dbtest.NewFakeTransactor()
	for _, input := range []string{
		"SELECT 1; SELECT 2", "SELECT 1; /*x*/ DROP TABLE sessions", "DELETE FROM sessions",
		"WITH s AS (UPDATE sessions SET title='x' RETURNING *) SELECT * FROM s",
		"WITH s AS (SELECT 1) INSERT INTO sessions SELECT * FROM s",
		"WITH RECURSIVE s AS (SELECT * FROM s) SELECT * FROM s", "SELECT * INTO t FROM commits",
		"SELECT * FROM sessions FOR UPDATE", "SELECT * FROM sessions UNION SELECT * FROM pg_authid",
		"SELECT * FROM agent_sessions", "SELECT * FROM public.agent_sql_owned", "SELECT * FROM llm_providers",
		"SELECT * FROM pg_catalog.pg_user", "SELECT * FROM information_schema.tables", "SELECT * FROM pg_class",
		"SELECT * FROM sessions, iam_users", "SELECT * FROM (SELECT * FROM agent_session_commits) c",
		"WITH x AS (SELECT * FROM iam_users) SELECT * FROM x", "SELECT * FROM sessions JOIN iam_users u ON true",
		"SELECT set_config('app.actor_id','x',true)", "SELECT pg_catalog.pg_sleep(3)", "SELECT pg_read_file('x')",
		`SELECT "current_setting"('app.tenant_id')`, "SELECT 'x'::regclass", "SELECT * FROM pg_sleep(10)",
		"SELECT pg_advisory_lock(1)", "SELECT 1 ORDER BY 1 USING OPERATOR(public.>)", "SELECT $1",
		"SELECT 'x\x00'", "SELECT '\xff'", "SELECT 1 /*", "SELECT 1;--\rSELECT 2", "SELECT 1 LIMIT -1",
		strings.Repeat(" ", maxSQLBytes) + "SELECT 1",
	} {
		data, err := SessionSQL(t.Context(), tx, uuid.NewV7(), uuid.NewV7(), false, input)
		if err != nil || !bytes.Contains(data, []byte(`"error"`)) {
			t.Fatalf("not rejected: %s (%s %v)", input, data, err)
		}
	}
	if len(tx.ReadCalls)+len(tx.WriteCalls) != 0 {
		t.Fatal("unsafe query reached database")
	}
}

func TestSessionSQLCellsAndDiagnostics(t *testing.T) {
	t.Parallel()
	raw := []byte(strings.Repeat("界", maxSQLCell))
	s, ok := sqlCell(raw, pgtype.TextOID).(string)
	if !ok || !utf8.ValidString(s) || len(s) != 8190 {
		t.Fatalf("clipped UTF-8: %d bytes", len(s))
	}
	data, err := json.Marshal([]any{
		sqlCell(nil, pgtype.TextOID), sqlCell([]byte("t"), pgtype.BoolOID),
		sqlCell([]byte("9007199254740993"), pgtype.Int8OID), sqlCell([]byte(`{"type":"x"}`), pgtype.JSONBOID),
	})
	if err != nil || string(data) != `[null,true,9007199254740993,{"type":"x"}]` {
		t.Fatalf("cells: %s %v", data, err)
	}
	for _, failure := range []error{context.DeadlineExceeded, &pgconn.PgError{Code: pgerrcode.QueryCanceled, Message: "private"}} {
		tx := dbtest.NewFakeTransactor()
		tx.InjectError = failure
		data, err = SessionSQL(t.Context(), tx, uuid.NewV7(), uuid.NewV7(), false, "SELECT 1")
		if err != nil || !bytes.Contains(data, []byte("TIMEOUT")) || bytes.Contains(data, []byte("private")) {
			t.Fatalf("diagnostic: %s %v", data, err)
		}
	}
}
