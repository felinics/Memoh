package harness

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestConvertSQLCQueryPlaceholdersAndQuoting(t *testing.T) {
	t.Parallel()

	raw := `
-- Leading comment with sqlc.arg(ignored_comment) and $99
SELECT
    id,
    'literal sqlc.arg(in_string) and $1' AS str_col,
    E'escaped \' sqlc.narg(in_escape_str)' AS esc_col,
    $$dollar sqlc.arg(in_dollar) and $2$$ AS dollar_col,
    $tag$tagged sqlc.narg(in_tagged)$tag$ AS tagged_col,
    "sqlc.arg(in_ident)" AS quoted_col /* block /* nested sqlc.arg(nested) */ comment */
FROM public.items
WHERE tenant_id = sqlc.narg(tenant_id)::uuid
  AND (sqlc.narg(tenant_id)::uuid IS NULL OR owner_id = sqlc.arg(owner_id)::uuid)
  AND (
    sqlc.arg(query_like)::text = ''
    OR lower(name) LIKE '%' || lower(sqlc.arg(query_like)::text) || '%' ESCAPE '\'
  )
  AND tag = sqlc.arg('owner_id')
LIMIT sqlc.arg(page_limit)::int;
`
	got, err := convertSQLCQuery(raw)
	if err != nil {
		t.Fatalf("convertSQLCQuery failed: %v", err)
	}

	for _, wantSubstr := range []string{
		"'literal sqlc.arg(in_string) and $1'",
		`E'escaped \' sqlc.narg(in_escape_str)'`,
		"$$dollar sqlc.arg(in_dollar) and $2$$",
		"$tag$tagged sqlc.narg(in_tagged)$tag$",
		`"sqlc.arg(in_ident)"`,
		"WHERE tenant_id = $1::uuid",
		"AND ($1::uuid IS NULL OR owner_id = $2::uuid)",
		"$3::text = ''",
		"lower($3::text)",
		"AND tag = $2",
		"LIMIT $4::int",
	} {
		if !strings.Contains(got, wantSubstr) {
			t.Errorf("converted query missing %q\ngot:\n%s", wantSubstr, got)
		}
	}
	for _, forbidden := range []string{"ignored_comment", "nested", "sqlc.arg(owner_id)", "sqlc.narg(tenant_id)", "$99"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("converted query unexpectedly contains %q\ngot:\n%s", forbidden, got)
		}
	}
	if strings.HasSuffix(got, ";") {
		t.Errorf("converted query should strip trailing semicolon:\n%s", got)
	}
}

func TestConvertSQLCQueryMixedPositionalAndNamedArgs(t *testing.T) {
	t.Parallel()

	raw := `
UPDATE public.challenges
SET expires_at = sqlc.arg(expired_at)
WHERE email = $1 AND expires_at > sqlc.arg(expired_at) AND code = sqlc.narg(code);
`
	got, err := convertSQLCQuery(raw)
	if err != nil {
		t.Fatalf("convertSQLCQuery failed: %v", err)
	}

	want := "UPDATE public.challenges\nSET expires_at = $2\nWHERE email = $1 AND expires_at > $2 AND code = $3"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestConvertSQLCQueryEmbedAndIdentifiers(t *testing.T) {
	t.Parallel()

	raw := `
SELECT sqlc.embed(m), sqlc.embed(t), my_sqlc.arg(not_macro)
FROM public.members AS m
JOIN public.tenants AS t ON t.id = m.tenant_id
WHERE m.user_id = sqlc.arg(user_id);
`
	got, err := convertSQLCQuery(raw)
	if err != nil {
		t.Fatalf("convertSQLCQuery failed: %v", err)
	}
	if !strings.Contains(got, "m.*, t.*, my_sqlc.arg(not_macro)") {
		t.Fatalf("unexpected embed conversion:\n%s", got)
	}
	if !strings.Contains(got, "WHERE m.user_id = $1") {
		t.Fatalf("unexpected placeholder conversion:\n%s", got)
	}
}

func TestConvertSQLCQueryErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		raw  string
	}{
		{name: "empty_after_comments", raw: "-- only comment\n;"},
		{name: "empty_arg_name", raw: "SELECT sqlc.arg( )"},
		{name: "empty_embed_alias", raw: "SELECT sqlc.embed( )"},
		{name: "unterminated_macro", raw: "SELECT sqlc.arg(foo"},
		{name: "missing_open_paren", raw: "SELECT sqlc.arg foo"},
		{name: "missing_fn_name", raw: "SELECT sqlc.(foo)"},
		{name: "unsupported_macro", raw: "SELECT sqlc.slice(ids)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, err := convertSQLCQuery(tc.raw); err == nil {
				t.Fatalf("expected error for %s, got %q", tc.name, got)
			}
		})
	}
}

func TestLoadSQLQueryFromDirAndErrors(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	relPath := filepath.Join("queries", "sample.sql")
	if err := os.MkdirAll(filepath.Join(dir, "queries"), 0o750); err != nil {
		t.Fatalf("mkdir queries: %v", err)
	}
	sampleSQL := strings.Join([]string{
		"-- file header comment",
		"-- name: GetAlpha :one",
		"SELECT id FROM alpha WHERE tenant_id = sqlc.arg(tenant_id) AND id = sqlc.arg(id);",
		"",
		"-- name: ListAlpha :many",
		"SELECT id FROM alpha WHERE tenant_id = sqlc.arg(tenant_id) LIMIT sqlc.arg(page_limit);",
	}, "\r\n")
	if err := os.WriteFile(filepath.Join(dir, relPath), []byte(sampleSQL), 0o600); err != nil {
		t.Fatalf("write sample.sql: %v", err)
	}

	got, err := loadSQLQueryFromDir(dir, relPath, "GetAlpha")
	if err != nil {
		t.Fatalf("loadSQLQueryFromDir(GetAlpha): %v", err)
	}
	want := "SELECT id FROM alpha WHERE tenant_id = $1 AND id = $2"
	if got != want {
		t.Fatalf("GetAlpha = %q, want %q", got, want)
	}

	if _, err := loadSQLQueryFromDir(dir, relPath, "MissingQuery"); err == nil {
		t.Fatal("expected error for unknown query name")
	}
	if _, err := loadSQLQueryFromDir(dir, "queries/missing.sql", "GetAlpha"); err == nil {
		t.Fatal("expected error for missing file")
	}
	if _, err := loadSQLQueryFromDir(dir, "", "GetAlpha"); err == nil {
		t.Fatal("expected error for empty relPath")
	}
	if _, err := loadSQLQueryFromDir(dir, relPath, ""); err == nil {
		t.Fatal("expected error for empty queryName")
	}

	dupPath := filepath.Join("queries", "dup.sql")
	dupSQL := "-- name: Dup :one\nSELECT 1;\n-- name: Dup :one\nSELECT 2;\n"
	if err := os.WriteFile(filepath.Join(dir, dupPath), []byte(dupSQL), 0o600); err != nil {
		t.Fatalf("write dup.sql: %v", err)
	}
	if _, err := loadSQLQueryFromDir(dir, dupPath, "Dup"); err == nil {
		t.Fatal("expected error for duplicate query name")
	}
}

func TestLoadSQLQueryMatchesRealSQLCGenOutputs(t *testing.T) {
	t.Parallel()

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	moduleRoot, err := findModuleRoot(wd)
	if err != nil {
		t.Fatalf("findModuleRoot: %v", err)
	}
	root, err := os.OpenRoot(moduleRoot)
	if err != nil {
		t.Fatalf("open module root: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })

	cases := []struct {
		queryFile  string
		sqlcgoFile string
		queryName  string
	}{
		{
			queryFile:  "server/domains/iam/internal/store/queries/customer.sql",
			sqlcgoFile: "server/domains/iam/internal/store/sqlcgen/customer.sql.go",
			queryName:  "ResolveSessionWithTenant",
		},
		{
			queryFile:  "server/domains/iam/internal/store/queries/credentials.sql",
			sqlcgoFile: "server/domains/iam/internal/store/sqlcgen/credentials.sql.go",
			queryName:  "ListTenantAPIKeysDescSeek",
		},
		{
			queryFile:  "server/domains/iam/internal/store/queries/credentials.sql",
			sqlcgoFile: "server/domains/iam/internal/store/sqlcgen/credentials.sql.go",
			queryName:  "ListTenantInvitationsFirst",
		},
		{
			queryFile:  "server/domains/iam/internal/store/queries/lifecycle.sql",
			sqlcgoFile: "server/domains/iam/internal/store/sqlcgen/lifecycle.sql.go",
			queryName:  "ExpireEmailOTPChallenges",
		},
		{
			queryFile:  "server/domains/notifications/internal/store/queries/notifications.sql",
			sqlcgoFile: "server/domains/notifications/internal/store/sqlcgen/notifications.sql.go",
			queryName:  "ListInboxItemsDescSeek",
		},
		{
			queryFile:  "server/domains/iam/internal/store/queries/iam.sql",
			sqlcgoFile: "server/domains/iam/internal/store/sqlcgen/iam.sql.go",
			queryName:  "ListOwnedActiveTenantIDsInTx",
		},
	}

	wsRe := regexp.MustCompile(`\s+`)
	normalizeWS := func(s string) string {
		return strings.TrimSpace(wsRe.ReplaceAllString(s, " "))
	}

	for _, tc := range cases {
		t.Run(tc.queryName, func(t *testing.T) {
			t.Parallel()

			loaded := LoadSQLQuery(t, tc.queryFile, tc.queryName)
			genBytes, readErr := root.ReadFile(tc.sqlcgoFile)
			if readErr != nil {
				t.Fatalf("read %s: %v", tc.sqlcgoFile, readErr)
			}
			want, ok := extractSQLCGenConst(string(genBytes), tc.queryName)
			if !ok {
				t.Fatalf("generated query %q not found in %s", tc.queryName, tc.sqlcgoFile)
			}
			if normalizeWS(loaded) != normalizeWS(want) {
				t.Fatalf("loaded SQL for %s does not match sqlcgen:\ngot:\n%s\nwant:\n%s", tc.queryName, loaded, want)
			}
		})
	}
}

func extractSQLCGenConst(src, queryName string) (string, bool) {
	marker := "`-- name: " + queryName + " :"
	start := strings.Index(src, marker)
	if start < 0 {
		return "", false
	}
	bodyStart := strings.IndexByte(src[start:], '\n')
	if bodyStart < 0 {
		return "", false
	}
	rest := src[start+bodyStart+1:]
	body, _, ok := strings.Cut(rest, "`")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(body), true
}
