package dbtest

import (
	"net/url"
	"testing"
)

func TestParseAndValidateExternalPostgresDSNNormalizesEmptyDatabasePath(t *testing.T) {
	t.Parallel()

	for _, rawDSN := range []string{
		"postgres://admin:secret@127.0.0.1:25432",
		"postgres://admin:secret@127.0.0.1:25432/",
		"postgres://admin:secret@127.0.0.1:25432?sslmode=disable",
	} {
		parsed, err := parseAndValidateExternalPostgresDSN(rawDSN)
		if err != nil {
			t.Fatalf("parseAndValidateExternalPostgresDSN(%q) unexpected error: %v", rawDSN, err)
		}
		if parsed.database != defaultPostgresName {
			t.Fatalf("parsed.database = %q, want %q", parsed.database, defaultPostgresName)
		}
		u, err := url.Parse(parsed.raw)
		if err != nil {
			t.Fatalf("url.Parse(parsed.raw=%q): %v", parsed.raw, err)
		}
		if u.Path != "/"+defaultPostgresName {
			t.Fatalf("normalized raw DSN %q path = %q, want /%s", parsed.raw, u.Path, defaultPostgresName)
		}
		if u.Query().Get("sslmode") != "disable" {
			t.Fatalf("normalized raw DSN %q sslmode = %q, want disable", parsed.raw, u.Query().Get("sslmode"))
		}
	}
}
