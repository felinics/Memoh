package filesystem_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	files "github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
)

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

func TestRangeDetectsInPlaceEditsOutsideRequestedBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	f, err := files.Open(dir, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	path := filepath.Join(dir, "file")
	read := func(content string) string {
		t.Helper()
		if writeErr := os.WriteFile(path, []byte(content), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
		part, readErr := f.Do(t.Context(), files.Request{Action: files.Read, Path: "file", Limit: 2})
		if readErr != nil || string(part.Data) != "ab" || part.Info.Size != int64(len(content)) || part.Revision == "" {
			t.Fatalf("range: %+v %v", part, readErr)
		}
		return part.Revision
	}
	before := read("abc")
	if read("abd") == before {
		t.Fatal("edit outside the requested range went undetected")
	}
}

func TestExclusiveCreateAndReplacementPreservePermissions(t *testing.T) {
	t.Parallel()
	for _, mode := range []fs.FileMode{0o777, 0o700, 0o640, 0o600} {
		t.Run(mode.String(), func(t *testing.T) {
			checkExclusiveCreate(t, mode)
		})
	}
}

func checkExclusiveCreate(t *testing.T, mode fs.FileMode) {
	t.Helper()
	root := t.TempDir()
	f, err := files.Open(root, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	// Compare with the mode after the host's umask, without changing it for other tests.
	if err = os.WriteFile(filepath.Join(root, "control"), nil, mode); err != nil {
		t.Fatal(err)
	}
	control, err := os.Stat(filepath.Join(root, "control"))
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		data string
		err  error
	}
	done := make(chan outcome, 2)
	for _, data := range []string{"left", "right"} {
		go func() {
			result, createErr := f.Do(t.Context(), files.Request{Action: files.Create, Path: "run", Mode: mode, Data: []byte(data)})
			if result.Revision != "" {
				t.Error("create returned a revision")
			}
			done <- outcome{data, createErr}
		}()
	}
	winner, loser := <-done, <-done
	if loser.err == nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || !errors.Is(loser.err, fs.ErrExist) {
		t.Fatalf("create outcomes %v %v", winner.err, loser.err)
	}
	created, err := f.Do(t.Context(), files.Request{Action: files.Read, Path: "run"})
	if err != nil || created.Revision != "" || string(created.Data) != winner.data || created.Info.Mode != control.Mode() {
		t.Fatalf("exclusive create: %+v %v", created, err)
	}
	written, err := f.Do(t.Context(), files.Request{Action: files.Write, Path: "run", Data: []byte("replacement"), Mode: 0o600})
	if err != nil || written.Revision != "" {
		t.Fatalf("write: %+v %v", written, err)
	}
	updated, err := f.Do(t.Context(), files.Request{Action: files.Read, Path: "run"})
	if err != nil || updated.Revision != "" || string(updated.Data) != "replacement" {
		t.Fatalf("committed edit: %+v %v", updated, err)
	}
	list, err := f.Do(t.Context(), files.Request{Action: files.List, Path: "."})
	if err != nil || len(list.Entries) != 2 || list.Entries[1].Mode != control.Mode() {
		t.Fatalf("temporary file leaked or permissions changed: %+v %v", list, err)
	}
}

func TestShrinkingDirectoryInvalidatesCursorAndLeavesMissingSourcesAbsent(t *testing.T) {
	t.Parallel()
	f, err := files.Open(t.TempDir(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	for _, name := range []string{"a", "b", "c/file"} {
		if _, err = f.Do(t.Context(), files.Request{Action: files.Create, Path: name, Mode: 0o600}); err != nil {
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
	for _, action := range []files.Action{files.Read, files.Move, files.Remove} {
		if _, err = f.Do(t.Context(), files.Request{Action: action, Path: "c/file", Destination: "moved"}); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: %v", action, err)
		}
	}
	left, err := f.Do(t.Context(), files.Request{Action: files.List, Path: "."})
	if err != nil || len(left.Entries) != 1 || left.Entries[0].Name != "a" {
		t.Fatalf("unexpected directory contents: %+v %v", left, err)
	}
}
