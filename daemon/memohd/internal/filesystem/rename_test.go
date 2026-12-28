package filesystem_test

import (
	"errors"
	"io/fs"
	"testing"

	files "github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
)

func TestMovePreservesRangeIdentityAndNeverReplacesDestination(t *testing.T) {
	t.Parallel()
	f, err := files.Open(t.TempDir(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	create := func(name string) string {
		t.Helper()
		r, opErr := f.Do(t.Context(), files.Request{Action: files.Create, Path: name, Data: []byte(name), Mode: 0o600})
		if opErr != nil || r.Revision != "" {
			t.Fatalf("create %s: %+v, %v", name, r, opErr)
		}
		r, opErr = f.Do(t.Context(), files.Request{Action: files.Read, Path: name, Limit: 1})
		if opErr != nil || r.Revision == "" || string(r.Data) != name[:1] {
			t.Fatalf("first byte of %s: %+v, %v", name, r, opErr)
		}
		return r.Revision
	}
	check := func(name, data, rev string) {
		t.Helper()
		r, opErr := f.Do(t.Context(), files.Request{Action: files.Read, Path: name, Limit: files.MaxBytes})
		if opErr != nil || string(r.Data) != data || r.Revision != rev {
			t.Fatalf("read %s: %+v, %v", name, r, opErr)
		}
	}
	const src, taken, dst = "first/source", "second/existing", "second/new"
	original, occupied := create(src), create(taken)
	move := files.Request{Action: files.Move, Path: src, Destination: taken}
	if _, err = f.Do(t.Context(), move); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("occupied destination: %v", err)
	}
	check(src, src, original)
	check(taken, taken, occupied)
	move.Destination = dst
	if result, moveErr := f.Do(t.Context(), move); moveErr != nil || result.Revision != "" {
		t.Fatalf("move: %+v, %v", result, moveErr)
	}
	check(dst, src, original)
	if _, err = f.Do(t.Context(), files.Request{Action: files.Stat, Path: src}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("source remains after move: %v", err)
	}
}

func TestRenameAcrossDirectoriesPreservesRangeIdentity(t *testing.T) {
	t.Parallel()
	f, err := files.Open(t.TempDir(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	const src, dst = "first/script", "second/script"
	if _, err = f.Do(t.Context(), files.Request{Action: files.Write, Path: src, Data: []byte("source"), Mode: 0o700}); err != nil {
		t.Fatal(err)
	}
	before, err := f.Do(t.Context(), files.Request{Action: files.Read, Path: src, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.Write, Path: dst, Data: []byte("old"), Mode: 0o600}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.Rename, Path: src, Destination: dst}); err != nil {
		t.Fatal(err)
	}
	moved, err := f.Do(t.Context(), files.Request{Action: files.Read, Path: dst, Limit: files.MaxBytes})
	if err != nil || string(moved.Data) != "source" || before.Revision == "" || moved.Revision != before.Revision || moved.Info.Mode != before.Info.Mode {
		t.Fatalf("moved file: %+v, %v", moved, err)
	}
	if _, err = f.Do(t.Context(), files.Request{Action: files.Stat, Path: src}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("old path: %v", err)
	}
}
