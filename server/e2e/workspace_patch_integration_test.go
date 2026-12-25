//go:build linux || darwin

package e2e_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

type e2eBeforeWrite struct {
	workspace.VersionedFiles
	before func()
}

type e2eProjectFiles interface {
	workspace.VersionedFiles
	workspace.FileOperations
}

func (f e2eBeforeWrite) WriteIf(ctx context.Context, path string, data []byte, mode fs.FileMode, revision string) (string, error) {
	f.before()
	return f.VersionedFiles.WriteIf(ctx, path, data, mode, revision)
}

func TestMemohdPatchAndRunProject(t *testing.T) {
	f := newMemohdFixture(t)
	root := t.TempDir()
	d := f.startAt(t, f.app.Public.URL, "--file-root", root)
	f.runToEnd(t, d, "true")
	tenant, err := iampub.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	id, err := workspace.ParseWorkspaceID(f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	actor := f.actorID
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), authctxtest.Customer(actor, tenant.UUID(), workspace.DefaultOwnerPermissions()...)), 30*time.Second)
	defer cancel()
	reader := authctx.WithContext(ctx, authctxtest.Customer(actor, tenant.UUID(), workspace.PermRead, workspace.PermTeam))
	ws, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha", "beta"} {
		if err = ws.Files().WriteFile(ctx, name+"/AGENTS.md", []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project, err := ws.WithDir(ctx, filepath.Join(root, "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := ws.WithDir(ctx, "beta")
	if err != nil {
		t.Fatal(err)
	}
	files := project.Files()
	if data, readErr := files.ReadFile(reader, "AGENTS.md"); readErr != nil || string(data) != "alpha" {
		t.Fatalf("context %q %v", data, readErr)
	}
	if _, runErr := project.Command("touch", "unexpected").Output(reader); runErr == nil {
		t.Fatal("reader executed command")
	}
	if err = files.WriteFile(ctx, "old.sh", []byte("#!/bin/sh\nprintf old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = files.WriteFile(ctx, "config", []byte("header\r\nold\r\nend\r\nold\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = files.WriteFile(ctx, "obsolete", []byte("gone"), 0o600); err != nil {
		t.Fatal(err)
	}
	const input = `*** Begin Patch
*** Add File: tests/check.sh
+set -eu
+test "$(./run.sh)" = "new"
+test ! -e obsolete
+test ! -e old.sh
+printf 'passed' > result
*** Update File: old.sh
*** Move to: run.sh
@@
 #!/bin/sh
-printf old
+printf new
*** Update File: config
@@
 header
-old
+first
@@ end
-old
+last
*** End of File
*** Delete File: obsolete
*** End Patch`
	denied, err := patch.Apply(reader, files, input)
	if err == nil || denied == nil || denied.Changes[0].Status != patch.Rejected || denied.Changes[1].Status != patch.Unattempted {
		t.Fatal(denied, err)
	}
	res, err := patch.Apply(ctx, files, input)
	if err != nil || len(res.Changes) != 4 || !res.Changes[1].Moved || res.Changes[2].Added != 2 || res.Changes[3].Removed != 1 {
		t.Fatal(res, err)
	}
	for _, c := range res.Changes {
		if c.Status != patch.Applied || (c.Operation != "delete" && c.Revision == "") {
			t.Fatalf("change: %+v", c)
		}
	}
	if data, readErr := files.ReadFile(ctx, "config"); readErr != nil || string(data) != "header\r\nfirst\r\nend\r\nlast\r\n" {
		t.Fatalf("line endings %q %v", data, readErr)
	}
	if data, readErr := files.ReadFile(ctx, "run.sh"); readErr != nil || string(data) != "#!/bin/sh\nprintf new" {
		t.Fatalf("moved script %q %v", data, readErr)
	}
	if out, runErr := project.Command("sh", "tests/check.sh").CombinedOutput(ctx); runErr != nil {
		t.Fatalf("project check: %q %v", out, runErr)
	}
	if data, readErr := files.ReadFile(reader, "result"); readErr != nil || string(data) != "passed" {
		t.Fatal(string(data), readErr)
	}
	if data, readErr := other.Files().ReadFile(reader, "AGENTS.md"); readErr != nil || string(data) != "beta" {
		t.Fatal(string(data), readErr)
	}
	for _, name := range []string{"beta/result", "alpha/unexpected", "alpha/obsolete"} {
		if _, statErr := os.Stat(filepath.Join(root, name)); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("unexpected %s: %v", name, statErr)
		}
	}
}

func openE2EWorkspace(t *testing.T, f *memohdFixture) (context.Context, workspace.Workspace) {
	t.Helper()
	tenant, err := iampub.ParseTenantID(f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	id, err := workspace.ParseWorkspaceID(f.workspaceID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(authctx.WithContext(t.Context(), authctxtest.Customer(f.actorID, tenant.UUID(), workspace.DefaultOwnerPermissions()...)), 30*time.Second)
	t.Cleanup(cancel)
	ws, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, ws
}

func requireE2EProjectFiles(t *testing.T, ws workspace.Workspace) e2eProjectFiles {
	t.Helper()
	files, ok := ws.Files().(e2eProjectFiles)
	if !ok {
		t.Fatal("expected versioned files and file operations")
	}
	return files
}

func TestMemohdPatchPreflightLeavesProjectUntouched(t *testing.T) {
	f := newMemohdFixture(t)
	root := t.TempDir()
	d := f.startAt(t, f.app.Public.URL, "--file-root", root)
	f.runToEnd(t, d, "true")
	ctx, ws := openE2EWorkspace(t, f)
	files := ws.Files()
	for name, data := range map[string]string{"source": strings.Repeat("repeated\n", 2), "target": "editor\n", "bin": "\x00"} {
		if err := files.WriteFile(ctx, name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const first = "*** Begin Patch\n*** Add File: new/first\n+text\n"
	for _, tc := range []struct {
		body string
		want error
	}{
		{"*** Update File: source\n@@\n-repeated\n+one", patch.ErrConflict},
		{"*** Update File: source\n@@\n-absent\n+one", patch.ErrConflict},
		{"*** Update File: source\n*** Move to: target", patch.ErrConflict},
		{"*** Add File: target\n+x", patch.ErrConflict},
		{"*** Add File: new/first/sub\n+x", patch.ErrConflict},
		{"*** Add File: caf\u00e9\n+one\n*** Add File: cafe\u0301\n+two", patch.ErrConflict},
		{"*** Add File: Caf\u00e9\n+one\n*** Add File: cafe\u0301/sub\n+two", patch.ErrConflict},
		{"*** Delete File: missing", patch.ErrConflict},
		{"*** Delete File: bin", patch.ErrInvalid},
		{"*** Delete File: ../outside", patch.ErrInvalid},
		{"*** Add File: /absolute\n+foo", patch.ErrInvalid},
		{"*** Add File: C:\\test\n+foo", patch.ErrInvalid},
		{"*** Update File: source\n@@\n repeated", patch.ErrInvalid},
		{"*** Update File: source\n@@\n+\x00", patch.ErrInvalid},
		{"*** Add File: large\n+" + strings.Repeat("x", 1<<20), workspace.ErrFileLimit},
	} {
		res, err := patch.Apply(ctx, files, first+tc.body+"\n*** End Patch\n")
		if !errors.Is(err, tc.want) || res != nil && res.Changes[0].Status != patch.Unattempted {
			t.Fatalf("%.48s: %+v %v", tc.body, res, err)
		}
		if _, err = os.Stat(filepath.Join(root, "new")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("preflight created a directory")
		}
	}
	if data, err := files.ReadFile(ctx, "target"); err != nil || string(data) != "editor\n" {
		t.Fatal(string(data), err)
	}
	if _, err := patch.Apply(ctx, files, "*** Begin Patch\n*** Update File: source\n@@\n-repeated\n+last\n*** End of File\n*** End Patch"); err != nil {
		t.Fatal(err)
	}
	if data, err := files.ReadFile(ctx, "source"); err != nil || string(data) != "repeated\nlast\n" {
		t.Fatal(string(data), err)
	}
}

func TestMemohdPatchChecksOriginalMachineAtWriteTime(t *testing.T) {
	for _, name := range []string{"replacement", "revocation"} {
		t.Run(name, func(t *testing.T) {
			f := newMemohdFixture(t)
			original, other := t.TempDir(), t.TempDir()
			for _, dir := range []string{original, other} {
				if err := os.WriteFile(filepath.Join(dir, "source"), []byte("same\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			firstDaemon := f.startAt(t, f.app.Public.URL, "--file-root", original)
			f.runToEnd(t, firstDaemon, "true")
			ctx, ws := openE2EWorkspace(t, f)
			wsID, parseErr := workspace.ParseWorkspaceID(f.workspaceID)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			files := e2eBeforeWrite{requireE2EProjectFiles(t, ws), func() {
				if name == "revocation" {
					tag, execErr := f.pg.Exec(t.Context(), `UPDATE public.ws_workspace_credentials SET revoked_at = now() WHERE workspace_id = $1 AND revoked_at IS NULL`, wsID.UUID())
					if execErr != nil || tag.RowsAffected() != 1 {
						t.Fatalf("revoke credential in db: rows=%d err=%v", tag.RowsAffected(), execErr)
					}
					return
				}
				replacement := *f
				replacement.stateDir = t.TempDir()
				secondDaemon := replacement.startAt(t, f.app.Public.URL, "--file-root", other)
				if code := firstDaemon.wait(t); code != 65 {
					t.Fatalf("superseded daemon exit = %d, want 65", code)
				}
				replacement.runToEnd(t, secondDaemon, "true")
			}}
			res, err := patch.Apply(ctx, files, "*** Begin Patch\n*** Update File: source\n@@\n-same\n+changed\n*** Add File: next\n+new\n*** End Patch")
			if name == "revocation" {
				_ = apperrtest.RequireCode(t, err, workspace.CodeCredentialRevoked)
			} else if !errors.Is(err, workspace.ErrWorkspaceRestarted) {
				t.Fatalf("write after replacement: %v", err)
			}
			if res == nil || len(res.Changes) != 2 || res.Changes[0].Status != patch.Rejected || res.Changes[1].Status != patch.Unattempted {
				t.Fatalf("patch result: %+v", res)
			}
			for _, dir := range []string{original, other} {
				if data, readErr := os.ReadFile(filepath.Join(dir, "source")); readErr != nil || string(data) != "same\n" {
					t.Fatalf("source changed: %q, %v", data, readErr)
				}
				if _, statErr := os.Stat(filepath.Join(dir, "next")); !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("unexpected second edit: %v", statErr)
				}
			}
		})
	}
}

func TestMemohdPatchRejectsIdenticalFileFromAnotherDirectory(t *testing.T) {
	f := newMemohdFixture(t)
	root := t.TempDir()
	d := f.startAt(t, f.app.Public.URL, "--file-root", root)
	f.runToEnd(t, d, "true")
	ctx, ws := openE2EWorkspace(t, f)
	files := requireE2EProjectFiles(t, ws)
	for _, name := range []string{"alpha/file", "beta/file"} {
		if err := files.WriteFile(ctx, name, []byte("same\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	v, err := files.ReadVersion(ctx, "alpha/file")
	if err != nil {
		t.Fatal(err)
	}
	wrapped := e2eBeforeWrite{files, func() {
		if renameErr := files.Rename(ctx, "alpha", "original"); renameErr != nil {
			t.Fatal(renameErr)
		}
		if renameErr := files.Rename(ctx, "beta", "alpha"); renameErr != nil {
			t.Fatal(renameErr)
		}
	}}
	res, err := patch.Apply(ctx, wrapped, "*** Begin Patch\n*** Update File: alpha/file\n@@\n-same\n+wrong\n*** End Patch")
	if !errors.Is(err, patch.ErrConflict) || res.Changes[0].Status != patch.Conflict {
		t.Fatal(res, err)
	}
	if err = files.RemoveIf(ctx, "alpha/file", v.Revision); !errors.Is(err, workspace.ErrRevisionConflict) {
		t.Fatal(err)
	}
	if err = files.MoveFile(ctx, "alpha/file", "moved", v.Revision); !errors.Is(err, workspace.ErrRevisionConflict) {
		t.Fatal(err)
	}
	for _, name := range []string{"original/file", "alpha/file"} {
		if data, readErr := files.ReadFile(ctx, name); readErr != nil || string(data) != "same\n" {
			t.Fatal(name, string(data), readErr)
		}
	}
}

func TestMemohdPatchStopsAfterConflictingStep(t *testing.T) {
	for _, scenario := range []string{"conflict", "moved"} {
		t.Run(scenario, func(t *testing.T) {
			f := newMemohdFixture(t)
			root := t.TempDir()
			d := f.startAt(t, f.app.Public.URL, "--file-root", root)
			f.runToEnd(t, d, "true")
			ctx, ws := openE2EWorkspace(t, f)
			files := requireE2EProjectFiles(t, ws)
			if err := files.WriteFile(ctx, "source", []byte("initial\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			path, move := "source", ""
			if scenario == "moved" {
				path, move = "destination", "*** Move to: destination\n"
			}
			current := filepath.Join(root, path)
			wrapped := e2eBeforeWrite{files, func() {
				if err := os.WriteFile(current, []byte("editor\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}}
			res, err := patch.Apply(ctx, wrapped, "*** Begin Patch\n*** Add File: first\n+done\n*** Update File: source\n"+move+"@@\n-initial\n+updated\n*** Add File: last\n+never\n*** End Patch")
			if !errors.Is(err, patch.ErrConflict) || res == nil || len(res.Changes) != 3 || res.Changes[0].Status != patch.Applied || res.Changes[1].Status != patch.Conflict || res.Changes[1].Moved != (scenario == "moved") || res.Changes[2].Status != patch.Unattempted {
				t.Fatal(res, err)
			}
			if data, readErr := os.ReadFile(filepath.Join(root, "first")); readErr != nil || string(data) != "done\n" {
				t.Fatal(string(data), readErr)
			}
			if data, readErr := files.ReadFile(ctx, path); readErr != nil || string(data) != "editor\n" {
				t.Fatal(string(data), readErr)
			}
			if _, statErr := files.Stat(ctx, "last"); !errors.Is(statErr, fs.ErrNotExist) {
				t.Fatal(statErr)
			}
		})
	}
}

func TestMemohdPatchRejectsSubstitutedProjectDirectory(t *testing.T) {
	f := newMemohdFixture(t)
	root := t.TempDir()
	d := f.startAt(t, f.app.Public.URL, "--file-root", root)
	f.runToEnd(t, d, "true")
	ctx, ws := openE2EWorkspace(t, f)
	for _, name := range []string{"alpha/src/file", "beta/file"} {
		if err := ws.Files().WriteFile(ctx, name, []byte("same\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project, err := ws.WithDir(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	files := requireE2EProjectFiles(t, project)
	v, err := files.ReadVersion(ctx, "src/file")
	if err != nil {
		t.Fatal(err)
	}
	wrapped := e2eBeforeWrite{files, func() {
		src := filepath.Join(root, "alpha", "src")
		if renameErr := os.Rename(src, src+".old"); renameErr != nil {
			t.Fatal(renameErr)
		}
		if linkErr := os.Symlink("../beta", src); linkErr != nil {
			t.Fatal(linkErr)
		}
	}}
	res, err := patch.Apply(ctx, wrapped, "*** Begin Patch\n*** Update File: src/file\n@@\n-same\n+wrong\n*** End Patch")
	if !errors.Is(err, patch.ErrConflict) || res.Changes[0].Status != patch.Conflict {
		t.Fatal(res, err)
	}
	if _, err = files.CreateFile(ctx, "src/new/file", nil, 0o600); !errors.Is(err, workspace.ErrRevisionConflict) {
		t.Fatal(err)
	}
	if err = files.MoveFile(ctx, "src.old/file", "src/new", v.Revision); !errors.Is(err, workspace.ErrRevisionConflict) {
		t.Fatal(err)
	}
	if err = files.RemoveIf(ctx, "src/file", v.Revision); !errors.Is(err, workspace.ErrRevisionConflict) {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha/src.old/file", "beta/file"} {
		if data, readErr := ws.Files().ReadFile(ctx, name); readErr != nil || string(data) != "same\n" {
			t.Fatalf("%s changed: %q %v", name, data, readErr)
		}
	}
	if _, err = ws.Files().Stat(ctx, "beta/new"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}
