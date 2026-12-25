package link

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var _ files.Link = (*Daemon)(nil)

var fileActions = map[files.Action]linkv1.FileAction{
	files.Stat:         linkv1.FileAction_FILE_ACTION_STAT,
	files.StatTarget:   linkv1.FileAction_FILE_ACTION_STAT_TARGET,
	files.Read:         linkv1.FileAction_FILE_ACTION_READ,
	files.List:         linkv1.FileAction_FILE_ACTION_LIST,
	files.Write:        linkv1.FileAction_FILE_ACTION_WRITE,
	files.Create:       linkv1.FileAction_FILE_ACTION_CREATE,
	files.Mkdir:        linkv1.FileAction_FILE_ACTION_MKDIR,
	files.Rename:       linkv1.FileAction_FILE_ACTION_RENAME,
	files.Move:         linkv1.FileAction_FILE_ACTION_MOVE,
	files.Remove:       linkv1.FileAction_FILE_ACTION_REMOVE,
	files.RemoveAll:    linkv1.FileAction_FILE_ACTION_REMOVE_ALL,
	files.Copy:         linkv1.FileAction_FILE_ACTION_COPY,
	files.Chmod:        linkv1.FileAction_FILE_ACTION_CHMOD,
	files.Readlink:     linkv1.FileAction_FILE_ACTION_READLINK,
	files.Canonicalize: linkv1.FileAction_FILE_ACTION_CANONICALIZE,
}

// FileCall never redirects a request across a change of connection. A
// mutation can be reported as unsent only before its first transport write.
func (d *Daemon) FileCall(ctx context.Context, target shared.Machine, r files.Request) (files.Result, error) {
	c, err := d.route(target.Tenant, target.Workspace)
	if err != nil {
		return files.Result{}, public.ErrWorkspaceOffline
	}
	if !c.supportsFiles || c.assignment.StartSequence != target.Start || c.assignment.Epoch != target.Epoch || c.credentialID != target.Credential {
		return files.Result{}, public.ErrWorkspaceRestarted
	}
	action, ok := fileActions[r.Action]
	if !ok {
		return files.Result{}, public.ErrUnsupported
	}
	select {
	case c.fileSlots <- struct{}{}:
		defer func() { <-c.fileSlots }()
	default:
		return files.Result{}, public.ErrFileLimit
	}
	req := &linkv1.FileSystemRequest{
		Id: uuid.NewV7().String(), Action: action, Path: r.Path, Directories: r.Directories,
		Destination: r.Destination, ExpectedRevision: r.Expected, Mode: uint32(r.Mode),
		Data: slices.Clone(r.Data), Limit: r.Limit, Offset: r.Offset, Cursor: r.Cursor,
	}
	msg := &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_FileRequest{FileRequest: req}}
	reply, err := exchange(ctx, c, msg, req.GetId(), c.filePending)
	if err != nil {
		if r.Mutates() && !errors.Is(err, errNotSent) {
			return files.Result{}, errors.Join(public.ErrOutcomeUnknown, ctx.Err())
		}
		if ctx.Err() != nil {
			return files.Result{}, ctx.Err()
		}
		return files.Result{}, public.ErrWorkspaceOffline
	}
	return decodeFileReply(r, reply)
}

func fileInfo(i *linkv1.FileEntry) public.FileInfo {
	return public.FileInfo{Name: i.GetName(), Mode: fs.FileMode(i.GetMode()), Size: i.GetSize(), ModTime: time.Unix(0, i.GetModTimeUnixNanos())}
}

func fileReplyError(r files.Request, reply *linkv1.FileSystemReply) error {
	if len(reply.GetRevision()) > files.MaxRevisionBytes {
		return badFileReply(r)
	}
	switch reply.GetStatus() {
	case linkv1.FileStatus_FILE_STATUS_OK:
		return nil
	case linkv1.FileStatus_FILE_STATUS_NOT_FOUND:
		return fs.ErrNotExist
	case linkv1.FileStatus_FILE_STATUS_EXISTS:
		return fs.ErrExist
	case linkv1.FileStatus_FILE_STATUS_DENIED:
		return fs.ErrPermission
	case linkv1.FileStatus_FILE_STATUS_INVALID:
		return fs.ErrInvalid
	case linkv1.FileStatus_FILE_STATUS_LIMIT:
		return public.ErrFileLimit
	case linkv1.FileStatus_FILE_STATUS_CONFLICT:
		return &public.RevisionConflictError{Current: reply.GetRevision()}
	case linkv1.FileStatus_FILE_STATUS_UNSUPPORTED:
		return public.ErrUnsupported
	case linkv1.FileStatus_FILE_STATUS_IO_ERROR:
		return public.ErrFileIO
	case linkv1.FileStatus_FILE_STATUS_UNKNOWN_OUTCOME:
		return public.ErrOutcomeUnknown
	default:
		return badFileReply(r)
	}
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
	case files.Stat, files.StatTarget, files.Read:
		return decodeFileVersion(r, reply)
	case files.Create, files.Write, files.Copy:
		if reply.GetRevision() == "" {
			return result, public.ErrOutcomeUnknown
		}
		result.Revision = reply.GetRevision()
	case files.List:
		return decodeDirectoryPage(r, reply)
	case files.Readlink, files.Canonicalize:
		result.Path = reply.GetPath()
	case files.Mkdir, files.Rename, files.Move, files.Remove, files.RemoveAll, files.Chmod:
		// These operations acknowledge success without a payload.
	}
	return result, nil
}

func decodeFileVersion(r files.Request, reply *linkv1.FileSystemReply) (files.Result, error) {
	info := reply.GetInfo()
	if info == nil || info.GetSize() < 0 {
		return files.Result{}, public.ErrFileIO
	}
	v := public.FileVersion{Info: fileInfo(info), Data: reply.GetData(), Revision: reply.GetRevision()}
	if r.Action == files.Read {
		if v.Revision == "" || !v.Info.Mode.IsRegular() || v.Info.Size > files.MaxBytes {
			return files.Result{}, public.ErrFileIO
		}
		length := v.Info.Size - r.Offset
		if r.Limit > 0 {
			length = min(length, int64(r.Limit))
		}
		if int64(len(v.Data)) != length {
			return files.Result{}, public.ErrFileIO
		}
	}
	return files.Result{FileVersion: v}, nil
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
