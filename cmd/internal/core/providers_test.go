package core

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/felinics/memoh/internal/agent/runtime/external"
	claudecoderuntime "github.com/felinics/memoh/internal/agent/runtime/external/claudecode"
	codexruntime "github.com/felinics/memoh/internal/agent/runtime/external/codex"
	grokruntime "github.com/felinics/memoh/internal/agent/runtime/external/grok"
	agenttools "github.com/felinics/memoh/internal/agent/tool"
	"github.com/felinics/memoh/internal/config"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	dbstore "github.com/felinics/memoh/internal/db/store"
	memprovider "github.com/felinics/memoh/internal/memory/adapters"
	membuiltin "github.com/felinics/memoh/internal/memory/adapters/builtin"
	modelspkg "github.com/felinics/memoh/internal/models"
	"github.com/felinics/memoh/internal/settings"
	depcatalog "github.com/felinics/memoh/internal/workspacedeps/catalog"
)

func TestACPToolProvidersIncludeAskUser(t *testing.T) {
	providers := acpToolProviders([]agenttools.ToolProvider{
		agenttools.NewAskUserProvider(slog.Default()),
		agenttools.NewSkillProvider(slog.Default()),
	})

	foundAskUser := false
	for _, provider := range providers {
		if _, ok := provider.(*agenttools.AskUserProvider); ok {
			foundAskUser = true
		}
	}
	if !foundAskUser {
		t.Fatal("ask_user should be exposed to ACP")
	}
	if len(providers) != 2 {
		t.Fatalf("filtered providers = %d, want 2", len(providers))
	}
}

func TestACPToolProvidersExcludesGenerativeUIAndFederation(t *testing.T) {
	providers := acpToolProviders([]agenttools.ToolProvider{
		nil,
		agenttools.NewAskUserProvider(slog.Default()),
		agenttools.NewFederationProvider(slog.Default(), nil),
		agenttools.NewGenerativeUIProvider(slog.Default()),
		agenttools.NewSkillProvider(slog.Default()),
	})

	if len(providers) != 2 {
		t.Fatalf("filtered providers = %d, want 2", len(providers))
	}
	for _, provider := range providers {
		switch provider.(type) {
		case *agenttools.GenerativeUIProvider:
			t.Fatal("GenerativeUIProvider must remain native-agent-only and never be exposed via ACP/MCP tool gateway")
		case *agenttools.FederationProvider:
			t.Fatal("FederationProvider must not be re-exposed via ACP tool source")
		}
	}
}

func TestAgentLimitsFromConfigUsesCustomValues(t *testing.T) {
	got := agentLimitsFromConfig(config.AgentConfig{
		ToolOutputMaxBytes:  1234,
		ToolOutputMaxLines:  56,
		SystemFilesMaxBytes: 7890,
	})

	if got.ToolOutputMaxBytes != 1234 ||
		got.ToolOutputMaxLines != 56 ||
		got.SystemFilesMaxBytes != 7890 {
		t.Fatalf("agent limits = %#v", got)
	}
}

func TestLazyLLMCompactResolvesModelWithRequestBotID(t *testing.T) {
	botID := "11111111-1111-1111-1111-111111111111"
	queries := &lazyLLMTestQueries{
		botID:      botID,
		chatModel:  mustTestUUID("22222222-2222-2222-2222-222222222222"),
		providerID: mustTestUUID("33333333-3333-3333-3333-333333333333"),
	}
	client := &lazyLLMClient{
		modelsService:   modelspkg.NewService(slog.Default(), queries),
		settingsService: settings.NewService(slog.Default(), queries, nil, nil),
		queries:         queries,
		timeout:         time.Second,
		logger:          slog.Default(),
	}

	if _, err := client.Compact(context.Background(), memprovider.CompactRequest{BotID: botID}); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if queries.settingsLookups != 1 {
		t.Fatalf("settings lookups = %d, want 1", queries.settingsLookups)
	}
	if queries.configuredLookups == 0 {
		t.Fatal("configured bot model was not resolved")
	}
	if queries.fallbackLookups != 0 {
		t.Fatalf("fallback lookups = %d, want 0", queries.fallbackLookups)
	}
}

func TestConfigureMemoryProviderRegistryLoadsPersistedProviderOnCacheMiss(t *testing.T) {
	queries := &memoryProviderLazyLoadQueries{}
	service := memprovider.NewService(slog.Default(), queries, config.Config{})
	registry := memprovider.NewRegistry(slog.Default())
	registry.RegisterFactory(string(memprovider.ProviderBuiltin), func(context.Context, string, string, map[string]any) (memprovider.Provider, error) {
		return membuiltin.NewBuiltinProvider(slog.Default(), nil), nil
	})

	configureMemoryProviderRegistry(service, registry)

	if _, err := registry.Get(context.Background(), "44444444-4444-4444-4444-444444444444"); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
}

type memoryProviderLazyLoadQueries struct {
	dbstore.Queries
}

func (*memoryProviderLazyLoadQueries) GetMemoryProviderByID(context.Context, pgtype.UUID) (sqlc.MemoryProvider, error) {
	return sqlc.MemoryProvider{Provider: string(memprovider.ProviderBuiltin)}, nil
}

type lazyLLMTestQueries struct {
	dbstore.Queries
	botID             string
	chatModel         pgtype.UUID
	providerID        pgtype.UUID
	settingsLookups   int
	fallbackLookups   int
	configuredLookups int
}

func (q *lazyLLMTestQueries) GetSettingsByBotID(_ context.Context, id pgtype.UUID) (sqlc.GetSettingsByBotIDRow, error) {
	q.settingsLookups++
	if id.String() != q.botID {
		return sqlc.GetSettingsByBotIDRow{}, errors.New("unexpected bot id")
	}
	return sqlc.GetSettingsByBotIDRow{
		BotID:       id,
		ChatModelID: q.chatModel,
	}, nil
}

func (q *lazyLLMTestQueries) GetModelByID(_ context.Context, id pgtype.UUID) (sqlc.Model, error) {
	q.configuredLookups++
	if id.String() != q.chatModel.String() {
		return sqlc.Model{}, errors.New("unexpected model id")
	}
	return sqlc.Model{
		ID:         id,
		ModelID:    "chat-model",
		ProviderID: q.providerID,
		Type:       string(modelspkg.ModelTypeChat),
		Enable:     true,
	}, nil
}

func (q *lazyLLMTestQueries) ListEnabledModelsByType(context.Context, string) ([]sqlc.Model, error) {
	q.fallbackLookups++
	return nil, errors.New("fallback model lookup should not be used")
}

func (q *lazyLLMTestQueries) GetProviderByID(_ context.Context, id pgtype.UUID) (sqlc.Provider, error) {
	if id.String() != q.providerID.String() {
		return sqlc.Provider{}, errors.New("unexpected provider id")
	}
	return sqlc.Provider{
		ID:         id,
		Name:       "test-provider",
		ClientType: string(modelspkg.ClientTypeOpenAIResponses),
		Enable:     true,
		Config:     []byte(`{"base_url":"http://127.0.0.1","api_key":"test"}`),
	}, nil
}

func (*lazyLLMTestQueries) ListModelsByModelID(_ context.Context, _ string) ([]sqlc.Model, error) {
	return nil, nil
}

func mustTestUUID(s string) pgtype.UUID {
	var id pgtype.UUID
	if err := id.Scan(s); err != nil {
		panic(err)
	}
	return id
}

// dependencyDriverStub is a direct-runtime shape that declares a workspace
// dependency, so validateDriverDependencies can be exercised without the
// real drivers' constructors.
type dependencyDriverStub struct {
	runtimeType string
	depID       string
	command     string
}

func (d dependencyDriverStub) RuntimeType() string { return d.runtimeType }

func (d dependencyDriverStub) Caps() external.Caps {
	return external.Caps{Dependency: d.depID, Command: d.command}
}

func (dependencyDriverStub) Prompt(context.Context, external.PromptInput) (external.PromptResult, error) {
	return external.PromptResult{}, nil
}

// plainDriverStub declares no dependency, like the generic ACP runtime.
type plainDriverStub struct{}

func (plainDriverStub) RuntimeType() string { return "acp" }

func (plainDriverStub) Caps() external.Caps {
	return external.Caps{}
}

func (plainDriverStub) Prompt(context.Context, external.PromptInput) (external.PromptResult, error) {
	return external.PromptResult{}, nil
}

// driverTestCatalog builds a catalog holding a codex agent dependency with
// the given provides list, plus a tool dependency.
func driverTestCatalog(t *testing.T, codexProvides string) *depcatalog.Catalog {
	t.Helper()
	codexYAML := `id: codex
name: Codex
category: agent
source: managed
provides: [` + codexProvides + `]
platforms:
  - { os: linux, arch: [amd64], libc: glibc }
scripts:
  install: install.sh
  remove: remove.sh
`
	toolYAML := `id: tool-z
name: Tool Z
category: tool
source: managed
provides: [tool-z]
platforms:
  - { os: linux, arch: [amd64], libc: glibc }
scripts:
  install: install.sh
  remove: remove.sh
`
	script := &fstest.MapFile{Data: []byte("dep_log noop\n")}
	cat, err := depcatalog.LoadFS(fstest.MapFS{
		"codex/dependency.yaml":  &fstest.MapFile{Data: []byte(codexYAML)},
		"codex/install.sh":       script,
		"codex/remove.sh":        script,
		"tool-z/dependency.yaml": &fstest.MapFile{Data: []byte(toolYAML)},
		"tool-z/install.sh":      script,
		"tool-z/remove.sh":       script,
	})
	if err != nil {
		t.Fatalf("LoadFS: %v", err)
	}
	return cat
}

// TestValidateDriverDependencies covers the runtime dependency binding check:
// the real declarations pass against the embedded catalog, and each kind of
// drift between a driver and the catalog is an error, never a panic.
func TestValidateDriverDependencies(t *testing.T) {
	embedded, err := depcatalog.LoadFS(fstest.MapFS{
		"codex/dependency.yaml": &fstest.MapFile{Data: []byte("id: codex\nname: Codex\nsource: managed\ncategory: agent\nprovides: [codex]\nplatforms: [{os: linux, arch: [amd64]}]\nscripts: {install: install.sh, remove: remove.sh}\n")},
		"codex/install.sh":      &fstest.MapFile{Data: []byte("true\n")}, "codex/remove.sh": &fstest.MapFile{Data: []byte("true\n")},
		"claude-code/dependency.yaml": &fstest.MapFile{Data: []byte("id: claude-code\nname: Claude\nsource: managed\ncategory: agent\nprovides: [claude]\nplatforms: [{os: linux, arch: [amd64]}]\nscripts: {install: install.sh, remove: remove.sh}\n")},
		"claude-code/install.sh":      &fstest.MapFile{Data: []byte("true\n")}, "claude-code/remove.sh": &fstest.MapFile{Data: []byte("true\n")},
	})
	if err != nil {
		t.Fatalf("catalog.Load() error = %v", err)
	}

	t.Run("real declarations pass", func(t *testing.T) {
		drivers := mustRegistry(t,
			dependencyDriverStub{runtimeType: codexruntime.RuntimeType, depID: "codex", command: "codex"},
			dependencyDriverStub{runtimeType: claudecoderuntime.RuntimeType, depID: "claude-code", command: "claude"},
			plainDriverStub{},
		)
		if err := validateDriverDependencies(drivers, embedded); err != nil {
			t.Fatalf("validateDriverDependencies() error = %v", err)
		}
		// The assembly path with the real drivers' declarations is what FX
		// runs at start-up; a driver whose declaration and implementation
		// disagree refuses the start.
		assembled, err := provideRuntimeRegistry(nil, &codexruntime.Driver{}, &claudecoderuntime.Driver{}, &grokruntime.Driver{})
		if err != nil {
			t.Fatalf("provideRuntimeRegistry() error = %v", err)
		}
		if len(assembled.All()) != 4 {
			t.Fatalf("provideRuntimeRegistry() = %d drivers, want 4", len(assembled.All()))
		}
	})

	t.Run("drivers without a declaration are ignored", func(t *testing.T) {
		if err := validateDriverDependencies(mustRegistry(t, plainDriverStub{}), embedded); err != nil {
			t.Fatalf("validateDriverDependencies() error = %v", err)
		}
	})

	t.Run("nil catalog", func(t *testing.T) {
		if err := validateDriverDependencies(mustRegistry(t, plainDriverStub{}), nil); err == nil {
			t.Fatal("validateDriverDependencies(nil catalog) = nil, want error")
		}
	})

	failures := []struct {
		name     string
		provides string
		driver   dependencyDriverStub
		want     string
	}{
		{
			name:     "dependency not in the catalog",
			provides: "codex",
			driver:   dependencyDriverStub{runtimeType: codexruntime.RuntimeType, depID: "openai-codex", command: "codex"},
			want:     `workspace dependency "openai-codex": not in the catalog`,
		},
		{
			name:     "primary command is not the launcher",
			provides: "codex-cli, codex",
			driver:   dependencyDriverStub{runtimeType: codexruntime.RuntimeType, depID: "codex", command: "codex"},
			want:     `primary command [codex-cli codex] (provides[0]) is not the runtime launcher "codex"`,
		},
		{
			name:     "dependency provides a different command",
			provides: "codex",
			driver:   dependencyDriverStub{runtimeType: codexruntime.RuntimeType, depID: "tool-z", command: "codex"},
			want:     `primary command [tool-z] (provides[0]) is not the runtime launcher "codex"`,
		},
	}
	for _, tt := range failures {
		t.Run(tt.name, func(t *testing.T) {
			cat := driverTestCatalog(t, tt.provides)
			err := validateDriverDependencies(mustRegistry(t, tt.driver), cat)
			if err == nil {
				t.Fatal("validateDriverDependencies() = nil, want error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("validateDriverDependencies() error = %q, want it to contain %q", err, tt.want)
			}
			if !strings.Contains(err.Error(), `runtime "`+tt.driver.runtimeType+`"`) {
				t.Fatalf("validateDriverDependencies() error = %q, want the runtime type named", err)
			}
		})
	}

	t.Run("all violations reported together", func(t *testing.T) {
		cat := driverTestCatalog(t, "codex-cli")
		err := validateDriverDependencies(mustRegistry(t,
			dependencyDriverStub{runtimeType: codexruntime.RuntimeType, depID: "codex", command: "codex"},
			dependencyDriverStub{runtimeType: claudecoderuntime.RuntimeType, depID: "claude-code", command: "claude"},
		), cat)
		if err == nil {
			t.Fatal("validateDriverDependencies() = nil, want error")
		}
		for _, want := range []string{"provides[0]", `"claude-code": not in the catalog`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("validateDriverDependencies() error = %q, want it to contain %q", err, want)
			}
		}
	})
}

func (*lazyLLMTestQueries) UpgradeModelConfig(context.Context, sqlc.UpgradeModelConfigParams) (int64, error) {
	return 0, nil
}

func mustRegistry(t *testing.T, drivers ...external.Driver) *external.Registry {
	t.Helper()
	registry, err := external.NewRegistry(drivers...)
	if err != nil {
		t.Fatal(err)
	}
	return registry
}
