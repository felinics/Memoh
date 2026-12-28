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
