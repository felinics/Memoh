package turncontrol

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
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
