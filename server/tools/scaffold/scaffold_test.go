package main

import (
	"encoding/json/v2"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/policy"
)

func TestValidateDomainName(t *testing.T) {
	t.Parallel()

	valid := []string{"ai", "bot", "billing", "conversation", "agent2", "notifications"}
	for _, name := range valid {
		if err := ValidateDomainName(name); err != nil {
			t.Errorf("ValidateDomainName(%q) unexpected error: %v", name, err)
		}
	}

	invalid := []string{
		"",
		"a",
		"_template",
		"Bot",
		"2bot",
		"bad_name",
		"bad-name",
		"select",
		"internal",
		"private",
		"public",
		"protected",
		"default",
		"class",
		"interface",
		"enum",
		"std",
		"abcdefghijklmnopqrstuvwxyz",
	}
	for _, name := range invalid {
		if err := ValidateDomainName(name); err == nil {
			t.Errorf("ValidateDomainName(%q) expected error, got nil", name)
		}
	}
}

func TestDefaultAndValidatePrefix(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"ai":            "ai",
		"bot":           "bot",
		"chat":          "chat",
		"billing":       "bill",
		"notifications": "noti",
		"agent2":        "agen",
		"a2":            "a2",
	}
	for domain, want := range cases {
		if got := DefaultPrefix(domain); got != want {
			t.Errorf("DefaultPrefix(%q) = %q, want %q", domain, got, want)
		}
		if err := ValidatePrefix(want); err != nil {
			t.Errorf("ValidatePrefix(%q) unexpected error: %v", want, err)
		}
	}

	for _, bad := range []string{"", "a", "Bot", "2ab", "bad_pfx", "bad-pfx", "toolongprefix"} {
		if err := ValidatePrefix(bad); err == nil {
			t.Errorf("ValidatePrefix(%q) expected error, got nil", bad)
		}
	}
}

func TestScaffoldFromLiveTemplateInTempDir(t *testing.T) {
	t.Parallel()

	tmpRoot := t.TempDir()
	copyLiveTemplateToTempRoot(t, filepath.Join("..", "..", "domains", "_template"), filepath.Join(tmpRoot, "server", "domains", "_template"))
	copyLiveTemplateToTempRoot(t, filepath.Join("..", "..", "..", "api", "proto", "memoh", "template"), filepath.Join(tmpRoot, "api", "proto", "memoh", "template"))

	if err := Scaffold(tmpRoot, "bot"); err != nil {
		t.Fatalf("Scaffold(bot) failed: %v", err)
	}

	botDir := filepath.Join(tmpRoot, "server", "domains", "bot")
	botProto := filepath.Join(tmpRoot, "api", "proto", "memoh", "bot", "v1", "bot.proto")
	botAdminProto := filepath.Join(tmpRoot, "api", "proto", "memoh", "bot", "admin", "v1", "bot.proto")
	legacyProto := filepath.Join(tmpRoot, "proto", "bot", "v1", "bot.proto")
	legacyAdminProto := filepath.Join(tmpRoot, "proto", "bot", "v1", "bot_admin.proto")
	legacyAdminPrefixProto := filepath.Join(tmpRoot, "proto", "bot", "v1", "admin_bot.proto")

	// Verify duplicate scaffold fails cleanly without overwriting existing domain.
	if err := Scaffold(tmpRoot, "bot"); err == nil {
		t.Fatal("expected second Scaffold(bot) to fail when target directory already exists")
	}

	// Verify obsolete paths do not exist.
	for _, absent := range []string{
		botAdminProto,
		legacyProto,
		legacyAdminProto,
		legacyAdminPrefixProto,
		filepath.Join(botDir, "internal", "consumer"),
		filepath.Join(botDir, "internal", "seed"),
		filepath.Join(botDir, "internal", "ports"),
		filepath.Join(botDir, "internal", "metrics"),
		filepath.Join(botDir, "internal", "service", "item"),
		filepath.Join(botDir, "seed_dev.go"),
		filepath.Join(botDir, "seed_dev_test.go"),
	} {
		if _, statErr := os.Stat(absent); !os.IsNotExist(statErr) {
			t.Fatalf("expected %s to be absent, got statErr=%v", absent, statErr)
		}
	}

	// Verify complete progressive flat layout files exist.
	requiredFiles := []string{
		"config.go",
		"config_test.go",
		"module.go",
		"module_test.go",
		"AGENTS.md",
		"public/ids.go",
		"public/api.go",
		"public/errors.go",
		"public/events.go",
		"public/permissions.go",
		"internal/domain/item.go",
		"internal/domain/item_test.go",
		"internal/store/store.go",
		"internal/store/store_test.go",
		"internal/store/queries/bot.sql",
		"internal/service/jobs.go",
		"internal/service/service.go",
		"internal/service/service_test.go",
		"internal/jobs/worker.go",
		"internal/jobs/worker_test.go",
		"internal/transport/rpc.go",
		"internal/transport/bot.go",
		"internal/transport/rpc_test.go",
		"internal/integration/bot_pg_test.go",
	}
	for _, rel := range requiredFiles {
		if _, statErr := os.Stat(filepath.Join(botDir, filepath.FromSlash(rel))); statErr != nil {
			t.Fatalf("expected scaffolded file %s to exist: %v", rel, statErr)
		}
	}

	// Verify every generated Go file parses cleanly, has zero leftover template placeholders,
	// zero raw river imports, and zero violations under policy.Check + GoDoc checks.
	botRoot, err := os.OpenRoot(botDir)
	if err != nil {
		t.Fatalf("open generated domain root %s: %v", botDir, err)
	}
	defer func() { _ = botRoot.Close() }()

	goFiles := make(map[string]string)
	publicGoFiles := make(map[string]string)
	err = fs.WalkDir(botRoot.FS(), ".", func(relPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		relPath = filepath.ToSlash(relPath)
		data, readErr := botRoot.ReadFile(relPath)
		if readErr != nil {
			return readErr
		}
		text := string(data)
		// Strip known external Go API struct field names that legitimately contain the word "Template".
		placeholderCheckText := strings.ReplaceAll(text, "TemplateKey:", "")
		if strings.Contains(strings.ToLower(placeholderCheckText), "template") {
			t.Errorf("generated file %s still contains leftover 'template' placeholder:\n%s", relPath, text)
		}
		if strings.HasSuffix(relPath, ".go") {
			if strings.Contains(text, "github.com/riverqueue/river") {
				t.Errorf("generated Go file %s must not import raw river:\n%s", relPath, text)
			}
			fset := token.NewFileSet()
			if _, parseErr := parser.ParseFile(fset, relPath, text, parser.AllErrors); parseErr != nil {
				t.Errorf("generated Go file %s failed AST parse: %v", relPath, parseErr)
			}
			goFiles["server/domains/bot/"+relPath] = text
			if strings.HasPrefix(relPath, "public/") && !strings.HasSuffix(relPath, "_test.go") {
				publicGoFiles["server/domains/bot/"+relPath] = text
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk generated domain: %v", err)
	}
	if len(goFiles) == 0 {
		t.Fatalf("expected generated Go files in %s, found 0", botDir)
	}

	violations, err := policy.Check(goFiles, policy.Rules{
		Module:      "github.com/felinics/memoh/v2",
		ContextDirs: []string{"server/domains"},
		ErrorDirs:   []string{"server/domains"},
	})
	if err != nil {
		t.Fatalf("policy.Check failed: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("expected 0 policy violations on scaffolded domain, got %v", violations)
	}

	docViolations, err := policy.CheckPackageSourcesGoDoc(
		"server/domains/bot/public",
		"github.com/felinics/memoh/v2/server/domains/bot/public",
		publicGoFiles,
	)
	if err != nil {
		t.Fatalf("CheckPackageSourcesGoDoc failed: %v", err)
	}
	if len(docViolations) > 0 {
		t.Fatalf("expected 0 GoDoc violations on scaffolded public/, got %v", docViolations)
	}

	// Verify generated .proto contracts pass policy.CheckProtoSources (rule_proto_package_naming).
	if protoViolations := policy.CheckProtoSources(filepath.Join(tmpRoot, "api", "proto")); len(protoViolations) > 0 {
		t.Fatalf("expected 0 proto naming violations on scaffolded protos, got %v", protoViolations)
	}

	// Verify non-proto-generated scaffolded packages compile cleanly via go build -overlay.
	verifyScaffoldedPackagesCompile(t, botDir)

	// Verify generated .proto contracts have zero leftover template placeholders, 4-axis auth, and pagination.
	assertFileContains(t, botProto,
		"package memoh.bot.v1;",
		`import "memoh/common/v1/options.proto";`,
		`option go_package = "github.com/felinics/memoh/v2/api/gen/go/memoh/bot/v1;botv1";`,
		"service BotService",
		"option (memoh.common.v1.service_auth) = {plane: PLANE_CUSTOMER};",
		"option (memoh.common.v1.method_auth) = {",
		"auth: AUTH_REQUIREMENT_REQUIRED",
		"scope: AUTH_SCOPE_TENANT",
		"allow_machine: true",
		`permission: "bot:read"`,
	)
	assertFileNotContains(t, botProto, "template", "Template", "buf:lint:ignore")

	// Spot-check progressive flat domain files.
	assertFileContains(t, filepath.Join(botDir, "module.go"),
		"package bot",
		`"github.com/felinics/memoh/v2/server/domains/bot/public"`,
		`"github.com/felinics/memoh/v2/server/domains/bot/internal/service"`,
		`"github.com/felinics/memoh/v2/server/domains/bot/internal/store"`,
		"store.New()",
		"type Dependencies struct",
		"Pool *db.Pool",
		"SystemReader db.SystemReadRunner",
		"RegisterPublic",
		"RegisterWorkers",
		"RegisterEventSubscribers",
		"SiteFeatures()",
		"RolePermissions()",
		`subItemCreated = "bot.item_created"`,
	)
	assertFileNotContains(t, filepath.Join(botDir, "module.go"), "internal/ports", "internal/metrics", "internal/service/item", "TenantTx db.TenantTransactor")
	assertFileContains(t, filepath.Join(botDir, "config.go"),
		"Memoh 2.0",
		`doc:"`,
	)
	assertFileNotContains(t, filepath.Join(botDir, "config.go"), "Memoh Cloud")
	assertFileContains(t, filepath.Join(botDir, "public", "ids.go"),
		`func (itemPrefix) Prefix() string { return "bot" }`,
		`"bot_<base32>"`,
	)
	assertFileNotContains(t, filepath.Join(botDir, "public", "ids.go"), `"tpl"`)
	assertFileContains(t, filepath.Join(botDir, "public", "permissions.go"),
		`"bot:read"`,
		`"bot:write"`,
	)
	assertFileContains(t, filepath.Join(botDir, "internal", "store", "store.go"),
		"type ListItemsParams struct",
		"type Store struct",
	)
	assertFileNotContains(t, filepath.Join(botDir, "internal", "store", "store.go"), "internal/ports", "ItemRepo")
	assertFileContains(t, filepath.Join(botDir, "internal", "service", "service.go"),
		"package service",
		`"go.opentelemetry.io/otel/metric"`,
		`"github.com/felinics/memoh/v2/server/domains/bot/internal/store"`,
		"*store.Store",
	)
	assertFileNotContains(t, filepath.Join(botDir, "internal", "service", "service.go"), "internal/ports", "ItemRepo", "MetricsRecorder")
	assertFileNotContains(t, filepath.Join(botDir, "internal", "service", "service_test.go"), "fakeItemRepo", "fakeMetricsRecorder", "FakeTenantTransactor")
	assertFileContains(t, filepath.Join(botDir, "internal", "jobs", "worker.go"),
		`"github.com/felinics/memoh/v2/server/domains/bot/internal/service"`,
		"kerneljobs.RegisterTask",
		"service.SyncItemJobArgs",
	)
	assertFileNotContains(t, filepath.Join(botDir, "internal", "jobs", "worker.go"), "riverqueue", "internal/ports", "internal/store")
	assertFileContains(t, filepath.Join(botDir, "internal", "integration", "bot_pg_test.go"),
		"dbtest.NewManagedCluster",
		"dbtest.RequirePostgres(t)",
		"OpenRolePools(t)",
		"t.Parallel()",
	)
	assertFileNotContains(t, filepath.Join(botDir, "internal", "integration", "bot_pg_test.go"), "StartCluster", "OpenCluster", "testing.Short()", "fakeItemRepo", "FakeTenantTransactor")
	assertFileContains(t, filepath.Join(botDir, "internal", "store", "queries", "bot.sql"),
		"INSERT INTO public.bot_items",
		"FROM public.bot_items",
		`ESCAPE '\'`,
	)
	assertFileContains(t, filepath.Join(botDir, "internal", "transport", "rpc.go"),
		`"github.com/felinics/memoh/v2/api/gen/go/memoh/bot/v1/botv1connect"`,
		"botv1.File_memoh_bot_v1_bot_proto",
		"botv1connect.BotServiceHandler",
		"botv1connect.RegisterBotServiceHandler",
		"func (h *Handler) RegisterPublic(",
	)
	assertFileContains(t, filepath.Join(botDir, "AGENTS.md"),
		"server/domains/bot",
		"api/proto/memoh/bot/v1/bot.proto",
		"api/proto-internal/memoh/",
		"*store.Store",
		"ManagedCluster",
		"internal/integration/",
		"RegisterEventSubscribers",
		"server/kernel/jobs",
		"server/kernel/pagination",
		"server/cmd/seed",
	)
	assertFileNotContains(t, filepath.Join(botDir, "AGENTS.md"),
		"ports.go",
		"ports.ItemRepo",
		"service/item",
		"6-axis",
		"Rule A",
		"internal/consumer",
		"internal/seed",
		"seed_dev.go",
		"devseed",
		"admin_bot.proto",
		"bot_admin.proto",
		"ragdoll",
	)
}

func TestScaffoldFallbackProtosUseMemohPackagesAndFourAxisAuth(t *testing.T) {
	t.Parallel()

	tmpRoot := t.TempDir()
	copyLiveTemplateToTempRoot(t, filepath.Join("..", "..", "domains", "_template"), filepath.Join(tmpRoot, "server", "domains", "_template"))
	// Intentionally omit api/proto/memoh/template so writeScaffoldProtos uses fallback templates.
	if err := Scaffold(tmpRoot, "widget"); err != nil {
		t.Fatalf("Scaffold(widget) failed: %v", err)
	}

	if protoViolations := policy.CheckProtoSources(filepath.Join(tmpRoot, "api", "proto")); len(protoViolations) > 0 {
		t.Fatalf("expected 0 proto naming violations on fallback scaffolded protos, got %v", protoViolations)
	}

	widgetProto := filepath.Join(tmpRoot, "api", "proto", "memoh", "widget", "v1", "widget.proto")

	assertFileContains(t, widgetProto,
		"package memoh.widget.v1;",
		"option (memoh.common.v1.service_auth) = {plane: PLANE_CUSTOMER};",
		"option (memoh.common.v1.method_auth) = {",
		"scope: AUTH_SCOPE_TENANT",
		"allow_machine: true",
		`permission: "widget:read"`,
	)
	assertFileNotContains(t, widgetProto, "buf:lint:ignore")
}

func TestScaffoldWithCustomPrefix(t *testing.T) {
	t.Parallel()

	tmpRoot := t.TempDir()
	copyLiveTemplateToTempRoot(t, filepath.Join("..", "..", "domains", "_template"), filepath.Join(tmpRoot, "server", "domains", "_template"))
	copyLiveTemplateToTempRoot(t, filepath.Join("..", "..", "..", "api", "proto", "memoh", "template"), filepath.Join(tmpRoot, "api", "proto", "memoh", "template"))

	if err := ScaffoldWithOptions(tmpRoot, "agent", Options{Prefix: "BAD"}); err == nil {
		t.Fatal("expected invalid prefix to be rejected")
	}

	if err := ScaffoldWithOptions(tmpRoot, "agent", Options{Prefix: "agt"}); err != nil {
		t.Fatalf("ScaffoldWithOptions(agent, agt) failed: %v", err)
	}

	idsFile := filepath.Join(tmpRoot, "server", "domains", "agent", "public", "ids.go")
	assertFileContains(t, idsFile,
		`func (itemPrefix) Prefix() string { return "agt" }`,
		`"agt_<base32>"`,
	)
	assertFileNotContains(t, idsFile, `"tpl"`, `"agen"`)
}

func TestPlaceholderReplacerPreservesNonPlaceholderIdentifiers(t *testing.T) {
	t.Parallel()

	src := `import "html/template"
var templates = []string{"a"}
var template_id = "tpl_1"
var TemplateID = "tpl_2"
var spec = dbtest.ClusterSpec{TemplateKey: "oss_sql"}
func (itemPrefix) Prefix() string { return "tpl" }
// ItemID is serialized as "tpl_<base32>".
package template
`
	got := buildPlaceholderReplacer("billing", "bill").Replace(src)
	for _, want := range []string{
		`"html/template"`,
		"templates",
		"template_id = \"tpl_1\"",
		"TemplateID = \"tpl_2\"",
		`TemplateKey: "oss_sql"`,
		`func (itemPrefix) Prefix() string { return "bill" }`,
		`"bill_<base32>"`,
		"package billing",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("expected %q preserved/replaced in %q", want, got)
		}
	}
}

func verifyScaffoldedPackagesCompile(t *testing.T, botDir string) {
	t.Helper()

	v2Root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve v2 root: %v", err)
	}
	v2Root, err = filepath.EvalSymlinks(v2Root)
	if err != nil {
		t.Fatalf("eval symlinks for v2 root: %v", err)
	}
	botDir, err = filepath.EvalSymlinks(botDir)
	if err != nil {
		t.Fatalf("eval symlinks for bot dir: %v", err)
	}
	replace := make(map[string]string)
	if walkErr := filepath.WalkDir(botDir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return wErr
		}
		rel, relErr := filepath.Rel(botDir, path)
		if relErr != nil {
			return relErr
		}
		virtualPath := filepath.Join(v2Root, "server", "domains", "bot", rel)
		replace[virtualPath] = path
		return nil
	}); walkErr != nil {
		t.Fatalf("build compile overlay: %v", walkErr)
	}

	overlayBytes, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		t.Fatalf("marshal overlay json: %v", err)
	}
	overlayFile := filepath.Join(t.TempDir(), "overlay.json")
	if err := os.WriteFile(overlayFile, overlayBytes, 0o600); err != nil {
		t.Fatalf("write overlay file: %v", err)
	}

	testBinDir := t.TempDir() + string(filepath.Separator)

	//nolint:gosec // G204: overlayFile is created in t.TempDir() for local go build verification.
	cmd := exec.CommandContext(
		t.Context(),
		"go", "test", "-vet=off", "-c", "-o", testBinDir, "-overlay", overlayFile,
		"./server/domains/bot/public",
		"./server/domains/bot/internal/domain",
		"./server/domains/bot/internal/store",
		"./server/domains/bot/internal/service",
		"./server/domains/bot/internal/jobs",
		"./server/domains/bot/internal/integration",
	)
	cmd.Dir = v2Root
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
		t.Fatalf("scaffolded domain packages failed to compile: %v\n%s", buildErr, string(out))
	}
}

func copyLiveTemplateToTempRoot(t *testing.T, srcDir, dstDir string) {
	t.Helper()
	if mkErr := os.MkdirAll(dstDir, 0o750); mkErr != nil {
		t.Fatalf("mkdir %s: %v", dstDir, mkErr)
	}
	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		t.Fatalf("open template root %s: %v", srcDir, err)
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		t.Fatalf("open dst root %s: %v", dstDir, err)
	}
	defer func() { _ = dstRoot.Close() }()

	if walkErr := fs.WalkDir(srcRoot.FS(), ".", func(relPath string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if relPath == "." {
			return nil
		}
		if d.IsDir() {
			return dstRoot.MkdirAll(relPath, 0o750)
		}
		data, readErr := srcRoot.ReadFile(relPath)
		if readErr != nil {
			return readErr
		}
		return dstRoot.WriteFile(relPath, data, 0o600)
	}); walkErr != nil {
		t.Fatalf("copy template from %s to %s: %v", srcDir, dstDir, walkErr)
	}
}

func assertFileContains(t *testing.T, path string, wantSubstrings ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := string(data)
	for _, sub := range wantSubstrings {
		if !strings.Contains(text, sub) {
			t.Errorf("expected %s to contain %q, got:\n%s", path, sub, text)
		}
	}
}

func assertFileNotContains(t *testing.T, path string, forbiddenSubstrings ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	text := string(data)
	for _, sub := range forbiddenSubstrings {
		if strings.Contains(text, sub) {
			t.Errorf("expected %s NOT to contain %q, got:\n%s", path, sub, text)
		}
	}
}
