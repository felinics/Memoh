//go:build linux || darwin

package filesystem_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	files "github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
)

func TestProjectBindsPhysicalDirectory(t *testing.T) {
	t.Parallel()
	project, other, state := t.TempDir(), t.TempDir(), t.TempDir()
	child := filepath.Join(project, "child")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(other, "link")
	if err := os.Symlink(child, link); err != nil {
		t.Fatal(err)
	}
	base := link + "/.."
	for _, pair := range [][2]string{{base, child}, {child, base}, {link, child}} {
		if f, err := files.Open(pair[0], pair[1], "", ""); !errors.Is(err, fs.ErrPermission) {
			if f != nil {
				_ = f.Close()
			}
			t.Fatalf("state overlap %q: %v", pair, err)
		}
	}
	f, err := files.Open(base, state, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Do(t.Context(), files.Request{Action: files.Write, Path: "target", Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(project, "target")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".", "child/..", "child/.", "../target"} {
		if _, err = f.Do(t.Context(), files.Request{Action: files.RemoveAll, Path: name}); err == nil {
			t.Fatalf("removed %s", name)
		}
	}
	if err = os.Rename(project, project+"-old"); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Base(); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("new command directory: %v", err)
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.Write, Path: "target", Mode: 0o600}); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("replacement: %v", err)
	}
}

func TestProjectDoesNotReadOrChmodSharedInodes(t *testing.T) {
	t.Parallel()
	project, other := t.TempDir(), t.TempDir()
	outside := filepath.Join(other, "secret")
	if err := os.WriteFile(outside, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, filepath.Join(project, "same")); err != nil {
		t.Fatal(err)
	}
	f, err := files.Open(project, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, action := range []files.Action{files.Read, files.Chmod, files.Copy} {
		if _, err = f.Do(t.Context(), files.Request{Action: action, Path: "same", Destination: "copy", Mode: 0o755}); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("%s: %v", action, err)
		}
	}
}

func TestProjectMutationsRejectLinkedParents(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	f, err := files.Open(project, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, name := range []string{"beta/sub/file", "source"} {
		if _, err := f.Do(t.Context(), files.Request{Action: files.Write, Path: name, Data: []byte("original"), Mode: 0o600}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("beta", filepath.Join(project, "alpha")); err != nil {
		t.Fatal(err)
	}
	for _, r := range []files.Request{
		{Action: files.Write, Path: "alpha/sub/file", Mode: 0o600},
		{Action: files.Mkdir, Path: "alpha/new", Mode: 0o700},
		{Action: files.Chmod, Path: "alpha/sub/file", Mode: 0o700},
		{Action: files.Copy, Path: "alpha/sub/file", Destination: "copy"},
		{Action: files.Rename, Path: "source", Destination: "alpha/target"},
		{Action: files.Rename, Path: "alpha/sub/file", Destination: "moved"},
		{Action: files.Remove, Path: "alpha/sub/file"},
		{Action: files.RemoveAll, Path: "alpha/sub"},
	} {
		if _, err := f.Do(t.Context(), r); !errors.Is(err, files.ErrConflict) {
			t.Errorf("%s %s -> %s: %v", r.Action, r.Path, r.Destination, err)
		}
	}
	if _, err := f.Do(t.Context(), files.Request{Action: files.RemoveAll, Path: "alpha"}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(project, "beta", "sub", "file")); err != nil || string(b) != "original" {
		t.Fatal(string(b), err)
	}
}

func TestOnlyOneConditionalEditWins(t *testing.T) {
	t.Parallel()
	for _, mode := range []fs.FileMode{0o777, 0o700, 0o640, 0o600} {
		t.Run(mode.String(), func(t *testing.T) {
			checkConditionalEdit(t, mode)
		})
	}
}

func checkConditionalEdit(t *testing.T, mode fs.FileMode) {
	t.Helper()
	root := t.TempDir()
	f, err := files.Open(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	v, err := f.Do(t.Context(), files.Request{Action: files.Create, Path: "run", Mode: mode})
	if err != nil {
		t.Fatal(err)
	}
	// Compare with the mode after the host's umask, without changing it for other tests.
	if err = os.WriteFile(filepath.Join(root, "control"), nil, mode); err != nil {
		t.Fatal(err)
	}
	control, err := os.Stat(filepath.Join(root, "control"))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for _, data := range []string{"left", "right"} {
		go func() {
			_, writeErr := f.Do(t.Context(), files.Request{Action: files.Write, Path: "run", Expected: v.Revision, Data: []byte(data)})
			done <- writeErr
		}()
	}
	a, b := <-done, <-done
	if b == nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, files.ErrConflict) {
		t.Fatalf("edit outcomes %v %v", a, b)
	}
	updated, err := f.Do(t.Context(), files.Request{Action: files.Read, Path: "run"})
	if err != nil || updated.Revision == v.Revision || string(updated.Data) != "left" && string(updated.Data) != "right" {
		t.Fatalf("committed edit: %+v %v", updated, err)
	}
	list, err := f.Do(t.Context(), files.Request{Action: files.List, Path: "."})
	if err != nil || len(list.Entries) != 2 || list.Entries[1].Mode != control.Mode() {
		t.Fatalf("temporary file leaked or permissions changed: %+v %v", list, err)
	}
}

func TestShrinkingDirectoryInvalidatesBothCursorAndSourceRevision(t *testing.T) {
	t.Parallel()
	f, err := files.Open(t.TempDir(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var v files.Result
	for _, name := range []string{"a", "b", "c/file"} {
		v, err = f.Do(t.Context(), files.Request{Action: files.Create, Path: name, Mode: 0o600})
		if err != nil {
			t.Fatal(err)
		}
	}
	page, err := f.Do(t.Context(), files.Request{Action: files.List, Path: ".", Limit: 2})
	if err != nil || page.NextCursor == "" {
		t.Fatal(page, err)
	}
	for _, name := range []string{"b", "c"} {
		if _, err = f.Do(t.Context(), files.Request{Action: files.RemoveAll, Path: name}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.List, Path: ".", Cursor: page.NextCursor, Limit: 2}); !errors.Is(err, files.ErrConflict) {
		t.Fatalf("old page: %v", err)
	}
	for _, action := range []files.Action{files.Write, files.Move, files.Remove} {
		if _, err = f.Do(t.Context(), files.Request{Action: action, Path: "c/file", Destination: "moved", Expected: v.Revision}); !errors.Is(err, files.ErrConflict) {
			t.Fatalf("%s: %v", action, err)
		}
	}
}
