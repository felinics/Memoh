package connect

import (
	"errors"
	"io/fs"
	"math"
	"syscall"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	files "github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

type filePayload interface {
	proto.Message
	GetPath() string
}

// Keep malformed requests on the file reply path. An empty file request has
// no path or action and is rejected by the local filesystem before execution.
func fileCommand(req *linkv1.FileSystemRequest) upstream.Command {
	cmd := upstream.Command{ID: req.GetId(), File: &files.Request{}}
	if cmd.ID == "" || !knownMessage(req) {
		return cmd
	}
	r := decodeFileOperation(req)
	if r.Action != "" {
		r.Directories = req.GetDirectories()
		cmd.File = &r
	}
	return cmd
}

// Reject unknown fields so retired write conditions cannot become unconditional edits.
func fileOperation(op filePayload, r files.Request) files.Request {
	if op.GetPath() == "" || len(op.ProtoReflect().GetUnknown()) != 0 {
		return files.Request{}
	}
	r.Path = op.GetPath()
	return r
}

func decodeFileOperation(req *linkv1.FileSystemRequest) files.Request {
	switch op := req.GetOperation().(type) {
	case *linkv1.FileSystemRequest_Stat:
		return fileOperation(op.Stat, files.Request{Action: files.Stat})
	case *linkv1.FileSystemRequest_StatTarget:
		return fileOperation(op.StatTarget, files.Request{Action: files.StatTarget})
	case *linkv1.FileSystemRequest_Read:
		v := op.Read
		if v.GetOffset() != 0 && v.GetLimit() == 0 {
			return files.Request{}
		}
		return fileOperation(v, files.Request{Action: files.Read, Offset: v.GetOffset(), Limit: v.GetLimit()})
	case *linkv1.FileSystemRequest_List:
		v := op.List
		if v.GetCursor() != "" && v.GetLimit() == 0 {
			return files.Request{}
		}
		return fileOperation(v, files.Request{Action: files.List, Cursor: v.GetCursor(), Limit: v.GetLimit()})
	case *linkv1.FileSystemRequest_Readlink:
		return fileOperation(op.Readlink, files.Request{Action: files.Readlink})
	case *linkv1.FileSystemRequest_Canonicalize:
		return fileOperation(op.Canonicalize, files.Request{Action: files.Canonicalize})
	default:
		return decodeFileMutation(req)
	}
}

func decodeFileMutation(req *linkv1.FileSystemRequest) files.Request {
	switch op := req.GetOperation().(type) {
	case *linkv1.FileSystemRequest_ApplyPatch:
		if !knownMessage(op.ApplyPatch) || op.ApplyPatch.GetPatch() == "" {
			return files.Request{}
		}
		return files.Request{Action: files.ApplyPatch, Data: []byte(op.ApplyPatch.GetPatch())}
	case *linkv1.FileSystemRequest_Write:
		return fileOperation(op.Write, files.Request{Action: files.Write, Data: op.Write.GetData(), Mode: fs.FileMode(op.Write.GetMode())})
	case *linkv1.FileSystemRequest_Move:
		return fileOperation(op.Move, files.Request{Action: files.Move, Destination: op.Move.GetDestination()})
	case *linkv1.FileSystemRequest_Remove:
		return fileOperation(op.Remove, files.Request{Action: files.Remove})
	case *linkv1.FileSystemRequest_Create:
		return fileOperation(op.Create, files.Request{Action: files.Create, Data: op.Create.GetData(), Mode: fs.FileMode(op.Create.GetMode())})
	case *linkv1.FileSystemRequest_Mkdir:
		return fileOperation(op.Mkdir, files.Request{Action: files.Mkdir, Mode: fs.FileMode(op.Mkdir.GetMode())})
	case *linkv1.FileSystemRequest_Chmod:
		return fileOperation(op.Chmod, files.Request{Action: files.Chmod, Mode: fs.FileMode(op.Chmod.GetMode())})
	case *linkv1.FileSystemRequest_Rename:
		return fileOperation(op.Rename, files.Request{Action: files.Rename, Destination: op.Rename.GetDestination()})
	case *linkv1.FileSystemRequest_Copy:
		return fileOperation(op.Copy, files.Request{Action: files.Copy, Destination: op.Copy.GetDestination()})
	case *linkv1.FileSystemRequest_RemoveAll:
		return fileOperation(op.RemoveAll, files.Request{Action: files.RemoveAll})
	default:
		return files.Request{}
	}
}

func fileEntry(i files.Entry) *linkv1.FileEntry {
	return &linkv1.FileEntry{Name: i.Name, Size: i.Size, Mode: uint32(i.Mode), ModTimeUnixNanos: i.ModTime.UnixNano()}
}

func fileReply(r upstream.Reply) *linkv1.ConnectRequest {
	v := r.File
	reply := &linkv1.FileSystemReply{Id: r.CommandID, Status: fileStatus(r.FileError)}
	if v.Patch != nil {
		reply.Patch = patchReply(v, r.FileError)
		reply.Status = linkv1.FileStatus_FILE_STATUS_OK
		if reply.GetPatch() == nil {
			reply.Status = linkv1.FileStatus_FILE_STATUS_UNKNOWN_OUTCOME
		}
	} else if r.FileError == nil {
		reply.Revision = v.Revision
		reply.Data, reply.Path, reply.NextCursor = v.Data, v.Path, v.NextCursor
		if v.Info.Name != "" {
			reply.Info = fileEntry(v.Info)
		}
		for _, i := range v.Entries {
			reply.Entries = append(reply.Entries, fileEntry(i))
		}
	}
	return &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_FileReply{FileReply: reply}}
}

// A failed step still has a successful transport reply. Only send the
// bounded evidence and the underlying file status, never a native error.
func patchReply(v *files.Result, err error) *linkv1.FilePatchResult {
	if v.Data != nil || v.Info != (files.Entry{}) || v.Entries != nil || v.Revision != "" || v.NextCursor != "" || v.Path != "" || !v.Patch.Valid() {
		return nil
	}
	result := &linkv1.FilePatchResult{Failure: patchFailure(err), Changes: make([]*linkv1.FilePatchChange, len(v.Patch.Changes))}
	for i, c := range v.Patch.Changes {
		if c.Added < 0 || c.Added > math.MaxInt32 || c.Removed < 0 || c.Removed > math.MaxInt32 {
			return nil
		}
		result.Changes[i] = &linkv1.FilePatchChange{
			Operation: c.Operation, Status: string(c.Status), Moved: c.Moved, Added: int32(c.Added), Removed: int32(c.Removed),
		}
	}
	return result
}

func patchFailure(err error) linkv1.FileStatus {
	if err == nil {
		return linkv1.FileStatus_FILE_STATUS_UNSPECIFIED
	}
	status := fileStatus(err)
	// Context mismatches alone do not prove a file revision changed.
	if status == linkv1.FileStatus_FILE_STATUS_CONFLICT && errors.Is(err, patch.ErrConflict) && !errors.Is(err, fileops.ErrRevisionConflict) {
		return linkv1.FileStatus_FILE_STATUS_UNSPECIFIED
	}
	return status
}

func fileStatus(err error) linkv1.FileStatus {
	switch {
	case err == nil:
		return linkv1.FileStatus_FILE_STATUS_OK
	case errors.Is(err, files.ErrUnknown):
		return linkv1.FileStatus_FILE_STATUS_UNKNOWN_OUTCOME
	case errors.Is(err, files.ErrConflict):
		return linkv1.FileStatus_FILE_STATUS_CONFLICT
	case errors.Is(err, files.ErrLimit):
		return linkv1.FileStatus_FILE_STATUS_LIMIT
	case errors.Is(err, fs.ErrNotExist):
		return linkv1.FileStatus_FILE_STATUS_NOT_FOUND
	case errors.Is(err, fs.ErrExist), errors.Is(err, syscall.ENOTEMPTY):
		return linkv1.FileStatus_FILE_STATUS_EXISTS
	case errors.Is(err, fs.ErrPermission):
		return linkv1.FileStatus_FILE_STATUS_DENIED
	case errors.Is(err, fs.ErrInvalid), errors.Is(err, syscall.ENOTDIR):
		return linkv1.FileStatus_FILE_STATUS_INVALID
	case errors.Is(err, errors.ErrUnsupported):
		return linkv1.FileStatus_FILE_STATUS_UNSUPPORTED
	default:
		return patchStatus(err)
	}
}

func patchStatus(err error) linkv1.FileStatus {
	switch {
	case errors.Is(err, fileops.ErrOutcomeUnknown):
		return linkv1.FileStatus_FILE_STATUS_UNKNOWN_OUTCOME
	case errors.Is(err, fileops.ErrRevisionConflict), errors.Is(err, patch.ErrConflict):
		return linkv1.FileStatus_FILE_STATUS_CONFLICT
	case errors.Is(err, fileops.ErrFileLimit):
		return linkv1.FileStatus_FILE_STATUS_LIMIT
	case errors.Is(err, patch.ErrInvalid):
		return linkv1.FileStatus_FILE_STATUS_INVALID
	case errors.Is(err, fileops.ErrUnsupported):
		return linkv1.FileStatus_FILE_STATUS_UNSUPPORTED
	default:
		return linkv1.FileStatus_FILE_STATUS_IO_ERROR
	}
}
