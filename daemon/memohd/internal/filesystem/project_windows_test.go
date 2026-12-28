package filesystem_test

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	files "github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
)

func TestWindowsProjectRejectsAmbiguousNames(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	f, err := files.Open(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Do(t.Context(), files.Request{Action: files.Create, Path: "keep", Data: []byte("original"), Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{`C:keep`, `\keep`, `/keep`, `..\keep`, `keep:stream`, `NUL.txt`, `keep.`, `keep `, `sub.\keep`, `sub /keep`} {
		for _, req := range []files.Request{
			{Action: files.Write, Path: path, Mode: 0o600},
			{Action: files.Move, Path: "keep", Destination: path},
		} {
			if _, err = f.Do(t.Context(), req); !errors.Is(err, fs.ErrInvalid) && !errors.Is(err, fs.ErrPermission) {
				t.Errorf("%s with %q: %v", req.Action, path, err)
			}
		}
	}
	if data, err := os.ReadFile(filepath.Join(root, "keep")); err != nil || string(data) != "original" {
		t.Fatalf("original changed: %q, %v", data, err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected files: %v, %v", entries, err)
	}
}

func TestWindowsProjectRejectsJunctionToPrivateDirectory(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	project, state := filepath.Join(base, "project"), filepath.Join(base, "state")
	private := filepath.Join(state, "data")
	for _, dir := range []string{project, private} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sentinel := filepath.Join(private, "file")
	if err := os.WriteFile(sentinel, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := files.Open(project, state, "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err = f.Do(t.Context(), files.Request{Action: files.Create, Path: "source", Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	// A real directory junction does not require symbolic link privileges.
	cmd := exec.CommandContext(t.Context(), "cmd.exe", "/d", "/c", "mklink", "/J", `project\alias`, `state\data`)
	cmd.Dir = base
	if out, cmdErr := cmd.CombinedOutput(); cmdErr != nil {
		t.Fatalf("create NTFS junction: %v: %s", cmdErr, out)
	}
	alias := filepath.Join(project, "alias")
	if data, readErr := os.ReadFile(filepath.Join(alias, "file")); readErr != nil || string(data) != "original" {
		t.Fatalf("junction fixture: %q, %v", data, readErr)
	}
	if exposed, openErr := files.Open(alias, state, "", ""); openErr == nil {
		_ = exposed.Close()
		t.Fatal("accepted a project inside private state through a junction")
	}
	for _, req := range []files.Request{
		{Action: files.Read, Path: `alias\file`},
		{Action: files.Write, Path: "alias/file", Mode: 0o600},
		{Action: files.Create, Path: "alias/new", Mode: 0o600},
		{Action: files.Mkdir, Path: "alias/sub", Mode: 0o700},
		{Action: files.Remove, Path: "alias/file"},
		{Action: files.RemoveAll, Path: "alias/file"},
		{Action: files.Rename, Path: "source", Destination: "alias/file"},
		{Action: files.Move, Path: "alias/file", Destination: "target"},
		{Action: files.Move, Path: "alias", Destination: "moved"},
	} {
		if _, err = f.Do(t.Context(), req); err == nil {
			t.Errorf("accepted %s %s -> %s", req.Action, req.Path, req.Destination)
		}
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "original" {
		t.Fatalf("private file changed: %q, %v", data, err)
	}
	if entries, err := os.ReadDir(private); err != nil || len(entries) != 1 {
		t.Fatalf("unexpected private files: %v, %v", entries, err)
	}
}
