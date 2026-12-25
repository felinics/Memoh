//go:build linux || darwin

package connect_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

func TestFileRevisionGuardsRejectSwappedDirectoryWithIdenticalContent(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	root := t.TempDir()
	serveProject(t, srv, root)

	for _, name := range []string{"alpha/file", "beta/file"} {
		mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Action: linkv1.FileAction_FILE_ACTION_WRITE, Path: name, Data: []byte("same\n"), Mode: 0o600,
		}, linkv1.FileStatus_FILE_STATUS_OK)
	}
	v := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READ, Path: "alpha/file",
	}, linkv1.FileStatus_FILE_STATUS_OK)

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_RENAME, Path: "alpha", Destination: "original",
	}, linkv1.FileStatus_FILE_STATUS_OK)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_RENAME, Path: "beta", Destination: "alpha",
	}, linkv1.FileStatus_FILE_STATUS_OK)

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_WRITE, Path: "alpha/file", Data: []byte("wrong\n"), Mode: 0o600, ExpectedRevision: v.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_REMOVE, Path: "alpha/file", ExpectedRevision: v.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_MOVE, Path: "alpha/file", Destination: "moved", ExpectedRevision: v.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)

	for _, name := range []string{"original/file", "alpha/file"} {
		got := mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Action: linkv1.FileAction_FILE_ACTION_READ, Path: name,
		}, linkv1.FileStatus_FILE_STATUS_OK)
		if string(got.GetData()) != "same\n" {
			t.Fatalf("%s changed: %q", name, got.GetData())
		}
	}
}

func TestFileRevisionGuardsRejectSubstitutedProjectDirectory(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	root := t.TempDir()
	serveProject(t, srv, root)

	for _, name := range []string{"alpha/src/file", "beta/file"} {
		mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Action: linkv1.FileAction_FILE_ACTION_WRITE, Path: name, Data: []byte("same\n"), Mode: 0o600,
		}, linkv1.FileStatus_FILE_STATUS_OK)
	}
	dirs := []string{"alpha"}
	v := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_READ, Directories: dirs, Path: "src/file",
	}, linkv1.FileStatus_FILE_STATUS_OK)

	src := filepath.Join(root, "alpha", "src")
	if err := os.Rename(src, src+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../beta", src); err != nil {
		t.Fatal(err)
	}

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_WRITE, Directories: dirs, Path: "src/file", Data: []byte("wrong\n"), Mode: 0o600, ExpectedRevision: v.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_CREATE, Directories: dirs, Path: "src/new/file", Mode: 0o600,
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_MOVE, Directories: dirs, Path: "src.old/file", Destination: "src/new", ExpectedRevision: v.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Action: linkv1.FileAction_FILE_ACTION_REMOVE, Directories: dirs, Path: "src/file", ExpectedRevision: v.GetRevision(),
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)

	for _, name := range []string{"alpha/src.old/file", "beta/file"} {
		got := mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Action: linkv1.FileAction_FILE_ACTION_READ, Path: name,
		}, linkv1.FileStatus_FILE_STATUS_OK)
		if string(got.GetData()) != "same\n" {
			t.Fatalf("%s changed: %q", name, got.GetData())
		}
	}
	if _, err := os.Stat(filepath.Join(root, "beta", "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected file in beta: %v", err)
	}
}
