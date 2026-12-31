package memohcli_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
)

func TestACPCommandSurfaceAndValidation(t *testing.T) {
	t.Parallel()
	// Unauthenticated remote help must fail closed without leaking local commands.
	unauthApp := memohcli.NewApp()
	unauthApp.Getenv = func(string) string { return "" }
	unauthApp.Stdout = &bytes.Buffer{}
	unauthApp.Stderr = &bytes.Buffer{}
	if code := unauthApp.Run(t.Context(), []string{"acp", "--help"}); code != clikit.ExitNoPerm {
		t.Fatalf("unauthenticated memoh acp --help returned %d, want %d", code, clikit.ExitNoPerm)
	}

	entries := []clikit.DiscoveredEntry{
		{Path: []string{"acp", "envs"}, Group: "acp", Kind: "leaf", Summary: "List workspaces eligible to host ACP clients", Forms: []string{"memoh acp envs"}},
		{Path: []string{"acp", "client", "list"}, Group: "acp", Kind: "leaf", Summary: "List configured ACP clients", Forms: []string{"memoh acp client list"}},
		{Path: []string{"acp", "client", "get"}, Group: "acp", Kind: "leaf", Summary: "Show details for an ACP client", Forms: []string{"memoh acp client get (<id> | --id ID)"}},
		{Path: []string{"acp", "client", "add"}, Group: "acp", Kind: "leaf", Summary: "Register a new ACP client", Forms: []string{"memoh acp client add --name NAME --env WKS --command CMD"}},
		{Path: []string{"acp", "client", "update"}, Group: "acp", Kind: "leaf", Summary: "Update an existing ACP client", Forms: []string{"memoh acp client update (<id> | --id ID)"}},
		{Path: []string{"acp", "client", "probe"}, Group: "acp", Kind: "leaf", Summary: "Probe an ACP client", Forms: []string{"memoh acp client probe (<id> | --id ID)"}},
		{Path: []string{"acp", "client", "usage"}, Group: "acp", Kind: "leaf", Summary: "Inspect ACP client usage", Forms: []string{"memoh acp client usage (<id> | --id ID) [--cached | --max-age SECONDS]"}},
		{Path: []string{"acp", "client", "delete"}, Group: "acp", Kind: "leaf", Summary: "Delete an ACP client", Forms: []string{"memoh acp client delete (<id> | --id ID)"}},
		{Path: []string{"acp", "client", "transfer-scope"}, Group: "acp", Kind: "leaf", Summary: "Transfer ACP client scope", Forms: []string{"memoh acp client transfer-scope (<id> | --id ID) --target-scope user|tenant"}},
	}
	app := memohcli.NewApp(memohcli.WithCatalogDiscoverer(func(_ context.Context, _ *clikit.Invocation, _ []string) (clikit.DiscoveryResult, error) {
		return clikit.DiscoveryResult{State: clikit.DiscoveryStateOK, Entries: entries}, nil
	}))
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
