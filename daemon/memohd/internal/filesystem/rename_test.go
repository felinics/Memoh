package filesystem_test

import (
	"errors"
	"io/fs"
	"testing"

	files "github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
)

func TestRenameAcrossDirectoriesPreservesSourceRevision(t *testing.T) {
	t.Parallel()
	f, err := files.Open(t.TempDir(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	const src, dst = "first/script", "second/script"
	before, err := f.Do(t.Context(), files.Request{Action: files.Write, Path: src, Data: []byte("source"), Mode: 0o700})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.Write, Path: dst, Data: []byte("old"), Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.Rename, Path: src, Destination: dst}); err != nil {
		t.Fatal(err)
	}
	moved, err := f.Do(t.Context(), files.Request{Action: files.Read, Path: dst})
	if err != nil || string(moved.Data) != "source" || before.Revision == "" || moved.Revision != before.Revision {
		t.Fatalf("moved file: %+v, %v", moved, err)
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.Stat, Path: src}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old path: %v", err)
	}
}
