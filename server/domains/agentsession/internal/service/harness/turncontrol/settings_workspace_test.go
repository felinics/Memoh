package turncontrol

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func TestMergeWorkspaceConfig(t *testing.T) {
	t.Parallel()

	ws1 := workspace.NewWorkspaceID().String()
	ws2 := workspace.NewWorkspaceID().String()

	// Bind workspace from unbound session.
	cwd, err := mergeWorkspaceConfig(Command{WorkspaceID: &ws1}, nil)
	if err != nil {
		t.Fatalf("bind from nil: %v", err)
	}
	if cwd == nil || cwd.EnvironmentID != ws1 || cwd.Path != "." {
		t.Fatalf("got %+v, want %s:.", cwd, ws1)
	}

	// Update working directory only while keeping bound workspace.
	dir := "/workspace/repo"
	cwd, err = mergeWorkspaceConfig(Command{WorkingDirectory: &dir}, &domain.WorkspaceCwd{EnvironmentID: ws1, Path: "."})
	if err != nil {
		t.Fatalf("dir-only update: %v", err)
	}
	if cwd == nil || cwd.EnvironmentID != ws1 || cwd.Path != dir {
		t.Fatalf("got %+v, want %s:%s", cwd, ws1, dir)
	}

	// Reject working_directory without bound workspace.
	if _, err = mergeWorkspaceConfig(Command{WorkingDirectory: &dir}, nil); err == nil {
		t.Fatal("expected error for working_directory without workspace")
	}

	// Switch workspace and directory.
	dir2 := "/srv/app"
	cwd, err = mergeWorkspaceConfig(Command{WorkspaceID: &ws2, WorkingDirectory: &dir2}, &domain.WorkspaceCwd{EnvironmentID: ws1, Path: "."})
	if err != nil {
		t.Fatalf("switch workspace: %v", err)
	}
	if cwd == nil || cwd.EnvironmentID != ws2 || cwd.Path != dir2 {
		t.Fatalf("got %+v, want %s:%s", cwd, ws2, dir2)
	}

	// Clear workspace explicitly.
	cwd, err = mergeWorkspaceConfig(Command{ClearWorkspace: true}, &domain.WorkspaceCwd{EnvironmentID: ws1, Path: "."})
	if err != nil {
		t.Fatalf("clear workspace: %v", err)
	}
	if cwd == nil || *cwd != (domain.WorkspaceCwd{}) {
		t.Fatalf("expected empty WorkspaceCwd sentinel, got %+v", cwd)
	}

	// Conflict between clear_workspace and workspace_id.
	if _, err = mergeWorkspaceConfig(Command{ClearWorkspace: true, WorkspaceID: &ws1}, nil); err == nil {
		t.Fatal("expected error for conflicting clear_workspace and workspace_id")
	}
}

func TestACPConfigSwitchingAndOverrides(t *testing.T) {
	t.Parallel()
	ws1 := workspace.NewWorkspaceID().String()
	ws2 := workspace.NewWorkspaceID().String()
	httpProvID := llm.NewProviderID()
	acpProvID := llm.NewProviderID()

	acpView := store.ProviderView{
		ID:         acpProvID,
		Protocol:   llm.ProtocolACP,
		AuthMode:   llm.AuthModeNone,
		Enabled:    true,
		ConfigJSON: []byte(`{"environment_id":"` + ws2 + `","command":"claude","default_config_overrides":{"model":"sonnet","thought_level":"medium"}}`),
		ModelsJSON: []byte(`null`),
	}

	// Switching from HTTP (bound to ws1) to ACP (bound to ws2) aligns Cwd to ws2 and applies overrides.
	savedHTTP := domain.LlmSettingsSnapshotPayload{
		ProviderID: httpProvID,
		Protocol:   llm.ProtocolResponses,
		Model:      "gpt-5",
		Cwd:        &domain.WorkspaceCwd{EnvironmentID: ws1, Path: "/repo"},
	}
	changes, err := ConfigChangesFromView(savedHTTP, acpView, Command{
		Kind:               CommandConfig,
		ProviderID:         acpProvID,
		Resume:             new(true),
		ACPConfigOverrides: map[string]string{"thought_level": "high"},
	})
	if err != nil {
		t.Fatalf("HTTP -> ACP switch: %v", err)
	}
	if changes.Cwd == nil || changes.Cwd.EnvironmentID != ws2 || changes.Cwd.Path != "." {
		t.Fatalf("expected Cwd aligned to ACP env %s:., got %+v", ws2, changes.Cwd)
	}
	if changes.ACPConfigOverrides["thought_level"] != "high" || changes.ACPConfigOverrides["model"] != "sonnet" {
		t.Fatalf("unexpected merged ACP overrides: %+v", changes.ACPConfigOverrides)
	}

	// Replace overrides on the same ACP provider drops previous keys cleanly.
	savedACP := domain.LlmSettingsSnapshotPayload{
		ProviderID:         acpProvID,
		Protocol:           llm.ProtocolACP,
		Model:              "sonnet",
		Cwd:                &domain.WorkspaceCwd{EnvironmentID: ws2, Path: "."},
		ACPConfigOverrides: map[string]string{"model": "sonnet", "thought_level": "high"},
	}
	replaced, err := ConfigChangesFromView(savedACP, acpView, Command{
		Kind:                      CommandConfig,
		Resume:                    new(false),
		ACPConfigOverrides:        map[string]string{"mode": "code"},
		ReplaceACPConfigOverrides: true,
	})
	if err != nil {
		t.Fatalf("replace ACP overrides: %v", err)
	}
	if _, hasOld := replaced.ACPConfigOverrides["thought_level"]; hasOld || replaced.ACPConfigOverrides["mode"] != "code" {
		t.Fatalf("expected replaced overrides to drop old keys: %+v", replaced.ACPConfigOverrides)
	}

	// Reject clear_workspace and mismatched workspace_id on ACP.
	if _, clearErr := ConfigChangesFromView(savedACP, acpView, Command{
		Kind:           CommandConfig,
		Resume:         new(false),
		ClearWorkspace: true,
	}); clearErr == nil {
		t.Fatal("expected clear_workspace to be rejected for ACP provider")
	}
	if _, mismatchErr := ConfigChangesFromView(savedACP, acpView, Command{
		Kind:        CommandConfig,
		Resume:      new(false),
		WorkspaceID: &ws1,
	}); mismatchErr == nil {
		t.Fatal("expected mismatched workspace_id to be rejected for ACP provider")
	}
}
