package memohcli_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/memohcli"
)

func TestACPCommandSurfaceAndValidation(t *testing.T) {
	t.Parallel()
	app := memohcli.NewApp()
	app.Getenv = func(string) string { return "" }

	var out bytes.Buffer
	app.Stdout = &out
	app.Stderr = &bytes.Buffer{}
	if code := app.Run(t.Context(), []string{"acp", "--help"}); code != 0 {
		t.Fatalf("memoh acp --help returned %d", code)
	}
	for _, sub := range []string{"envs", "client"} {
		if !strings.Contains(out.String(), sub) {
			t.Errorf("memoh acp --help missing %q:\n%s", sub, out.String())
		}
	}

	out.Reset()
	if code := app.Run(t.Context(), []string{"acp", "client", "--help"}); code != 0 {
		t.Fatalf("memoh acp client --help returned %d", code)
	}
	for _, sub := range []string{"list", "get", "add", "update", "probe", "usage", "delete", "transfer-scope"} {
		if !strings.Contains(out.String(), sub) {
			t.Errorf("memoh acp client --help missing %q:\n%s", sub, out.String())
		}
	}

	// Mutually exclusive usage flags fail with usage error before RPC.
	var errBuf bytes.Buffer
	app.Stderr = &errBuf
	if code := app.Run(t.Context(), []string{"acp", "client", "usage", "llmp_123", "--cached", "--max-age", "30"}); code == 0 {
		t.Fatal("expected --cached and --max-age combination to fail")
	}
	if !strings.Contains(errBuf.String(), "cannot be combined") {
		t.Fatalf("unexpected stderr for conflicting usage flags: %q", errBuf.String())
	}
}
