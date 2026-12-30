package sessionoperator

import (
	"maps"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestMergeSpawnACPOverridesPrecedenceAndIsolation(t *testing.T) {
	t.Parallel()
	provA := llm.NewProviderID()
	parent := domain.LlmSettingsSnapshotPayload{
		ProviderID:         provA,
		Protocol:           llm.ProtocolACP,
		Model:              "claude-sonnet",
		ACPConfigOverrides: map[string]string{"model": "claude-sonnet", "mode": "plan", "thought_level": "medium"},
	}

	t.Run("full inherit clones parent map", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{
			ProviderID:         provA,
			Protocol:           llm.ProtocolACP,
			Model:              "claude-sonnet",
			ACPConfigOverrides: map[string]string{"model": "provider-default", "mode": "default"},
		}
		if err := mergeSpawnACPOverrides(&child, &parent, true, "", nil); err != nil {
			t.Fatal(err)
		}
		if child.Model != "claude-sonnet" || child.ACPConfigOverrides["mode"] != "plan" || child.ACPConfigOverrides["thought_level"] != "medium" {
			t.Fatalf("unexpected inherited settings: %+v", child)
		}
		child.ACPConfigOverrides["mode"] = "mutated"
		if parent.ACPConfigOverrides["mode"] != "plan" {
			t.Fatal("mutating child overrides mutated parent map")
		}
	})

	t.Run("same provider partial override preserves sibling keys", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{
			ProviderID:         provA,
			Protocol:           llm.ProtocolACP,
			Model:              "claude-sonnet",
			ACPConfigOverrides: map[string]string{"mode": "default"},
		}
		if err := mergeSpawnACPOverrides(&child, &parent, true, "", map[string]string{"thought_level": "high"}); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"model": "claude-sonnet", "mode": "plan", "thought_level": "high"}
		if !maps.Equal(child.ACPConfigOverrides, want) {
			t.Fatalf("got %v, want %v", child.ACPConfigOverrides, want)
		}
		if parent.ACPConfigOverrides["thought_level"] != "medium" {
			t.Fatal("override mutated parent map")
		}
	})

	t.Run("explicit model syncs and matches identical override", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{
			ProviderID: provA,
			Protocol:   llm.ProtocolACP,
			Model:      "claude-opus",
		}
		if err := mergeSpawnACPOverrides(&child, &parent, true, "claude-opus", map[string]string{"model": "claude-opus"}); err != nil {
			t.Fatal(err)
		}
		if child.Model != "claude-opus" || child.ACPConfigOverrides["model"] != "claude-opus" {
			t.Fatalf("model did not stay synced: %+v", child)
		}
	})

	t.Run("acp config model syncs when model omitted", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{
			ProviderID: provA,
			Protocol:   llm.ProtocolACP,
		}
		if err := mergeSpawnACPOverrides(&child, &parent, true, "", map[string]string{"model": "claude-haiku"}); err != nil {
			t.Fatal(err)
		}
		if child.Model != "claude-haiku" || child.ACPConfigOverrides["model"] != "claude-haiku" {
			t.Fatalf("override model did not sync: %+v", child)
		}
	})

	t.Run("conflicting model and override rejected", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{ProviderID: provA, Protocol: llm.ProtocolACP, Model: "claude-opus"}
		err := mergeSpawnACPOverrides(&child, &parent, true, "claude-opus", map[string]string{"model": "claude-haiku"})
		_ = apperrtest.RequireViolation(t, err, "acp_config_overrides", apperr.ViolationConflict)

		err = mergeSpawnACPOverrides(&child, &parent, true, "claude-opus", map[string]string{"model": ""})
		_ = apperrtest.RequireViolation(t, err, "acp_config_overrides", apperr.ViolationConflict)
	})

	t.Run("switch ACP provider drops previous client options", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{
			ProviderID:         llm.NewProviderID(),
			Protocol:           llm.ProtocolACP,
			Model:              "target-model",
			ACPConfigOverrides: map[string]string{"model": "target-model", "target_opt": "on"},
		}
		if err := mergeSpawnACPOverrides(&child, &parent, false, "", nil); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{"model": "target-model", "target_opt": "on"}
		if !maps.Equal(child.ACPConfigOverrides, want) {
			t.Fatalf("got %v, want %v (must not leak parent options)", child.ACPConfigOverrides, want)
		}
	})

	t.Run("switch ACP to HTTP clears options and rejects explicit overrides", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{
			ProviderID:         llm.NewProviderID(),
			Protocol:           llm.ProtocolResponses,
			Model:              "gpt-5",
			ACPConfigOverrides: map[string]string{"mode": "plan"},
		}
		if err := mergeSpawnACPOverrides(&child, &parent, false, "", nil); err != nil {
			t.Fatal(err)
		}
		if child.ACPConfigOverrides != nil {
			t.Fatalf("expected HTTP overrides cleared, got %v", child.ACPConfigOverrides)
		}
		err := mergeSpawnACPOverrides(&child, &parent, false, "", map[string]string{"mode": "plan"})
		_ = apperrtest.RequireViolation(t, err, "acp_config_overrides", apperr.ViolationNotAllowed)
	})

	t.Run("duplicate normalized override key rejected", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{ProviderID: provA, Protocol: llm.ProtocolACP}
		paddedKey := " mode "
		overrides := map[string]string{"mode": "plan"}
		overrides[paddedKey] = "edit"
		err := mergeSpawnACPOverrides(&child, &parent, true, "", overrides)
		_ = apperrtest.RequireViolation(t, err, "acp_config_overrides", apperr.ViolationConflict)
	})
}

func TestBindSpawnWorkspaceRules(t *testing.T) {
	t.Parallel()
	wsA := workspace.NewWorkspaceID().String()
	wsB := workspace.NewWorkspaceID().String()

	t.Run("explicit same workspace preserves parent directory", func(t *testing.T) {
		t.Parallel()
		parent := domain.LlmSettingsSnapshotPayload{
			Protocol: llm.ProtocolResponses,
			Cwd:      &domain.WorkspaceCwd{EnvironmentID: wsA, Path: "/repo/services/api"},
		}
		child := domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses}
		wsID, err := bindSpawnWorkspace(&child, &parent, &wsA, nil)
		if err != nil {
			t.Fatal(err)
		}
		if wsID.String() != wsA || child.Cwd == nil || child.Cwd.Path != "/repo/services/api" {
			t.Fatalf("expected preserved parent dir, got ws=%s cwd=%+v", wsID, child.Cwd)
		}
	})

	t.Run("ACP default dot does not override parent directory on same env", func(t *testing.T) {
		t.Parallel()
		parent := domain.LlmSettingsSnapshotPayload{
			Protocol: llm.ProtocolACP,
			Cwd:      &domain.WorkspaceCwd{EnvironmentID: wsA, Path: "apps/server"},
		}
		child := domain.LlmSettingsSnapshotPayload{
			Protocol: llm.ProtocolACP,
			Cwd:      &domain.WorkspaceCwd{EnvironmentID: wsA, Path: "."},
		}
		wsID, err := bindSpawnWorkspace(&child, &parent, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if wsID.String() != wsA || child.Cwd == nil || child.Cwd.Path != "apps/server" {
			t.Fatalf("expected parent dir preserved over ACP default dot, got ws=%s cwd=%+v", wsID, child.Cwd)
		}
	})

	t.Run("switching workspace drops old path", func(t *testing.T) {
		t.Parallel()
		parent := domain.LlmSettingsSnapshotPayload{
			Protocol: llm.ProtocolResponses,
			Cwd:      &domain.WorkspaceCwd{EnvironmentID: wsA, Path: "/old/abs/path"},
		}
		child := domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses}
		wsID, err := bindSpawnWorkspace(&child, &parent, &wsB, nil)
		if err != nil {
			t.Fatal(err)
		}
		if wsID.String() != wsB || child.Cwd == nil || child.Cwd.Path != "." {
			t.Fatalf("expected default dir on env switch, got ws=%s cwd=%+v", wsID, child.Cwd)
		}
	})

	t.Run("ACP workspace mismatch rejected", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{
			Protocol: llm.ProtocolACP,
			Cwd:      &domain.WorkspaceCwd{EnvironmentID: wsA, Path: "."},
		}
		_, err := bindSpawnWorkspace(&child, nil, &wsB, nil)
		_ = apperrtest.RequireViolation(t, err, "workspace_id", apperr.ViolationConflict)
	})

	t.Run("orphan working directory rejected", func(t *testing.T) {
		t.Parallel()
		child := domain.LlmSettingsSnapshotPayload{Protocol: llm.ProtocolResponses}
		_, err := bindSpawnWorkspace(&child, nil, nil, new("sub"))
		_ = apperrtest.RequireViolation(t, err, "workspace_id", apperr.ViolationRequired)
	})
}

func TestCheckSubagentWorkspaceBinding(t *testing.T) {
	t.Parallel()
	ws := &domain.WorkspaceCwd{EnvironmentID: workspace.NewWorkspaceID().String(), Path: "."}
	if err := turncontrol.CheckSubagentWorkspaceBinding(nil, nil); err != nil {
		t.Fatalf("text-only delegation rejected: %v", err)
	}
	if err := turncontrol.CheckSubagentWorkspaceBinding(ws, ws); err != nil {
		t.Fatalf("workspace parent to workspace child rejected: %v", err)
	}
	if err := turncontrol.CheckSubagentWorkspaceBinding(ws, nil); err != nil {
		t.Fatalf("workspace parent to text-only child rejected: %v", err)
	}
	err := turncontrol.CheckSubagentWorkspaceBinding(nil, ws)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeInvalidInput)
}

func TestValidateSpawnTitle(t *testing.T) {
	t.Parallel()
	got, err := validateSpawnTitle("  ops session  ")
	if err != nil || got != "ops session" {
		t.Fatalf("got=%q err=%v", got, err)
	}
	got, err = validateSpawnTitle("   ")
	if err != nil || got != "" {
		t.Fatalf("blank should normalize to empty: got=%q err=%v", got, err)
	}
	for _, bad := range []string{"line1\nline2", "bad\x00name", strings.Repeat("a", 201)} {
		if _, err = validateSpawnTitle(bad); err == nil {
			t.Fatalf("expected invalid title %q to fail", bad)
		}
	}
}
