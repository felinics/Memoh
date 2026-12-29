package link

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"time"
	"uuid"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var fileFailures = map[linkv1.FileStatus]error{
	linkv1.FileStatus_FILE_STATUS_NOT_FOUND:       fs.ErrNotExist,
	linkv1.FileStatus_FILE_STATUS_EXISTS:          fs.ErrExist,
	linkv1.FileStatus_FILE_STATUS_DENIED:          fs.ErrPermission,
	linkv1.FileStatus_FILE_STATUS_INVALID:         fs.ErrInvalid,
	linkv1.FileStatus_FILE_STATUS_LIMIT:           public.ErrFileLimit,
	linkv1.FileStatus_FILE_STATUS_CONFLICT:        public.ErrRevisionConflict,
	linkv1.FileStatus_FILE_STATUS_UNSUPPORTED:     public.ErrUnsupported,
	linkv1.FileStatus_FILE_STATUS_IO_ERROR:        public.ErrFileIO,
	linkv1.FileStatus_FILE_STATUS_UNKNOWN_OUTCOME: public.ErrOutcomeUnknown,
}

// FileCall never retries a mutation after the first transport write.
func (c *serverConn) FileCall(ctx context.Context, r files.Request) (files.Result, error) {
	return c.fileCall(ctx, r, c.fileOperation(ctx, r))
}

func (c *serverConn) fileCall(ctx context.Context, r files.Request, op *operation) (files.Result, error) {
	if !c.caps.SupportsFiles {
		return files.Result{}, public.ErrUnsupported
	}
	select {
	case c.fileSlots <- struct{}{}:
		defer func() { <-c.fileSlots }()
	default:
		return files.Result{}, public.ErrFileLimit
	}
	req, err := encodeFileRequest(r)
	if err != nil {
		return files.Result{}, err
	}
	msg := &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_FileRequest{FileRequest: req}}
	switch {
	case r.Action == files.ApplyPatch:
		// Verify exactly the bytes and directories queued for this connection.
		r.Data, r.Directories = []byte(req.GetApplyPatch().GetPatch()), req.GetDirectories()
	case op.toolRead:
		r.Path, r.Directories = req.GetRead().GetPath(), req.GetDirectories()
	case op.contextRead:
		r.Directories = req.GetDirectories()
	}
	op.file = &r
	reply, err := exchange(ctx, c, msg, req.GetId(), c.filePending, op)
	if err != nil {
		if r.Mutates() && (!errors.Is(err, connections.ErrNotSent) || errors.Is(err, public.ErrOutcomeUnknown)) {
			return files.Result{}, errors.Join(public.ErrOutcomeUnknown, ctx.Err())
		}
		if ctx.Err() != nil {
			return files.Result{}, ctx.Err()
		}
		return files.Result{}, public.ErrWorkspaceOffline
	}
	return decodeFileReply(r, reply)
}

// Never discard an option when narrowing a holder request to one machine operation.
func encodeFileRequest(r files.Request) (*linkv1.FileSystemRequest, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if !validFileRange(r) {
		return nil, fs.ErrInvalid
	}
	if r.Offset > files.MaxBytes || r.Action == files.List && r.Limit > files.MaxEntries {
		return nil, public.ErrFileLimit
	}
	req := &linkv1.FileSystemRequest{Id: uuid.NewV7().String(), Directories: slices.Clone(r.Directories)}
	if r.Mutates() {
		if err := setFileMutation(req, r); err != nil {
			return nil, err
		}
	} else if err := setFileQuery(req, r); err != nil {
		return nil, err
	}
	return req, nil
}

func setFileQuery(req *linkv1.FileSystemRequest, r files.Request) error {
	if r.Destination != "" || r.Mode != 0 || len(r.Data) != 0 {
		return fs.ErrInvalid
	}
	switch r.Action {
	case files.Stat:
		req.Operation = &linkv1.FileSystemRequest_Stat{Stat: &linkv1.FileStat{Path: r.Path}}
	case files.StatTarget:
		req.Operation = &linkv1.FileSystemRequest_StatTarget{StatTarget: &linkv1.FileStatTarget{Path: r.Path}}
	case files.Read:
		req.Operation = &linkv1.FileSystemRequest_Read{Read: &linkv1.FileRead{Path: r.Path, Offset: r.Offset, Limit: r.Limit}}
	case files.List:
		req.Operation = &linkv1.FileSystemRequest_List{List: &linkv1.FileList{Path: r.Path, Cursor: r.Cursor, Limit: r.Limit}}
	case files.Readlink:
		req.Operation = &linkv1.FileSystemRequest_Readlink{Readlink: &linkv1.FileReadlink{Path: r.Path}}
	case files.Canonicalize:
		req.Operation = &linkv1.FileSystemRequest_Canonicalize{Canonicalize: &linkv1.FileCanonicalize{Path: r.Path}}
	default:
		return public.ErrUnsupported
	}
	return nil
}

func validFileRange(r files.Request) bool {
	if r.Limit == 0 {
		return r.Offset == 0 && r.Cursor == ""
	}
	return r.Action == files.Read && r.Cursor == "" || r.Action == files.List && r.Offset == 0
}

func validMutationFields(r files.Request) bool {
	if r.Action == files.ApplyPatch {
		return r.Path == "" && r.Destination == "" && r.Mode == 0
	}
	if r.Destination != "" && r.Action != files.Move && r.Action != files.Rename && r.Action != files.Copy {
		return false
	}
	if r.Action == files.Write || r.Action == files.Create {
		return true
	}
	return len(r.Data) == 0 && (r.Mode == 0 || r.Action == files.Mkdir || r.Action == files.Chmod)
}

func setFileMutation(req *linkv1.FileSystemRequest, r files.Request) error {
	if !validMutationFields(r) {
		return fs.ErrInvalid
	}
	switch r.Action {
	case files.ApplyPatch:
		req.Operation = &linkv1.FileSystemRequest_ApplyPatch{ApplyPatch: &linkv1.FileApplyPatch{Patch: string(r.Data)}}
	case files.Write:
		req.Operation = &linkv1.FileSystemRequest_Write{Write: &linkv1.FileWrite{Path: r.Path, Data: slices.Clone(r.Data), Mode: uint32(r.Mode)}}
	case files.Create:
		req.Operation = &linkv1.FileSystemRequest_Create{Create: &linkv1.FileCreate{Path: r.Path, Data: slices.Clone(r.Data), Mode: uint32(r.Mode)}}
	case files.Mkdir:
		req.Operation = &linkv1.FileSystemRequest_Mkdir{Mkdir: &linkv1.FileMkdir{Path: r.Path, Mode: uint32(r.Mode)}}
	case files.Chmod:
		req.Operation = &linkv1.FileSystemRequest_Chmod{Chmod: &linkv1.FileChmod{Path: r.Path, Mode: uint32(r.Mode)}}
	case files.Rename:
		req.Operation = &linkv1.FileSystemRequest_Rename{Rename: &linkv1.FileRename{Path: r.Path, Destination: r.Destination}}
	case files.Move:
		req.Operation = &linkv1.FileSystemRequest_Move{Move: &linkv1.FileMove{Path: r.Path, Destination: r.Destination}}
	case files.Copy:
		req.Operation = &linkv1.FileSystemRequest_Copy{Copy: &linkv1.FileCopy{Path: r.Path, Destination: r.Destination}}
	case files.Remove:
		req.Operation = &linkv1.FileSystemRequest_Remove{Remove: &linkv1.FileRemove{Path: r.Path}}
	case files.RemoveAll:
		req.Operation = &linkv1.FileSystemRequest_RemoveAll{RemoveAll: &linkv1.FileRemoveAll{Path: r.Path}}
	default:
		return public.ErrUnsupported
	}
	return nil
}

func fileInfo(i *linkv1.FileEntry) public.FileInfo {
	return public.FileInfo{Name: i.GetName(), Mode: fs.FileMode(i.GetMode()), Size: i.GetSize(), ModTime: time.Unix(0, i.GetModTimeUnixNanos())}
}

func validFileReplyShape(r files.Request, reply *linkv1.FileSystemReply) bool {
	if r.Action == files.ApplyPatch && reply.GetStatus() == linkv1.FileStatus_FILE_STATUS_OK {
		return reply.GetPatch() != nil && proto.Equal(reply, &linkv1.FileSystemReply{
			Id: reply.GetId(), Status: reply.GetStatus(), Patch: reply.GetPatch(),
		}) && knownFields(reply.GetPatch().ProtoReflect())
	}
	if reply.GetPatch() != nil {
		return false
	}
	if r.Mutates() {
		// Only the request ID and status may acknowledge a mutation, even on failure.
		return proto.Equal(reply, &linkv1.FileSystemReply{Id: reply.GetId(), Status: reply.GetStatus()})
	}
	revision := reply.GetRevision()
	if r.Action == files.Read && r.Limit > 0 && reply.GetStatus() == linkv1.FileStatus_FILE_STATUS_OK {
		return revision != "" && len(revision) <= files.MaxRevisionBytes
	}
	return revision == ""
}

func fileReplyError(r files.Request, reply *linkv1.FileSystemReply) error {
	if !validFileReplyShape(r, reply) {
		return badFileReply(r)
	}
	if reply.GetStatus() == linkv1.FileStatus_FILE_STATUS_OK {
		return nil
	}
	if err := fileFailures[reply.GetStatus()]; err != nil {
		return err
	}
	return badFileReply(r)
}

func decodeFileReply(r files.Request, reply *linkv1.FileSystemReply) (files.Result, error) {
	var result files.Result
	if err := fileReplyError(r, reply); err != nil {
		return result, err
	}
	if len(reply.GetData()) > files.MaxBytes || len(reply.GetEntries()) > files.MaxEntries ||
		len(reply.GetPath()) > files.MaxPathBytes || len(reply.GetNextCursor()) > files.MaxCursorBytes {
		return result, badFileReply(r)
	}
	switch r.Action {
	case files.ApplyPatch:
		return decodePatchResult(r, reply.GetPatch())
	case files.Stat, files.StatTarget, files.Read:
		return decodeFileInfo(r, reply)
	case files.List:
		return decodeDirectoryPage(r, reply)
	case files.Readlink, files.Canonicalize:
		result.Path = reply.GetPath()
	case files.Write, files.Create, files.Mkdir, files.Rename, files.Move, files.Remove, files.RemoveAll, files.Copy, files.Chmod:
		// These operations acknowledge success without a payload.
	}
	return result, nil
}

func decodeFileInfo(r files.Request, reply *linkv1.FileSystemReply) (files.Result, error) {
	info := reply.GetInfo()
	if info == nil || info.GetSize() < 0 {
		return files.Result{}, public.ErrFileIO
	}
	var result files.Result
	result.Info = fileInfo(info)
	if r.Action != files.Read {
		return result, nil
	}
	if !result.Info.Mode.IsRegular() || result.Info.Size > files.MaxBytes {
		return files.Result{}, public.ErrFileIO
	}
	length := result.Info.Size - r.Offset
	if r.Limit > 0 {
		length = min(length, int64(r.Limit))
	}
	if int64(len(reply.GetData())) != length {
		return files.Result{}, public.ErrFileIO
	}
	result.Data, result.Revision = reply.GetData(), reply.GetRevision()
	return result, nil
}

func decodeDirectoryPage(r files.Request, reply *linkv1.FileSystemReply) (files.Result, error) {
	entries := reply.GetEntries()
	if r.Limit > 0 && len(entries) > int(r.Limit) {
		return files.Result{}, public.ErrFileIO
	}
	var result files.Result
	result.NextCursor = reply.GetNextCursor()
	for _, item := range entries {
		if item.GetName() == "" || item.GetSize() < 0 {
			return files.Result{}, public.ErrFileIO
		}
		result.Entries = append(result.Entries, fileInfo(item))
	}
	return result, nil
}

func badFileReply(r files.Request) error {
	if r.Mutates() {
		return public.ErrOutcomeUnknown
	}
	return public.ErrFileIO
}
