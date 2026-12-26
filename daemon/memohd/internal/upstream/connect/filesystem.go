package connect

import (
	"errors"
	"io/fs"
	"syscall"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	files "github.com/felinics/memoh/v2/daemon/memohd/internal/filesystem"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

var fileActions = map[linkv1.FileAction]files.Action{
	linkv1.FileAction_FILE_ACTION_STAT:         files.Stat,
	linkv1.FileAction_FILE_ACTION_STAT_TARGET:  files.StatTarget,
	linkv1.FileAction_FILE_ACTION_READ:         files.Read,
	linkv1.FileAction_FILE_ACTION_LIST:         files.List,
	linkv1.FileAction_FILE_ACTION_WRITE:        files.Write,
	linkv1.FileAction_FILE_ACTION_CREATE:       files.Create,
	linkv1.FileAction_FILE_ACTION_MKDIR:        files.Mkdir,
	linkv1.FileAction_FILE_ACTION_RENAME:       files.Rename,
	linkv1.FileAction_FILE_ACTION_MOVE:         files.Move,
	linkv1.FileAction_FILE_ACTION_REMOVE:       files.Remove,
	linkv1.FileAction_FILE_ACTION_REMOVE_ALL:   files.RemoveAll,
	linkv1.FileAction_FILE_ACTION_COPY:         files.Copy,
	linkv1.FileAction_FILE_ACTION_CHMOD:        files.Chmod,
	linkv1.FileAction_FILE_ACTION_READLINK:     files.Readlink,
	linkv1.FileAction_FILE_ACTION_CANONICALIZE: files.Canonicalize,
}

func fileCommand(req *linkv1.FileSystemRequest) upstream.Command {
	r := &files.Request{Action: fileActions[req.GetAction()], Directories: req.GetDirectories(), Path: req.GetPath(), Destination: req.GetDestination(), Mode: fs.FileMode(req.GetMode()), Data: req.GetData(), Offset: req.GetOffset(), Limit: req.GetLimit(), Expected: req.GetExpectedRevision(), Cursor: req.GetCursor()}
	return upstream.Command{ID: req.GetId(), File: r}
}

func fileEntry(i files.Entry) *linkv1.FileEntry {
	return &linkv1.FileEntry{Name: i.Name, Size: i.Size, Mode: uint32(i.Mode), ModTimeUnixNanos: i.ModTime.UnixNano()}
}

func fileReply(r upstream.Reply) *linkv1.ConnectRequest {
	v := r.File
	reply := &linkv1.FileSystemReply{Id: r.CommandID, Status: fileStatus(r.FileError), Revision: v.Revision}
	if r.FileError == nil {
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
		return linkv1.FileStatus_FILE_STATUS_IO_ERROR
	}
}
