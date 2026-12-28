package connect

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	files "github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

func runFileWire(t *testing.T, root *files.Files, req *linkv1.FileSystemRequest, want linkv1.FileStatus) *linkv1.FileSystemReply {
	t.Helper()
	req.Id = "request"
	raw, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var decoded linkv1.FileSystemRequest
	if err = proto.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	cmd := fileCommand(&decoded)
	if cmd.File == nil || cmd.ID != req.GetId() {
		t.Fatal("lost file reply route")
	}
	result, err := root.Do(t.Context(), *cmd.File)
	reply := fileReply(upstream.Reply{CommandID: cmd.ID, File: &result, FileError: err}).GetFileReply()
	if reply.GetId() != req.GetId() || reply.GetStatus() != want {
		t.Fatalf("%T: status %v, error %v, want %v", req.GetOperation(), reply.GetStatus(), err, want)
	}
	wantRevision := want == linkv1.FileStatus_FILE_STATUS_OK && req.GetRead().GetLimit() > 0
	if (reply.GetRevision() != "") != wantRevision {
		t.Fatalf("%T: revision %q, want present: %t", req.GetOperation(), reply.GetRevision(), wantRevision)
	}
	return reply
}

func TestFileWireKeepsExclusiveChangesAndOnlyVersionsRanges(t *testing.T) {
	t.Parallel()
	root, err := files.Open(t.TempDir(), "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	const (
		ok      = linkv1.FileStatus_FILE_STATUS_OK
		exists  = linkv1.FileStatus_FILE_STATUS_EXISTS
		missing = linkv1.FileStatus_FILE_STATUS_NOT_FOUND
	)
	dirs := []string{"project", "src"}
	data := []byte{0, 0xff, 1}
	create := &linkv1.FileCreate{Path: "file", Mode: 0o700, Data: data}
	req := &linkv1.FileSystemRequest{Directories: dirs, Operation: &linkv1.FileSystemRequest_Create{Create: create}}
	runFileWire(t, root, req, ok)
	req.Operation = &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "file", Limit: 1}}
	first := runFileWire(t, root, req, ok)
	if !bytes.Equal(first.GetData(), data[:1]) {
		t.Fatal("wrong first byte")
	}
	req.Operation = &linkv1.FileSystemRequest_Create{Create: create}
	create.Data = []byte("different")
	runFileWire(t, root, req, exists)
	create.Path = "taken"
	runFileWire(t, root, req, ok)
	req.Operation = &linkv1.FileSystemRequest_Move{Move: &linkv1.FileMove{Path: "file", Destination: "taken"}}
	runFileWire(t, root, req, exists)
	req.Operation = &linkv1.FileSystemRequest_Copy{Copy: &linkv1.FileCopy{Path: "file", Destination: "taken"}}
	runFileWire(t, root, req, exists)
	req.Operation = &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "file", Offset: 1, Limit: 1}}
	part := runFileWire(t, root, req, ok)
	if !bytes.Equal(part.GetData(), data[1:2]) || part.GetRevision() != first.GetRevision() {
		t.Fatal("exclusive operation changed the source")
	}
	req.Operation = &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: "file", Mode: 0o600}}
	runFileWire(t, root, req, ok)
	req.Operation = &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "file", Limit: 1}}
	if empty := runFileWire(t, root, req, ok); len(empty.GetData()) != 0 || empty.GetRevision() == first.GetRevision() {
		t.Fatal("empty replacement kept the previous range identity")
	}
	req.Directories = nil
	req.Operation = &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "project/src/file"}}
	last := runFileWire(t, root, req, ok)
	if len(last.GetData()) != 0 || last.GetInfo().GetMode() != part.GetInfo().GetMode() {
		t.Fatal("empty replacement lost the original permissions")
	}
	req.Operation = &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: "project/src/taken"}}
	if got := runFileWire(t, root, req, ok); !bytes.Equal(got.GetData(), create.GetData()) {
		t.Fatal("exclusive operation replaced the destination")
	}
	req.Directories = dirs
	req.Operation = &linkv1.FileSystemRequest_Move{Move: &linkv1.FileMove{Path: "file", Destination: "new"}}
	runFileWire(t, root, req, ok)
	req.Operation = &linkv1.FileSystemRequest_Remove{Remove: &linkv1.FileRemove{Path: "new"}}
	runFileWire(t, root, req, ok)
	runFileWire(t, root, req, missing)
}

func TestFileWireRejectsRetiredMutationFields(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := files.Open(dir, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	const path = "original"
	name := filepath.Join(dir, path)
	if err = os.WriteFile(name, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"", "old", strings.Repeat("r", 129)} {
		field := func(n protowire.Number) []byte {
			return protowire.AppendString(protowire.AppendTag(nil, n, protowire.BytesType), value)
		}
		write := &linkv1.FileWrite{Path: path, Data: []byte("wrong"), Mode: 0o600}
		write.ProtoReflect().SetUnknown(field(4))
		move := &linkv1.FileMove{Path: path, Destination: "new"}
		move.ProtoReflect().SetUnknown(field(3))
		remove := &linkv1.FileRemove{Path: path}
		remove.ProtoReflect().SetUnknown(field(2))
		for _, req := range []*linkv1.FileSystemRequest{
			{Operation: &linkv1.FileSystemRequest_Write{Write: write}},
			{Operation: &linkv1.FileSystemRequest_Move{Move: move}},
			{Operation: &linkv1.FileSystemRequest_Remove{Remove: remove}},
		} {
			runFileWire(t, root, req, linkv1.FileStatus_FILE_STATUS_INVALID)
			if data, readErr := os.ReadFile(name); readErr != nil || string(data) != "kept" {
				t.Fatalf("%T changed the original: %q, %v", req.GetOperation(), data, readErr)
			}
		}
	}
	if entries, readErr := os.ReadDir(dir); readErr != nil || len(entries) != 1 || entries[0].Name() != path {
		t.Fatalf("unexpected entries: %v, %v", entries, readErr)
	}
}

func TestFileWireRejectsMalformedOperationsWithoutEffects(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, err := files.Open(dir, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	const path = "original"
	name := filepath.Join(dir, path)
	if err = os.WriteFile(name, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	unknown := &linkv1.FileSystemRequest{Operation: &linkv1.FileSystemRequest_RemoveAll{RemoveAll: &linkv1.FileRemoveAll{Path: path}}}
	unknown.ProtoReflect().SetUnknown([]byte{0x10, 0x01})
	remove := &linkv1.FileRemove{Path: path}
	remove.ProtoReflect().SetUnknown([]byte{0x18, 0x01})
	for _, req := range []*linkv1.FileSystemRequest{
		{},
		unknown,
		{Operation: &linkv1.FileSystemRequest_Remove{Remove: remove}},
		{Operation: &linkv1.FileSystemRequest_Write{}},
		{Operation: &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: path, Mode: 0o1000}}},
		{Operation: &linkv1.FileSystemRequest_Rename{Rename: &linkv1.FileRename{Path: path}}},
		{Operation: &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: path, Offset: 1}}},
		{Operation: &linkv1.FileSystemRequest_List{List: &linkv1.FileList{Path: ".", Cursor: "next"}}},
	} {
		runFileWire(t, root, req, linkv1.FileStatus_FILE_STATUS_INVALID)
	}
	runFileWire(t, root, &linkv1.FileSystemRequest{Operation: &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{
		Path: path, Data: make([]byte, files.MaxBytes+1),
	}}}, linkv1.FileStatus_FILE_STATUS_LIMIT)
	if data, readErr := os.ReadFile(name); readErr != nil || string(data) != "kept" {
		t.Fatalf("malformed operation altered the original: %v", readErr)
	}
}
