//go:build linux || darwin

package connect_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
)

func TestFileRangesDetectSwappedDirectoryWithIdenticalContent(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	root := t.TempDir()
	serveProject(t, srv, root)

	for _, name := range []string{"alpha/file", "beta/file"} {
		mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: name, Data: []byte("same\n"), Mode: 0o600}},
		}, linkv1.FileStatus_FILE_STATUS_OK)
	}
	first := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "alpha/file", Limit: 2}},
	}, linkv1.FileStatus_FILE_STATUS_OK)

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_Rename{Rename: &linkv1.FileRename{Path: "alpha", Destination: "original"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Operation: &linkv1.FileSystemRequest_Rename{Rename: &linkv1.FileRename{Path: "beta", Destination: "alpha"}},
	}, linkv1.FileStatus_FILE_STATUS_OK)

	for _, name := range []string{"original/file", "alpha/file"} {
		tail := mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: name, Offset: 2, Limit: 3}},
		}, linkv1.FileStatus_FILE_STATUS_OK)
		sameSource := tail.GetRevision() == first.GetRevision()
		if sameSource != (name == "original/file") || string(first.GetData()) != "sa" || string(tail.GetData()) != "me\n" {
			t.Fatalf("%s: unexpected ranges %+v %+v", name, first, tail)
		}
	}

	// Send the old conditions over the live Link. Dropping unknown fields here
	// would allow the daemon to mutate the substituted project.
	field := func(n protowire.Number) []byte {
		return protowire.AppendString(protowire.AppendTag(nil, n, protowire.BytesType), first.GetRevision())
	}
	write := &linkv1.FileWrite{Path: "alpha/file", Data: []byte("wrong\n"), Mode: 0o600}
	write.ProtoReflect().SetUnknown(field(4))
	move := &linkv1.FileMove{Path: "alpha/file", Destination: "moved"}
	move.ProtoReflect().SetUnknown(field(3))
	remove := &linkv1.FileRemove{Path: "alpha/file"}
	remove.ProtoReflect().SetUnknown(field(2))
	for _, req := range []*linkv1.FileSystemRequest{
		{Operation: &linkv1.FileSystemRequest_Write{Write: write}},
		{Operation: &linkv1.FileSystemRequest_Move{Move: move}},
		{Operation: &linkv1.FileSystemRequest_Remove{Remove: remove}},
	} {
		mustFileCall(t, srv, req, linkv1.FileStatus_FILE_STATUS_INVALID)
	}
	if _, err := os.Lstat(filepath.Join(root, "moved")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected move destination: %v", err)
	}

	for _, name := range []string{"original/file", "alpha/file"} {
		got := mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: name}},
		}, linkv1.FileStatus_FILE_STATUS_OK)
		if string(got.GetData()) != "same\n" {
			t.Fatalf("%s changed: %q", name, got.GetData())
		}
	}
}

func TestFileMutationsRejectSubstitutedProjectDirectory(t *testing.T) {
	t.Parallel()
	srv := newTestLinkServer(t)
	root := t.TempDir()
	serveProject(t, srv, root)

	for _, name := range []string{"alpha/src/file", "beta/file"} {
		mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: name, Data: []byte("same\n"), Mode: 0o600}},
		}, linkv1.FileStatus_FILE_STATUS_OK)
	}
	dirs := []string{"alpha"}
	before := mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "src/file", Limit: 1}},
	}, linkv1.FileStatus_FILE_STATUS_OK)

	src := filepath.Join(root, "alpha", "src")
	if err := os.Rename(src, src+".old"); err != nil {
		t.Fatal(err)
	}
	// Reject the retired write option before creating missing parents.
	write := &linkv1.FileWrite{Path: "src/file", Data: []byte("wrong\n"), Mode: 0o600}
	write.ProtoReflect().SetUnknown(protowire.AppendString(protowire.AppendTag(nil, 4, protowire.BytesType), before.GetRevision()))
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Write{Write: write},
	}, linkv1.FileStatus_FILE_STATUS_INVALID)
	if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing parent recreated: %v", err)
	}
	if err := os.Symlink("../beta", src); err != nil {
		t.Fatal(err)
	}

	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: "src/file", Data: []byte("wrong\n"), Mode: 0o600}},
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Create{Create: &linkv1.FileCreate{Path: "src/new/file", Mode: 0o600}},
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Move{Move: &linkv1.FileMove{Path: "src.old/file", Destination: "src/new"}},
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)
	mustFileCall(t, srv, &linkv1.FileSystemRequest{
		Directories: dirs,
		Operation:   &linkv1.FileSystemRequest_Remove{Remove: &linkv1.FileRemove{Path: "src/file"}},
	}, linkv1.FileStatus_FILE_STATUS_CONFLICT)

	for _, name := range []string{"alpha/src.old/file", "beta/file"} {
		got := mustFileCall(t, srv, &linkv1.FileSystemRequest{
			Operation: &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: name}},
		}, linkv1.FileStatus_FILE_STATUS_OK)
		if string(got.GetData()) != "same\n" {
			t.Fatalf("%s changed: %q", name, got.GetData())
		}
	}
	if target, err := os.Readlink(src); err != nil || target != "../beta" {
		t.Fatalf("changed parent link: %q %v", target, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "beta", "new")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected file in beta: %v", err)
	}
}
