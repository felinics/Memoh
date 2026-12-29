package link

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

type fileMutationPeer struct {
	linkPeer
	conn   *serverConn
	writes int
}

func TestFileWireOperations(t *testing.T) {
	t.Parallel()
	const path, dst = "source", "target"
	data := []byte{0, 0xff, 1}
	tests := []struct {
		in   files.Request
		want proto.Message
	}{
		{files.Request{Action: files.Stat}, &linkv1.FileStat{Path: path}},
		{files.Request{Action: files.StatTarget}, &linkv1.FileStatTarget{Path: path}},
		{files.Request{Action: files.Read, Offset: 5, Limit: 9}, &linkv1.FileRead{Path: path, Offset: 5, Limit: 9}},
		{files.Request{Action: files.List, Cursor: "next", Limit: 2}, &linkv1.FileList{Path: path, Cursor: "next", Limit: 2}},
		{files.Request{Action: files.Write, Mode: 0o640, Data: data}, &linkv1.FileWrite{Path: path, Mode: 0o640, Data: data}},
		{files.Request{Action: files.Create, Mode: 0o600, Data: data}, &linkv1.FileCreate{Path: path, Mode: 0o600, Data: data}},
		{files.Request{Action: files.Mkdir, Mode: 0o750}, &linkv1.FileMkdir{Path: path, Mode: 0o750}},
		{files.Request{Action: files.Rename, Destination: dst}, &linkv1.FileRename{Path: path, Destination: dst}},
		{files.Request{Action: files.Move, Destination: dst}, &linkv1.FileMove{Path: path, Destination: dst}},
		{files.Request{Action: files.Remove}, &linkv1.FileRemove{Path: path}},
		{files.Request{Action: files.RemoveAll}, &linkv1.FileRemoveAll{Path: path}},
		{files.Request{Action: files.Copy, Destination: dst}, &linkv1.FileCopy{Path: path, Destination: dst}},
		{files.Request{Action: files.Chmod, Mode: 0o700}, &linkv1.FileChmod{Path: path, Mode: 0o700}},
		{files.Request{Action: files.Readlink}, &linkv1.FileReadlink{Path: path}},
		{files.Request{Action: files.Canonicalize}, &linkv1.FileCanonicalize{Path: path}},
	}
	for _, tc := range tests {
		t.Run(string(tc.in.Action), func(t *testing.T) {
			tc.in.Path, tc.in.Directories = path, []string{"project", "src"}
			req, err := encodeFileRequest(tc.in)
			if err != nil || req.GetId() == "" || !slices.Equal(req.GetDirectories(), tc.in.Directories) {
				t.Fatalf("file route: %v, %v", req, err)
			}
			m := req.ProtoReflect()
			op := m.WhichOneof(m.Descriptor().Oneofs().ByName("operation"))
			if op == nil || string(op.Name()) != string(tc.in.Action) || !proto.Equal(m.Get(op).Message().Interface(), tc.want) {
				t.Fatalf("wrong operation: %v, want %v", req, tc.want)
			}
		})
	}
}

func TestFileWireRejectsLossyRequests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   files.Request
		want error
	}{
		{files.Request{}, public.ErrUnsupported},
		{files.Request{Action: "unsupported"}, public.ErrUnsupported},
		{files.Request{Action: files.Stat, Data: []byte{1}}, fs.ErrInvalid},
		{files.Request{Action: files.StatTarget, Limit: 1}, fs.ErrInvalid},
		{files.Request{Action: files.Read, Offset: -1, Limit: 1}, fs.ErrInvalid},
		{files.Request{Action: files.Read, Offset: 1}, fs.ErrInvalid},
		{files.Request{Action: files.Read, Cursor: "page", Limit: 1}, fs.ErrInvalid},
		{files.Request{Action: files.List, Cursor: "page"}, fs.ErrInvalid},
		{files.Request{Action: files.List, Limit: files.MaxEntries + 1}, public.ErrFileLimit},
		{files.Request{Action: files.Read, Offset: files.MaxBytes + 1, Limit: 1}, public.ErrFileLimit},
		{files.Request{Action: files.Write, Mode: fs.ModeSetuid}, fs.ErrInvalid},
		{files.Request{Action: files.Write, Data: make([]byte, files.MaxBytes+1)}, public.ErrFileLimit},
		{files.Request{Action: files.Write, Destination: "other"}, fs.ErrInvalid},
		{files.Request{Action: files.Create, Destination: "other"}, fs.ErrInvalid},
		{files.Request{Action: files.Move}, fs.ErrInvalid},
		{files.Request{Action: files.Rename, Destination: "other", Data: []byte{1}}, fs.ErrInvalid},
		{files.Request{Action: files.Copy, Destination: "other", Mode: 0o600}, fs.ErrInvalid},
		{files.Request{Action: files.RemoveAll, Mode: 0o600}, fs.ErrInvalid},
		{files.Request{Action: files.Remove, Destination: "other"}, fs.ErrInvalid},
		{files.Request{Action: files.Chmod, Limit: 2}, fs.ErrInvalid},
	} {
		tc.in.Path = "file"
		if req, err := encodeFileRequest(tc.in); req != nil || !errors.Is(err, tc.want) {
			t.Errorf("%s: got request %t, error %v, want %v", tc.in.Action, req != nil, err, tc.want)
		}
	}
}

func TestFileWireRevisionOnlyOnRangeReads(t *testing.T) {
	t.Parallel()
	full := files.Request{Action: files.Read}
	part := files.Request{Action: files.Read, Limit: 2}
	for _, tc := range []struct {
		name     string
		request  files.Request
		data     string
		revision string
		want     error
	}{
		{"whole file", full, "abc", "", nil},
		{"short file", full, "ab", "", public.ErrFileIO},
		{"versioned whole file", full, "abc", "v1", public.ErrFileIO},
		{"first range", part, "ab", "v1", nil},
		{"short range", part, "a", "v1", public.ErrFileIO},
		{"missing revision", part, "ab", "", public.ErrFileIO},
		{"oversized revision", part, "ab", strings.Repeat("r", files.MaxRevisionBytes+1), public.ErrFileIO},
		{"versioned stat", files.Request{Action: files.Stat}, "", "v1", public.ErrFileIO},
		{"versioned write", files.Request{Action: files.Write}, "", "v1", public.ErrOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := decodeFileReply(tc.request, &linkv1.FileSystemReply{
				Status: linkv1.FileStatus_FILE_STATUS_OK, Info: &linkv1.FileEntry{Size: 3},
				Data: []byte(tc.data), Revision: tc.revision,
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if err == nil && (out.Info.Size != 3 || string(out.Data) != tc.data || out.Revision != tc.revision) {
				t.Fatalf("changed read result: %+v", out)
			}
			if err != nil && (out.Data != nil || out.Revision != "") {
				t.Fatal("malformed reply exposed file contents or a revision")
			}
		})
	}
}

func (p *fileMutationPeer) Send(msg any) error {
	res, ok := msg.(*linkv1.ConnectResponse)
	if !ok || res.GetFileRequest().GetWrite() == nil {
		return errors.New("expected a file write")
	}
	p.writes++
	reply := &linkv1.FileSystemReply{Id: res.GetFileRequest().GetId(), Status: linkv1.FileStatus_FILE_STATUS_OK}
	if p.writes == 1 {
		// A retry would get a clean acknowledgement and mask the ambiguous first write.
		reply.ProtoReflect().SetUnknown(protowire.AppendString(protowire.AppendTag(nil, 99, protowire.BytesType), "error"))
	}
	deliver(p.conn, p.conn.filePending, reply.GetId(), reply)
	return nil
}

func TestFileWriteDoesNotReplayMalformedReply(t *testing.T) {
	t.Parallel()
	peer := &fileMutationPeer{}
	peer.serve = func(stream linkv1connect.LinkServiceConnectServerStream) {
		svc := NewService(nil, nil, nil, Timing{})
		c := newServerConn(stream, svc, uuid.NewV7(), domain.NewCredentialID())
		defer c.silence.Stop()
		defer c.Close(connections.CloseUnspecified)
		peer.conn = c
		c.caps.SupportsFiles = true
		c.authorize = func(ctx context.Context, _ *operation, _ bool) error { return c.checkSendRoute(ctx) }
		svc.registry.Track(c.entry)
		svc.registry.Assign(c.entry, public.NewWorkspaceID(), connection.Assignment{StartSequence: 1, Epoch: 1})
		if !svc.registry.Adopt(c.entry) {
			t.Fatal("could not establish route")
		}
		_, err := c.FileCall(t.Context(), files.Request{Action: files.Write, Path: "target", Data: []byte("content")})
		if !errors.Is(err, public.ErrOutcomeUnknown) || peer.writes != 1 || len(c.filePending) != 0 {
			t.Fatalf("got %v after %d writes, %d pending", err, peer.writes, len(c.filePending))
		}
	}
	rpc := connect.NewServer()
	linkv1connect.RegisterLinkServiceHandler(rpc, peer)
	if err := rpc.Call(t.Context(), linkv1connect.LinkServiceConnectProcedure, nil, peer); err != nil {
		t.Fatal(err)
	}
}
