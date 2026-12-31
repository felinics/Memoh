//go:build darwin || linux

package filesystem

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

const addPatch = "*** Begin Patch\n*** Add File: new/file\n+text\n*** End Patch"

type changeAfterMove struct {
	*patchFiles
	after func()
}

func (f changeAfterMove) RenameExclusive(ctx context.Context, src, dst string) error {
	if err := f.patchFiles.RenameExclusive(ctx, src, dst); err != nil {
		return err
	}
	f.after()
	return nil
}

func patchProjects(t *testing.T, workdir string) (*Files, string) {
	t.Helper()
	base := t.TempDir()
	for _, dir := range []string{"alpha", "beta"} {
		if err := os.Mkdir(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if workdir != "" {
		workdir = filepath.Join(base, workdir)
	}
	f, err := Open(base, "", workdir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, base
}

func TestPatchRejectsLinksToSiblingProjects(t *testing.T) {
	t.Parallel()
	f, base := patchProjects(t, "")
	if err := os.Symlink("beta", filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../beta", filepath.Join(base, "alpha", "new")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"alias", "alias/../alpha", filepath.Join(base, "alias")} {
		v, err := f.Do(t.Context(), Request{Action: ApplyPatch, Directories: []string{dir}, Data: []byte(addPatch)})
		if !errors.Is(err, ErrConflict) || v.Patch != nil {
			t.Fatalf("followed linked binding %q: %v %v", dir, v.Patch, err)
		}
	}
	v, err := f.Do(t.Context(), Request{Action: ApplyPatch, Directories: []string{"alpha"}, Data: []byte(addPatch)})
	if !errors.Is(err, patch.ErrConflict) || !v.Patch.Matches(addPatch) || v.Patch.Changes[0].Status != patch.Conflict {
		t.Fatalf("followed linked parent: %v %v", v.Patch, err)
	}
	if entries, readErr := os.ReadDir(filepath.Join(base, "beta")); readErr != nil || len(entries) != 0 {
		t.Fatalf("sibling project changed: %v %v", entries, readErr)
	}
}

func TestPatchDistinguishesMissingProjectFromLostWorkdir(t *testing.T) {
	t.Parallel()
	f, base := patchProjects(t, "alpha")
	req := Request{Action: ApplyPatch, Directories: []string{"missing"}, Data: []byte(addPatch)}
	if v, err := f.Do(t.Context(), req); !errors.Is(err, fs.ErrNotExist) || v.Patch != nil {
		t.Fatalf("missing project: %v %v", v.Patch, err)
	}
	alpha := filepath.Join(base, "alpha")
	child := filepath.Join(alpha, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	pinnedRoot, err := Open(child, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pinnedRoot.Close() })
	pinnedWorkdir, err := Open(base, "", child, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pinnedWorkdir.Close() })
	if err := os.Rename(alpha, alpha+".old"); err != nil {
		t.Fatal(err)
	}
	req.Directories = []string{"."}
	if v, err := f.Do(t.Context(), req); !errors.Is(err, fileops.ErrRevisionConflict) || v.Patch != nil {
		t.Fatalf("lost workdir before queuing: %v %v", v.Patch, err)
	}
	if _, err := f.Do(t.Context(), Request{Action: Stat, Path: "."}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("ordinary stat after losing workdir: %v", err)
	}
	if err := os.WriteFile(alpha, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, files := range map[string]*Files{"root": pinnedRoot, "workdir": pinnedWorkdir} {
		if v, err := files.Do(t.Context(), req); !errors.Is(err, fileops.ErrRevisionConflict) || v.Patch != nil {
			t.Errorf("replaced parent of pinned %s: %v %v", name, v.Patch, err)
		}
		if _, err := files.Do(t.Context(), Request{Action: Stat, Path: "."}); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("ordinary stat after replacing parent of pinned %s: %v", name, err)
		}
	}
}

func TestQueuedPatchRejectsReplacementAndCancellation(t *testing.T) {
	t.Parallel()
	faults := []string{"replacement", "workdir", "missing", "symlink", "canceled"}
	if os.Geteuid() != 0 {
		faults = append(faults, "permission")
	}
	for _, fault := range faults {
		t.Run(fault, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				workdir, dir := "", "alpha"
				if fault == "workdir" || fault == "missing" || fault == "permission" {
					workdir, dir = "alpha", "."
				}
				f, base := patchProjects(t, workdir)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				f.gate <- struct{}{}
				var result Result
				done := make(chan error, 1)
				go func() {
					var err error
					result, err = f.Do(ctx, Request{Action: ApplyPatch, Directories: []string{dir}, Data: []byte(addPatch)})
					done <- err
				}()
				synctest.Wait()
				want, status := fileops.ErrRevisionConflict, patch.Conflict
				var originalMode fs.FileMode
				switch fault {
				case "canceled":
					cancel()
					want = context.Canceled
				case "missing":
					if err := os.Remove(filepath.Join(base, "alpha")); err != nil {
						t.Fatal(err)
					}
				case "permission":
					info, err := os.Stat(base)
					if err != nil {
						t.Fatal(err)
					}
					originalMode = info.Mode().Perm()
					if err := os.Chmod(base, 0o600); err != nil {
						t.Fatal(err)
					}
					want, status = fs.ErrPermission, patch.Rejected
				default:
					alpha := filepath.Join(base, "alpha")
					if err := os.Rename(alpha, alpha+".old"); err != nil {
						t.Fatal(err)
					}
					if fault == "symlink" {
						if err := os.Symlink("beta", alpha); err != nil {
							t.Fatal(err)
						}
					} else if err := os.Rename(filepath.Join(base, "beta"), alpha); err != nil {
						t.Fatal(err)
					}
				}
				<-f.gate
				patchErr := <-done
				if fault == "permission" {
					if err := os.Chmod(base, originalMode); err != nil {
						t.Fatal(err)
					}
				}
				if !errors.Is(patchErr, want) {
					t.Fatalf("queued patch: %v, want %v", patchErr, want)
				}
				if fault != "canceled" && (!result.Patch.Matches(addPatch) || result.Patch.Changes[0].Status != status) {
					t.Fatalf("queued result: %v, want %v", result.Patch, status)
				}
				if fault == "workdir" {
					if _, err := f.Base(); !errors.Is(err, fs.ErrPermission) {
						t.Fatalf("replaced command directory: %v", err)
					}
				}
				for _, dir := range []string{"alpha", "alpha.old", "beta"} {
					if _, err := os.Lstat(filepath.Join(base, dir, "new")); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("unexpected mutation in %s: %v", dir, err)
					}
				}
			})
		})
	}
}

func TestPatchKeepsMoveWhenPermissionsChangeBeforeEdit(t *testing.T) {
	t.Parallel()
	f, base := patchProjects(t, "")
	alpha := filepath.Join(base, "alpha")
	if err := os.WriteFile(filepath.Join(alpha, "src"), []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := f.openProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	dst := filepath.Join(alpha, "dst")
	target := changeAfterMove{patchFiles: &patchFiles{owner: f, dir: "alpha", target: Files{root: root}}, after: func() {
		if chmodErr := chmod(root, "dst", 0o700); chmodErr != nil {
			t.Fatal(chmodErr)
		}
	}}
	const input = "*** Begin Patch\n*** Add File: first\n+one\n*** Update File: src\n*** Move to: dst\n@@\n-before\n+after\n*** Add File: last\n+never\n*** End Patch"
	result, err := patch.Apply(t.Context(), target, input)
	want := []patch.Change{
		{Operation: "add", Status: patch.Applied, Added: 1},
		{Operation: "move", Status: patch.Conflict, Moved: true},
		{Operation: "add", Status: patch.Unattempted},
	}
	if !errors.Is(err, patch.ErrConflict) || !result.Matches(input) || !slices.Equal(result.Changes, want) {
		t.Fatalf("lost partial evidence: %v %v", result, err)
	}
	if data, readErr := os.ReadFile(dst); readErr != nil || string(data) != "before\n" {
		t.Fatalf("changed moved file: %v", readErr)
	}
	if info, statErr := os.Stat(dst); statErr != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("lost changed permissions: %v", statErr)
	}
	if data, readErr := os.ReadFile(filepath.Join(alpha, "first")); readErr != nil || string(data) != "one\n" {
		t.Fatalf("lost earlier addition: %v", readErr)
	}
	for _, name := range []string{"src", "last"} {
		if _, err = os.Lstat(filepath.Join(alpha, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("unexpected file %s: %v", name, err)
		}
	}
}

func TestPatchHomeChildBindingAndParentSwapRace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))

	state := filepath.Join(home, "state")
	alpha := filepath.Join(home, "alpha")
	sshDir := filepath.Join(home, ".ssh")
	for _, dir := range []string{state, alpha, sshDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_rsa"), []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.ssh/id_rsa", filepath.Join(alpha, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".ssh", filepath.Join(home, "ssh-alias")); err != nil {
		t.Fatal(err)
	}
	f, err := Open(home, state, home, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })

	// Protected bindings cannot be opened at all.
	for _, dir := range []string{".ssh", "state", "ssh-alias"} {
		if _, applyErr := f.Do(t.Context(), Request{Action: ApplyPatch, Directories: []string{dir}, Data: []byte(addPatch)}); !errors.Is(applyErr, fs.ErrPermission) {
			t.Fatalf("ApplyPatch on protected binding %q = %v, want fs.ErrPermission", dir, applyErr)
		}
	}
	// Child binding inherits owner private boundary even when constructed directly.
	root, err := f.openProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	child := &patchFiles{owner: f, dir: "alpha", target: Files{root: root}}
	const escapePatch = "*** Begin Patch\n*** Update File: escape\n@@\n-secret\n+pwn\n*** End Patch"
	if _, applyErr := patch.Apply(t.Context(), child, escapePatch); !errors.Is(applyErr, fs.ErrPermission) {
		t.Fatalf("child patchFiles followed escape symlink: %v", applyErr)
	}
	if _, applyErr := f.Do(t.Context(), Request{Action: ApplyPatch, Directories: []string{"alpha"}, Data: []byte(escapePatch)}); !errors.Is(applyErr, fs.ErrPermission) {
		t.Fatalf("ApplyPatch on child binding followed escape symlink: %v", applyErr)
	}

	// Queued patch refuses parent swapped for a symlink to .ssh while waiting for the gate.
	synctest.Test(t, func(t *testing.T) {
		queued, qErr := Open(home, state, home, "")
		if qErr != nil {
			t.Fatal(qErr)
		}
		defer func() { _ = queued.Close() }()
		queued.gate <- struct{}{}
		done := make(chan error, 1)
		go func() {
			_, applyErr := queued.Do(t.Context(), Request{Action: ApplyPatch, Directories: []string{"alpha"}, Data: []byte(addPatch)})
			done <- applyErr
		}()
		synctest.Wait()
		backup := alpha + ".old"
		if renameErr := os.Rename(alpha, backup); renameErr != nil {
			t.Fatal(renameErr)
		}
		if linkErr := os.Symlink(".ssh", alpha); linkErr != nil {
			t.Fatal(linkErr)
		}
		<-queued.gate
		patchErr := <-done
		if !errors.Is(patchErr, fs.ErrPermission) && !errors.Is(patchErr, fileops.ErrRevisionConflict) {
			t.Fatalf("queued patch accepted swapped private parent: %v", patchErr)
		}
		if _, statErr := os.Lstat(filepath.Join(sshDir, "new")); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("queued patch wrote into .ssh: %v", statErr)
		}
	})
}
