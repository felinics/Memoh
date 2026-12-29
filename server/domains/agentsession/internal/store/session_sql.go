package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/raw"
)

const (
	sqlPosition = "conversation_id uuid,commit_index bigint,part_index integer,created_at timestamptz,"
	sqlTimeout  = time.Second
	// Leave space for framing and the terminal's final newline.
	sqlResultBytes = 56 << 10
)

var sqlRelations = map[string]map[string]string{
	"sessions": sqlColumns("conversation_id uuid,title text,archived_at timestamptz,created_at timestamptz,updated_at timestamptz," +
		"turn_open boolean,turn_clock bigint,revert_clock bigint,waiting boolean,provider_id text,protocol text,model text," +
		"reasoning_effort text,service_tier text,workspace_id text,working_directory text"),
	"commits":  sqlColumns(sqlPosition + "commit_type text,payload jsonb,preview text"),
	"timeline": sqlColumns(sqlPosition + "commit_type text,preview text,tool text,is_error boolean,error_kind text,abort_reason text"),
	"usage": sqlColumns(sqlPosition + "provider_id text,model text,input_tokens bigint,output_tokens bigint,cached_tokens bigint," +
		"cache_creation_tokens bigint,reasoning_tokens bigint,total_tokens bigint,duration_ms bigint,ttft_ms bigint,retries integer"),
	"schedules": sqlColumns("conversation_id uuid,schedule_id uuid,description text"),
	"asks":      sqlColumns(sqlPosition + "ask_id bigint,status text,source text,delivery_mode text"),
}

var sqlExamples = []string{
	"SELECT conversation_id, title, model, workspace_id FROM sessions WHERE archived_at IS NULL ORDER BY updated_at DESC LIMIT 30",
	"SELECT conversation_id, commit_index, part_index, preview, error_kind FROM timeline ORDER BY created_at DESC LIMIT 50",
	"SELECT payload->>'tool' AS tool, payload->>'exit_code' AS exit_code FROM commits WHERE commit_type = 'Work.CompletedTool'",
	"WITH totals AS (SELECT conversation_id, sum(total_tokens) AS tokens FROM usage GROUP BY conversation_id) SELECT s.title, t.tokens FROM sessions s JOIN totals t ON t.conversation_id = s.conversation_id",
	"SELECT conversation_id, ask_id, status FROM asks ORDER BY created_at DESC LIMIT 30",
}

var (
	sqlSlots    = make(chan struct{}, 8)
	errSQLScope = errors.New("invalid query scope")
	errSQLSize  = errors.New("result too wide")
)

type sqlResult struct {
	Columns        []string         `json:"columns"`
	Rows           []jsontext.Value `json:"rows"`
	Elapsed        int64            `json:"elapsed_ms"`
	Truncated      bool             `json:"truncated"`
	TruncatedCells int              `json:"truncated_cells"`
}

func sqlColumns(spec string) map[string]string {
	columns := make(map[string]string)
	for pair := range strings.SplitSeq(spec, ",") {
		name, typ, _ := strings.Cut(pair, " ")
		columns[name] = typ
	}
	return columns
}

func sqlSchema() ([]byte, error) {
	return json.Marshal(map[string]any{
		"engine": "postgresql", "query_model_version": 1, "relations": sqlRelations,
		"functions": sqlFunctions, "examples": sqlExamples,
		"limits": map[string]any{
			"input_bytes": maxSQLBytes, "rows": maxSQLRows, "cell_bytes": maxSQLCell,
			"result_bytes": sqlResultBytes, "statement_ms": sqlTimeout.Milliseconds(),
		},
		"payload_paths": []string{
			"$.type", "$.tool", "$.instance_id", "$.settlement", "$.is_error", "$.phase",
			"$.exit_code", "$.execution_id", "$.status", "$.error_kind", "$.abort_reason", "$.schedule_id", "$.ask_id", "$.pending_count",
		},
		"notes": "SELECT subset with optional nonrecursive WITH. Join on conversation_id. Asks are historical snapshots. Payloads contain public fields only. Oversized cells become UTF-8 prefixes.",
	}, json.Deterministic(true))
}

func sqlFailure(start time.Time, code, message string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"elapsed_ms": time.Since(start).Milliseconds(),
		"error":      map[string]string{"code": code, "message": message},
	})
}

// SessionSQL owns the entire read transaction. A caller cannot supply a write
// token or execute another statement after the actor is bound.
func SessionSQL(ctx context.Context, pool db.TenantTransactor, tenant, actor uuid.UUID, schema bool, query string) ([]byte, error) {
	start := time.Now()
	if tenant == uuid.Nil() || actor == uuid.Nil() {
		return nil, errSQLScope
	}
	if schema && query == "" {
		return sqlSchema()
	}
	if schema || len(query) > maxSQLBytes || strings.TrimSpace(query) == "" {
		return sqlFailure(start, "INVALID_INPUT", "Pass --schema or one query up to 65536 bytes.")
	}
	select {
	case sqlSlots <- struct{}{}:
		defer func() { <-sqlSlots }()
	default:
		return sqlFailure(start, "UNAVAILABLE", "Query capacity exhausted.")
	}
	stmt, args, ok := compileSelect(query)
	if !ok {
		return sqlFailure(start, "DENIED", "Expected one supported SELECT. See --schema.")
	}
	if pool == nil {
		return sqlFailure(start, "UNAVAILABLE", "Session storage unavailable.")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*sqlTimeout)
	defer cancel()
	var result sqlResult
	opts := &db.TxOptions{IsoLevel: db.IsoRepeatableRead, StatementTimeout: sqlTimeout, DisableRetry: true}
	err := db.WithinTenantReadOpts(ctx, pool, tenant, opts, func(ctx context.Context, r db.Reader) error {
		conn := raw.UnwrapReader(r)
		if err := bindSQLActor(ctx, conn, tenant, actor); err != nil {
			return err
		}
		rows, err := conn.Query(ctx, stmt, append([]any{pgx.QueryExecModeExec}, args...)...)
		if err != nil {
			return err
		}
		return result.read(rows)
	})
	if err != nil {
		return sqlDiagnostic(start, err)
	}
	result.Elapsed = time.Since(start).Milliseconds()
	return json.Marshal(result)
}

func bindSQLActor(ctx context.Context, conn raw.DBTX, tenant, actor uuid.UUID) error {
	const guard = `SELECT pg_catalog.current_setting('transaction_read_only') = 'on'
		AND pg_catalog.current_setting('app.tenant_id') = $1
		AND pg_catalog.set_config('app.actor_id', $2, true) = $2
		AND pg_catalog.set_config('statement_timeout', '1s', true) IS NOT NULL
		AND pg_catalog.set_config('lock_timeout', '250ms', true) IS NOT NULL
		AND pg_catalog.row_security_active('public.agent_sessions'::regclass)
		AND pg_catalog.row_security_active('public.agent_session_commits'::regclass)
		AND pg_catalog.row_security_active('public.agent_session_schedules'::regclass)`
	var scoped bool
	if err := conn.QueryRow(ctx, guard, tenant.String(), actor.String()).Scan(&scoped); err != nil {
		return err
	}
	if !scoped {
		return errSQLScope
	}
	return nil
}

func sqlDiagnostic(start time.Time, err error) ([]byte, error) {
	switch {
	case errors.Is(err, context.DeadlineExceeded), isPGCode(err, pgerrcode.QueryCanceled, pgerrcode.LockNotAvailable):
		return sqlFailure(start, "TIMEOUT", "Query deadline exceeded.")
	case errors.Is(err, errSQLScope), isPGCode(err, pgerrcode.InsufficientPrivilege, pgerrcode.ReadOnlySQLTransaction):
		return sqlFailure(start, "DENIED", "Query scope denied.")
	case errors.Is(err, errSQLSize):
		return sqlFailure(start, "VALUE_TOO_LARGE", "Reduce the number or size of selected columns.")
	default:
		return sqlFailure(start, "QUERY_FAILED", "Could not execute query. Check columns and types against --schema.")
	}
}

func (r *sqlResult) read(rows pgx.Rows) error {
	defer rows.Close()
	if len(rows.FieldDescriptions()) > 64 {
		return errSQLSize
	}
	for _, f := range rows.FieldDescriptions() {
		r.Columns = append(r.Columns, f.Name)
	}
	framing, err := json.Marshal(r.Columns)
	if err != nil || len(framing) > sqlResultBytes-256 {
		return errSQLSize
	}
	remaining := sqlResultBytes - len(framing) - 256
	for rows.Next() {
		if len(r.Rows) == maxSQLRows {
			r.Truncated = true
			break
		}
		row, clipped, err := sqlRow(rows)
		if err != nil {
			return err
		}
		remaining -= len(row) + 1
		if remaining < 0 {
			if len(r.Rows) == 0 {
				return errSQLSize
			}
			r.Truncated = true
			break
		}
		r.TruncatedCells += clipped
		r.Truncated = r.Truncated || clipped != 0
		r.Rows = append(r.Rows, row)
	}
	rows.Close()
	return rows.Err()
}

func sqlRow(rows pgx.Rows) ([]byte, int, error) {
	cells := make([]any, len(rows.FieldDescriptions()))
	clipped := 0
	for i, raw := range rows.RawValues() {
		if len(raw) > maxSQLCell {
			clipped++
		}
		cells[i] = sqlCell(raw, rows.FieldDescriptions()[i].DataTypeOID)
	}
	row, err := json.Marshal(cells)
	return row, clipped, err
}

// QueryExecModeExec uses PostgreSQL text results. Preserve decimal precision
// and duplicate column labels without decoding a row into a map.
func sqlCell(raw []byte, oid uint32) any {
	if raw == nil {
		return nil
	}
	if len(raw) > maxSQLCell {
		n := maxSQLCell
		for !utf8.RuneStart(raw[n]) {
			n--
		}
		return string(raw[:n])
	}
	switch oid {
	case pgtype.BoolOID:
		return string(raw) == "t"
	case pgtype.Int2OID, pgtype.Int4OID, pgtype.Int8OID, pgtype.NumericOID, pgtype.JSONBOID:
		if jsontext.Value(raw).IsValid() {
			return jsontext.Value(raw)
		}
	}
	return string(raw)
}
