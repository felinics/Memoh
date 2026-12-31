//go:build linux || darwin

package e2e_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/e2e/harness/workspacedevice"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
)

type e2eBeforeWrite struct {
	workspace.FileSystem
	before func()
}

// Let an editor intervene after a confirmed step, before the next source check.
type e2eAfterStep struct {
	workspace.FileSystem
	after func(string)
}

func (f e2eBeforeWrite) WriteFile(ctx context.Context, path string, data []byte, mode fs.FileMode) error {
	f.before()
	return f.FileSystem.WriteFile(ctx, path, data, mode)
}

func (f e2eAfterStep) CreateExclusive(ctx context.Context, path string, data []byte, mode fs.FileMode) error {
	if err := f.FileSystem.CreateExclusive(ctx, path, data, mode); err != nil {
		return err
	}
	f.after(path)
	return nil
}

func (f e2eAfterStep) RenameExclusive(ctx context.Context, from, to string) error {
	if err := f.FileSystem.RenameExclusive(ctx, from, to); err != nil {
		return err
	}
	f.after(to)
	return nil
}

func TestMemohdPatchAndRunProject(t *testing.T) {
	t.Run("declared capabilities", func(t *testing.T) { patchAndRunProject(t, true) })
	t.Run("filesystem", func(t *testing.T) { patchAndRunProject(t, false) })
}

func patchAndRunProject(t *testing.T, declared bool) {
	t.Helper()
	f := newMemohdFixture(t)
	root := t.TempDir()
	ctx, ws, _ := f.startFileWorkspace(t, root)
	tenant, _ := f.workspaceIDs(t)
	unscoped := authctxtest.WithCustomer(ctx, f.actorID, tenant.UUID())
	for _, name := range []string{"alpha", "beta"} {
		if err := ws.Files().WriteFile(ctx, name+"/AGENTS.md", []byte(name), 0o600); err != nil {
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
	if declared {
		if _, ok := files.(workspace.FileCapabilityReader); !ok {
			t.Fatal("missing file capability declaration")
		}
	} else {
		// Expose only the operations available on a plain file system.
		files = struct{ workspace.FileSystem }{files}
	}
	if data, readErr := files.ReadFile(ctx, "AGENTS.md"); readErr != nil || string(data) != "alpha" {
		t.Fatalf("context %q %v", data, readErr)
	}
	if _, runErr := project.Command("touch unexpected").Output(unscoped); runErr == nil {
		t.Fatal("unscoped caller executed command")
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
	denied, err := patch.Apply(unscoped, files, input)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	if denied == nil || !slices.Equal(denied.Changes, []patch.Change{
		{Operation: "add", Status: patch.Rejected},
		{Operation: "move", Status: patch.Unattempted},
		{Operation: "update", Status: patch.Unattempted},
		{Operation: "delete", Status: patch.Unattempted},
	}) {
		t.Fatal(denied, err)
	}
	if _, statErr := os.Lstat(filepath.Join(root, "alpha/tests")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("unscoped caller created the test directory: %v", statErr)
	}
	res, err := patch.Apply(ctx, files, input)
	if err != nil || res == nil {
		t.Fatal(res, err)
	}
	want := []patch.Change{
		{Operation: "add", Status: patch.Applied, Added: 5},
		{Operation: "move", Status: patch.Applied, Moved: true, Added: 1, Removed: 1},
		{Operation: "update", Status: patch.Applied, Added: 2, Removed: 2},
		{Operation: "delete", Status: patch.Applied, Removed: 1},
	}
	if !slices.Equal(res.Changes, want) {
		t.Fatalf("project changes: %+v, want %+v", res.Changes, want)
	}
	for name, mode := range map[string]fs.FileMode{"run.sh": 0o700, "config": 0o600} {
		info, statErr := files.Stat(ctx, name)
		if statErr != nil || info.Mode != mode {
			t.Fatalf("%s mode: %v, want %v: %v", name, info.Mode, mode, statErr)
		}
	}
	if data, readErr := files.ReadFile(ctx, "config"); readErr != nil || string(data) != "header\r\nfirst\r\nend\r\nlast\r\n" {
		t.Fatalf("line endings %q %v", data, readErr)
	}
	if data, readErr := files.ReadFile(ctx, "run.sh"); readErr != nil || string(data) != "#!/bin/sh\nprintf new" {
		t.Fatalf("moved script %q %v", data, readErr)
	}
	if out, runErr := project.Command("sh tests/check.sh").Output(ctx); runErr != nil {
		t.Fatalf("project check: %q %v", out, runErr)
	}
	if data, readErr := files.ReadFile(ctx, "result"); readErr != nil || string(data) != "passed" {
		t.Fatal(string(data), readErr)
	}
	if data, readErr := other.Files().ReadFile(ctx, "AGENTS.md"); readErr != nil || string(data) != "beta" {
		t.Fatal(string(data), readErr)
	}
	for _, name := range []string{"beta/result", "beta/tests", "beta/run.sh", "alpha/unexpected", "alpha/old.sh", "alpha/obsolete"} {
		if _, statErr := os.Lstat(filepath.Join(root, name)); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("unexpected %s: %v", name, statErr)
		}
	}
}

func (f *memohdFixture) startFileWorkspace(t *testing.T, root string) (context.Context, workspace.Workspace, *workspaceTestProcess) {
	t.Helper()
	d := f.startAt(t, f.app.Public.URL, "--file-root", root)
	f.runToEnd(t, d, "true")
	tenant, id := f.workspaceIDs(t)
	owner := authctxtest.WithCustomer(t.Context(), f.actorID, tenant.UUID(), workspace.PermUse)
	ctx, cancel := context.WithTimeout(owner, 30*time.Second)
	t.Cleanup(cancel)
	ws, err := f.app.Assembly.Workspace.API().Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return ctx, ws, d
}

func openMemohdProject(t *testing.T) (context.Context, workspace.FileSystem, string) {
	t.Helper()
	f := newMemohdFixture(t)
	root := t.TempDir()
	ctx, ws, _ := f.startFileWorkspace(t, root)
	return ctx, ws.Files(), root
}

func TestMemohdFileRangesIdentifyTheWholeFile(t *testing.T) {
	ctx, files, root := openMemohdProject(t)
	reads, ok := files.(workspace.FileOperations)
	if !ok {
		t.Fatal("expected range reads")
	}
	if err := files.CreateExclusive(ctx, "note", []byte("abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(offset int64, want string) string {
		t.Helper()
		r, err := reads.ReadRange(ctx, "note", offset, 3)
		if err != nil || r.Revision == "" || string(r.Data) != want || r.Info.Name != "note" || r.Info.Size != 6 || r.Info.Mode != 0o600 {
			t.Fatalf("range at %d: %q, %+v, revision present=%t: %v", offset, r.Data, r.Info, r.Revision != "", err)
		}
		return r.Revision
	}
	first := read(0, "abc")
	if read(3, "def") != first || read(6, "") != first {
		t.Fatal("unchanged ranges disagree on their source")
	}
	// Change only bytes outside the requested range, without replacing the file.
	if err := os.WriteFile(filepath.Join(root, "note"), []byte("abcXYZ"), 0o600); err != nil {
		t.Fatal(err)
	}
	edited := read(0, "abc")
	if edited == first || read(3, "XYZ") != edited {
		t.Fatal("range did not identify the full edited contents")
	}
	if err := files.RenameExclusive(ctx, "note", "original"); err != nil {
		t.Fatal(err)
	}
	if err := files.CreateExclusive(ctx, "note", []byte("abcXYZ"), 0o600); err != nil {
		t.Fatal(err)
	}
	if read(3, "XYZ") == edited {
		t.Fatal("identical replacement still matched the original ranges")
	}
}

func TestMemohdExclusiveEditsAndDirectoryCursor(t *testing.T) {
	ctx, files, root := openMemohdProject(t)
	reads, ok := files.(workspace.FileOperations)
	if !ok {
		t.Fatal("expected directory paging")
	}
	for _, name := range []string{"dir/a", "dir/b"} {
		if err := files.CreateExclusive(ctx, name, []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	page, err := reads.ReadDirPage(ctx, "dir", "", 1)
	if err != nil || len(page.Entries) != 1 || page.Entries[0].Name != "a" || page.NextCursor == "" {
		t.Fatal(page, err)
	}
	if err = files.CreateExclusive(ctx, "dir/b", []byte("replacement"), 0o700); !errors.Is(err, fs.ErrExist) {
		t.Fatal("create at occupied path", err)
	}
	if err = files.RenameExclusive(ctx, "dir/a", "dir/b"); !errors.Is(err, fs.ErrExist) {
		t.Fatal("move to occupied path", err)
	}
	if err = files.Remove(ctx, "dir"); !errors.Is(err, fs.ErrExist) {
		t.Fatal("remove nonempty directory", err)
	}
	for _, name := range []string{"dir/a", "dir/b"} {
		if data, readErr := os.ReadFile(filepath.Join(root, name)); readErr != nil || string(data) != name {
			t.Fatalf("%s changed: %q %v", name, data, readErr)
		}
	}
	last, err := reads.ReadDirPage(ctx, "dir", page.NextCursor, 1)
	if err != nil || len(last.Entries) != 1 || last.Entries[0].Name != "b" || last.NextCursor != "" {
		t.Fatal(last, err)
	}
	if err = files.RenameExclusive(ctx, "dir/b", "dir/c"); err != nil {
		t.Fatal(err)
	}
	if _, err = reads.ReadDirPage(ctx, "dir", page.NextCursor, 1); !errors.Is(err, workspace.ErrRevisionConflict) {
		t.Fatal("stale directory cursor", err)
	}
}

func TestMemohdPatchPreflightLeavesProjectUntouched(t *testing.T) {
	ctx, files, root := openMemohdProject(t)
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
		{"*** Update File: source\n@@ missing\n-repeated\n+one", patch.ErrConflict},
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
	if data, err := files.ReadFile(ctx, "source"); err != nil || string(data) != strings.Repeat("repeated\n", 2) {
		t.Fatalf("preflight modified source: %q %v", data, err)
	}
	firstRes, err := patch.Apply(ctx, files, "*** Begin Patch\n*** Update File: source\n@@\n-repeated\n+one\n*** End Patch")
	if err != nil || firstRes == nil || !slices.Equal(firstRes.Changes, []patch.Change{{Operation: "update", Status: patch.Applied, Added: 1, Removed: 1}}) {
		t.Fatalf("first sequential match failed: %+v %v", firstRes, err)
	}
	if data, readErr := files.ReadFile(ctx, "source"); readErr != nil || string(data) != "one\nrepeated\n" {
		t.Fatalf("expected first line replaced and second preserved: %q %v", data, readErr)
	}
	if _, err := patch.Apply(ctx, files, "*** Begin Patch\n*** Update File: source\n@@\n-repeated\n+last\n*** End of File\n*** End Patch"); err != nil {
		t.Fatal(err)
	}
	if data, err := files.ReadFile(ctx, "source"); err != nil || string(data) != "one\nlast\n" {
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
			ctx, ws, firstDaemon := f.startFileWorkspace(t, original)
			_, wsID := f.workspaceIDs(t)
			files := e2eBeforeWrite{ws.Files(), func() {
				if name == "revocation" {
					tag, execErr := f.pg.Exec(t.Context(), `UPDATE public.ws_workspace_credentials SET revoked_at = now() WHERE workspace_id = $1 AND revoked_at IS NULL`, wsID.UUID())
					if execErr != nil || tag.RowsAffected() != 1 {
						t.Fatalf("revoke credential in db: rows=%d err=%v", tag.RowsAffected(), execErr)
					}
					return
				}
				replacement := *f
				replacement.stateDir, replacement.home = t.TempDir(), t.TempDir()
				secondDaemon := replacement.startAt(t, f.app.Public.URL, "--file-root", other)
				workspacedevice.Standby(t, firstDaemon.owner)
				if replacement.binding == f.binding {
					t.Fatal("replacement did not rotate the binding")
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

func TestMemohdPatchCannotDistinguishIdenticalReplacement(t *testing.T) {
	ctx, files, root := openMemohdProject(t)
	for _, name := range []string{"alpha/file", "beta/file"} {
		if err := files.CreateExclusive(ctx, name, []byte("same\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wrapped := e2eAfterStep{files, func(path string) {
		if path != "first" {
			t.Fatalf("unexpected step: %s", path)
		}
		if renameErr := files.RenameExclusive(ctx, "alpha", "original"); renameErr != nil {
			t.Fatal(renameErr)
		}
		if renameErr := files.RenameExclusive(ctx, "beta", "alpha"); renameErr != nil {
			t.Fatal(renameErr)
		}
	}}
	res, err := patch.Apply(ctx, wrapped, "*** Begin Patch\n*** Add File: first\n+done\n*** Update File: alpha/file\n@@\n-same\n+changed\n*** End Patch")
	if err != nil || res == nil || !slices.Equal(res.Changes, []patch.Change{
		{Operation: "add", Status: patch.Applied, Added: 1},
		{Operation: "update", Status: patch.Applied, Added: 1, Removed: 1},
	}) {
		t.Fatal(res, err)
	}
	for name, want := range map[string]string{"first": "done\n", "original/file": "same\n", "alpha/file": "changed\n"} {
		if data, readErr := os.ReadFile(filepath.Join(root, name)); readErr != nil || string(data) != want {
			t.Fatal(name, string(data), readErr)
		}
	}
}

func TestMemohdPatchStopsAfterConflictingStep(t *testing.T) {
	const update = "*** Update File: source\n"
	const move = update + "*** Move to: destination\n"
	const hunk = "@@\n-initial\n+updated\n"
	for _, tc := range []struct {
		name, edit, operation string
		moved                 bool
	}{
		{"conflict", update + hunk, "update", false},
		{"permissions", update + hunk, "update", false},
		{"delete", "*** Delete File: source\n", "delete", false},
		{"before move", move, "move", false},
		{"moved", move + hunk, "move", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, files, root := openMemohdProject(t)
			if err := files.WriteFile(ctx, "source", []byte("initial\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			step, path, absent := "first", "source", "destination"
			if tc.moved {
				step, path, absent = "destination", "destination", "source"
			}
			// Keep the length unchanged so a size check alone cannot detect the edit.
			want, mode := "outside\n", fs.FileMode(0o600)
			if tc.name == "permissions" {
				want, mode = "initial\n", 0o700
			}
			current := filepath.Join(root, path)
			wrapped := e2eAfterStep{files, func(completed string) {
				if completed != step {
					return
				}
				if tc.name == "permissions" {
					if err := os.Chmod(current, mode); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(current, []byte(want), mode); err != nil {
					t.Fatal(err)
				}
			}}
			res, err := patch.Apply(ctx, wrapped, "*** Begin Patch\n*** Add File: first\n+done\n"+tc.edit+"*** Add File: last\n+never\n*** End Patch")
			if !errors.Is(err, patch.ErrConflict) || res == nil || !slices.Equal(res.Changes, []patch.Change{
				{Operation: "add", Status: patch.Applied, Added: 1},
				{Operation: tc.operation, Status: patch.Conflict, Moved: tc.moved},
				{Operation: "add", Status: patch.Unattempted},
			}) {
				t.Fatal(res, err)
			}
			if data, readErr := os.ReadFile(filepath.Join(root, "first")); readErr != nil || string(data) != "done\n" {
				t.Fatal(string(data), readErr)
			}
			if data, readErr := files.ReadFile(ctx, path); readErr != nil || string(data) != want {
				t.Fatal(string(data), readErr)
			}
			if info, statErr := files.Stat(ctx, path); statErr != nil || info.Mode != mode {
				t.Fatalf("%s mode = %v, want %v: %v", path, info.Mode, mode, statErr)
			}
			for _, name := range []string{absent, "last"} {
				if _, statErr := files.Stat(ctx, name); !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("unexpected %s: %v", name, statErr)
				}
			}
		})
	}
}

func TestMemohdPatchRejectsSubstitutedProjectDirectory(t *testing.T) {
	f := newMemohdFixture(t)
	root := t.TempDir()
	ctx, ws, _ := f.startFileWorkspace(t, root)
	for _, name := range []string{"alpha/src/file", "beta/file"} {
		if err := ws.Files().WriteFile(ctx, name, []byte("same\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project, err := ws.WithDir(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	files := project.Files()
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
	if !errors.Is(err, patch.ErrConflict) || !errors.Is(err, workspace.ErrRevisionConflict) || res == nil || !slices.Equal(res.Changes, []patch.Change{{Operation: "update", Status: patch.Conflict}}) {
		t.Fatal(res, err)
	}
	if err = files.CreateExclusive(ctx, "src/new/file", nil, 0o600); !errors.Is(err, workspace.ErrRevisionConflict) {
		t.Fatal(err)
	}
	if err = files.RenameExclusive(ctx, "src.old/file", "src/new"); !errors.Is(err, workspace.ErrRevisionConflict) {
		t.Fatal(err)
	}
	if err = files.Remove(ctx, "src/file"); !errors.Is(err, workspace.ErrRevisionConflict) {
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

func TestMemohdHomeWorkspaceProtectsPrivatePaths(t *testing.T) {
	f := newMemohdFixture(t)
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	serviceDirRel := ".config/memohd/service"
	credRel := ".local/state/memoh/credentials"
	if runtime.GOOS == "darwin" {
		serviceDirRel = "Library/Application Support/memohd/service"
		credRel = "Library/Application Support/memoh/credentials"
	}
	serviceParentRel := filepath.ToSlash(filepath.Dir(serviceDirRel))
	credParentRel := filepath.ToSlash(filepath.Dir(credRel))
	serviceDir := filepath.Join(home, filepath.FromSlash(serviceDirRel))
	f.stateDir = filepath.Join(serviceDir, f.workspaceID)
	if err = os.MkdirAll(f.stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sshKeyRel := ".ssh/id_test"
	sshKeyPath := filepath.Join(home, filepath.FromSlash(sshKeyRel))
	if err = os.MkdirAll(filepath.Dir(sshKeyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(sshKeyPath, []byte("private-ssh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cliCfgRel := ".config/memoh/config.json"
	cliCfgPath := filepath.Join(home, filepath.FromSlash(cliCfgRel))
	if err = os.MkdirAll(filepath.Dir(cliCfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(cliCfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	credFileRel := credRel + "/secret"
	credFilePath := filepath.Join(home, filepath.FromSlash(credFileRel))
	if err = os.MkdirAll(filepath.Dir(credFilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(credFilePath, []byte("fake-cred\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	privateDirs := []string{".ssh", ".config/memoh", serviceDirRel, serviceDirRel + "/" + f.workspaceID, credRel}
	privateFiles := []string{sshKeyRel, cliCfgRel, serviceDirRel + "/" + f.workspaceID + "/identity.json", credFileRel}

	openHome := func() (context.Context, workspace.Workspace, *workspaceTestProcess) {
		t.Helper()
		d := f.startAtWithHome(t, home, f.app.Public.URL, "--workdir", home, "--file-root", home)
		pwdProc := f.runToEnd(t, d, "pwd")
		requireProcessExit(t, pwdProc, 0)
		pwdOut := drainOutput(f.asOwner(), t, f.processes, f.workspaceID, pwdProc.GetExecutionId(), 0)
		if gotDir := strings.TrimSpace(normalizePTY(pwdOut.data)); gotDir != home {
			t.Fatalf("default command directory = %q, want %q", gotDir, home)
		}
		tenant, wsID := f.workspaceIDs(t)
		owner := authctxtest.WithCustomer(t.Context(), f.actorID, tenant.UUID(), workspace.PermUse)
		ctx, cancel := context.WithTimeout(owner, 30*time.Second)
		t.Cleanup(cancel)
		ws, openErr := f.app.Assembly.Workspace.API().Open(ctx, wsID)
		if openErr != nil {
			t.Fatal(openErr)
		}
		return ctx, ws, d
	}

	listAll := func(ctx context.Context, ops workspace.FileOperations, dir string) []workspace.FileInfo {
		t.Helper()
		var out []workspace.FileInfo
		cursor := ""
		for {
			page, listErr := ops.ReadDirPage(ctx, dir, cursor, 10)
			if listErr != nil {
				t.Fatalf("ReadDirPage(%q) = %v", dir, listErr)
			}
			out = append(out, page.Entries...)
			if page.NextCursor == "" {
				return out
			}
			cursor = page.NextCursor
		}
	}

	checkPrivateBoundary := func(ctx context.Context, ws workspace.Workspace) {
		t.Helper()
		files := ws.Files()
		ops, ok := files.(workspace.FileOperations)
		if !ok {
			t.Fatal("expected directory paging operations")
		}
		for _, filePath := range privateFiles {
			if _, readErr := files.ReadFile(ctx, filePath); !errors.Is(readErr, fs.ErrPermission) {
				t.Fatalf("ReadFile(%q) = %v, want permission error", filePath, readErr)
			}
			if _, statErr := files.Stat(ctx, filePath); !errors.Is(statErr, fs.ErrPermission) {
				t.Fatalf("Stat(%q) = %v, want permission error", filePath, statErr)
			}
		}
		for _, dirPath := range privateDirs {
			if _, listErr := ops.ReadDirPage(ctx, dirPath, "", 10); !errors.Is(listErr, fs.ErrPermission) {
				t.Fatalf("ReadDirPage(%q) = %v, want permission error", dirPath, listErr)
			}
			derived, withErr := ws.WithDir(ctx, filepath.Join(home, filepath.FromSlash(dirPath)))
			if withErr != nil {
				t.Fatalf("WithDir(%q) = %v", dirPath, withErr)
			}
			if _, statErr := derived.Files().Stat(ctx, "."); !errors.Is(statErr, fs.ErrPermission) {
				t.Fatalf("WithDir(%q).Files().Stat(\".\") = %v, want permission error", dirPath, statErr)
			}
			derivedOps, derivedOK := derived.Files().(workspace.FileOperations)
			if !derivedOK {
				t.Fatal("expected derived directory paging operations")
			}
			if _, listErr := derivedOps.ReadDirPage(ctx, ".", "", 10); !errors.Is(listErr, fs.ErrPermission) {
				t.Fatalf("WithDir(%q).Files().ReadDirPage(\".\") = %v, want permission error", dirPath, listErr)
			}
		}
		for _, entry := range listAll(ctx, ops, ".") {
			if entry.Name == ".ssh" {
				t.Fatal("root directory listing exposed .ssh")
			}
		}
		for _, entry := range listAll(ctx, ops, ".config") {
			if entry.Name == "memoh" {
				t.Fatal(".config listing exposed memoh")
			}
		}
		for _, entry := range listAll(ctx, ops, serviceParentRel) {
			if entry.Name == "service" {
				t.Fatalf("%s listing exposed service", serviceParentRel)
			}
		}
		for _, entry := range listAll(ctx, ops, credParentRel) {
			if entry.Name == "credentials" {
				t.Fatalf("%s listing exposed credentials", credParentRel)
			}
		}
	}

	checkMixedReject := func(ctx context.Context, targetFiles workspace.FileSystem, target string) {
		t.Helper()
		mixedPatch := "*** Begin Patch\n*** Update File: notes.txt\n@@\n-beta\n+gamma\n*** Add File: " + target + "\n+blocked\n*** End Patch\n"
		mixedRes, mixedErr := patch.Apply(ctx, targetFiles, mixedPatch)
		if !errors.Is(mixedErr, fs.ErrPermission) || mixedRes == nil || !slices.Equal(mixedRes.Changes, []patch.Change{
			{Operation: "update", Status: patch.Rejected},
			{Operation: "add", Status: patch.Unattempted},
		}) {
			t.Fatalf("mixed private patch for %q = (%+v, %v), want permission rejection", target, mixedRes, mixedErr)
		}
		if data, readErr := targetFiles.ReadFile(ctx, "notes.txt"); readErr != nil || string(data) != "beta\n" {
			t.Fatalf("notes.txt changed after rejected mixed patch for %q: %q, %v", target, data, readErr)
		}
		if _, statErr := os.Lstat(filepath.Join(home, filepath.FromSlash(target))); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("rejected mixed patch wrote %q: %v", target, statErr)
		}
	}

	ctx, ws, first := openHome()
	files := ws.Files()
	if err = files.WriteFile(ctx, "notes.txt", []byte("alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, readErr := files.ReadFile(ctx, "notes.txt"); readErr != nil || string(data) != "alpha\n" {
		t.Fatalf("notes.txt = %q, %v", data, readErr)
	}
	checkPrivateBoundary(ctx, ws)

	okPatch := "*** Begin Patch\n*** Update File: notes.txt\n@@\n-alpha\n+beta\n*** End Patch\n"
	res, err := patch.Apply(ctx, files, okPatch)
	if err != nil || res == nil || !slices.Equal(res.Changes, []patch.Change{{Operation: "update", Status: patch.Applied, Added: 1, Removed: 1}}) {
		t.Fatalf("normal patch failed: %+v %v", res, err)
	}
	if data, readErr := files.ReadFile(ctx, "notes.txt"); readErr != nil || string(data) != "beta\n" {
		t.Fatalf("notes.txt after patch = %q, %v", data, readErr)
	}

	checkMixedReject(ctx, files, sshKeyRel+".extra")
	checkMixedReject(ctx, files, credRel+"/injected")

	if code := first.stop(t); code != 0 {
		t.Fatalf("first home daemon exit = %d, want 0\n%s", code, first.stderr)
	}
	restartedCtx, restartedWS, second := openHome()
	if data, readErr := restartedWS.Files().ReadFile(restartedCtx, "notes.txt"); readErr != nil || string(data) != "beta\n" {
		t.Fatalf("notes.txt after restart = %q, %v", data, readErr)
	}
	checkPrivateBoundary(restartedCtx, restartedWS)
	checkMixedReject(restartedCtx, restartedWS.Files(), credRel+"/injected")
	if code := second.stop(t); code != 0 {
		t.Fatalf("second home daemon exit = %d, want 0\n%s", code, second.stderr)
	}
}
