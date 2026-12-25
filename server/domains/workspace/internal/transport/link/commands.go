package link

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"slices"
	"time"
	"uuid"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/linkhub"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

var (
	errViewerReply = errors.New("workspace link: invalid viewer reply")

	fileActions = map[files.Action]linkv1.FileAction{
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
)

// Spawn sends a spawn command over the daemon link and maps the reply status.
func (c *serverConn) Spawn(ctx context.Context, req process.SpawnRequest) error {
	cmd := &linkv1.Command{
		Kind:          linkv1.CommandKind_COMMAND_KIND_SPAWN,
		TerminalId:    req.TerminalID.String(),
		StartSequence: req.BootSequence,
		TimeoutNanos:  req.TimeoutNanos,
		Argv:          slices.Clone(req.Argv),
		Dir:           req.Dir,
		Stdin:         req.Stdin,
		Directories:   slices.Clone(req.Directories),
	}
	for _, key := range slices.Sorted(maps.Keys(req.Env)) {
		cmd.Env = append(cmd.Env, key+"="+req.Env[key])
	}
	if req.PTY.Enabled() {
		if req.Stdin || !c.caps.SupportsPTY || !req.PTY.Valid() {
			return process.ErrNotConnected
		}
		cmd.Kind, cmd.PtySize = linkv1.CommandKind_COMMAND_KIND_SPAWN_PTY, linkSize(req.PTY)
	}
	reply, err := c.call(ctx, cmd)
	if errors.Is(err, linkhub.ErrNotSent) {
		return process.ErrNotSent
	}
	if err != nil {
		return public.ErrOutcomeUnknown
	}
	switch reply.GetStatus() {
	case linkv1.ReplyStatus_REPLY_STATUS_START_FAILED:
		return public.ErrStartFailed
	case linkv1.ReplyStatus_REPLY_STATUS_OK, linkv1.ReplyStatus_REPLY_STATUS_FINAL:
		return nil
	case linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT:
		return process.ErrBootChanged
	default:
		// The daemon's message may repeat the command's arguments.
		return fmt.Errorf("workspace link: spawn reply %s", reply.GetStatus())
	}
}

// Kill asks the daemon to terminate a terminal. If the command could not even be
// written in time, the connection is stuck; closing it makes the daemon reconnect
// and the next reconciliation repeats the request.
func (c *serverConn) Kill(ctx context.Context, id domain.TerminalID, bootSequence uint64) error {
	reply, err := c.call(ctx, &linkv1.Command{
		Kind: linkv1.CommandKind_COMMAND_KIND_KILL, TerminalId: id.String(), StartSequence: bootSequence,
	})
	if errors.Is(err, linkhub.ErrNotSent) && !errors.Is(err, process.ErrNotConnected) {
		c.Close(linkhub.CloseUnspecified)
	}
	if err != nil {
		return err
	}
	if reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		return errors.New("workspace link: kill reply " + reply.GetStatus().String())
	}
	return nil
}

// WriteStdin dispatches one stdin write or close-stdin command to the daemon.
func (c *serverConn) WriteStdin(ctx context.Context, req process.WriteRequest) (domain.WriteOutcome, error) {
	cmd := &linkv1.Command{TerminalId: req.TerminalID.String(), StartSequence: req.BootSequence}
	if req.Close {
		cmd.Kind = linkv1.CommandKind_COMMAND_KIND_CLOSE_STDIN
	} else {
		cmd.Kind = linkv1.CommandKind_COMMAND_KIND_WRITE_STDIN
		cmd.WriteId, cmd.Data = req.WriteID.String(), slices.Clone(req.Data)
	}
	reply, err := c.call(ctx, cmd)
	if errors.Is(err, linkhub.ErrNotSent) {
		return "", errors.Join(process.ErrNotConnected, err)
	}
	// Without a reply, the status is unspecified and the outcome unknown.
	switch reply.GetStatus() {
	case linkv1.ReplyStatus_REPLY_STATUS_OK:
		return domain.WriteOK, nil
	case linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED:
		return domain.WriteFailed, nil
	case linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND:
		return "", public.ErrNotFound()
	case linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT:
		return "", process.ErrBootChanged
	default:
		return domain.WriteUnknown, nil
	}
}

// ReadOutput requests one output slice directly from the connected daemon.
func (c *serverConn) ReadOutput(ctx context.Context, req process.ReadOutputRequest) (domain.OutputChunk, error) {
	reply, err := c.call(ctx, &linkv1.Command{
		Kind:          linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT,
		TerminalId:    req.TerminalID.String(),
		StartSequence: c.assignment.StartSequence,
		Channel:       channelToProto(req.Channel),
		Offset:        req.Offset,
		Limit:         req.Limit,
	})
	if err != nil {
		return domain.OutputChunk{}, err
	}
	if reply.GetStatus() == linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND {
		return domain.OutputChunk{}, public.ErrOutputLost
	}
	if reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		return domain.OutputChunk{}, fmt.Errorf("workspace link: read reply %s", reply.GetStatus())
	}
	data := reply.GetOutput()
	if int64(len(data)) > int64(req.Limit) || req.Offset > math.MaxInt64-int64(len(data)) {
		return domain.OutputChunk{}, errors.New("workspace link: invalid output reply length")
	}
	return domain.OutputChunk{Data: data, NextOffset: req.Offset + int64(len(data))}, nil
}

// FileCall dispatches one filesystem operation over this connection.
func (c *serverConn) FileCall(ctx context.Context, _ shared.Machine, r files.Request) (files.Result, error) {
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
		Id:               uuid.NewV7().String(),
		Action:           action,
		Path:             r.Path,
		Directories:      r.Directories,
		Destination:      r.Destination,
		ExpectedRevision: r.Expected,
		Mode:             uint32(r.Mode),
		Data:             slices.Clone(r.Data),
		Limit:            r.Limit,
		Offset:           r.Offset,
		Cursor:           r.Cursor,
	}
	msg := &linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_FileRequest{FileRequest: req}}
	reply, err := exchange(ctx, c, msg, req.GetId(), c.filePending)
	if err != nil {
		if r.Mutates() && !errors.Is(err, linkhub.ErrNotSent) {
			return files.Result{}, errors.Join(public.ErrOutcomeUnknown, ctx.Err())
		}
		if ctx.Err() != nil {
			return files.Result{}, ctx.Err()
		}
		return files.Result{}, public.ErrWorkspaceOffline
	}
	return decodeFileReply(r, reply)
}

// UpdateViewer sends a PTY viewer update command over this connection.
func (c *serverConn) UpdateViewer(ctx context.Context, t domain.Terminal, in process.UpdateViewerInput) error {
	v := &linkv1.ViewerUpdate{
		ViewerId: in.PrincipalID.String() + ":" + in.ViewerID.String(),
		Session:  in.Session,
		Seq:      in.Seq,
		Detach:   in.Detach,
		Size:     linkSize(in.Size),
	}
	reply, err := c.viewerCall(ctx, t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_UPDATE_VIEWER, Viewer: v})
	if err != nil {
		return err
	}
	if reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK || reply.GetViewerDelta() != nil {
		return errViewerReply
	}
	return nil
}

// ReadViewer requests the next PTY viewer delta frame over this connection.
func (c *serverConn) ReadViewer(ctx context.Context, t domain.Terminal, after uint64) (domain.ViewerFrame, error) {
	reply, err := c.viewerCall(ctx, t, &linkv1.Command{Kind: linkv1.CommandKind_COMMAND_KIND_READ_VIEWER, AfterSeq: after})
	if err != nil {
		return domain.ViewerFrame{}, err
	}
	delta := reply.GetViewerDelta()
	if delta != nil && reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		return domain.ViewerFrame{}, errViewerReply
	}
	switch reply.GetStatus() {
	case linkv1.ReplyStatus_REPLY_STATUS_OK:
		if delta == nil {
			return domain.ViewerFrame{}, nil
		}
		frame, decodeErr := viewerRecord(delta, after)
		if after == 0 && frame.Size != t.PTY {
			return domain.ViewerFrame{}, errViewerReply
		}
		return frame, decodeErr
	case linkv1.ReplyStatus_REPLY_STATUS_FINAL:
		return domain.ViewerFrame{EOF: true}, nil
	case linkv1.ReplyStatus_REPLY_STATUS_SNAPSHOT_REQUIRED:
		return domain.ViewerFrame{SnapshotRequired: true}, nil
	case linkv1.ReplyStatus_REPLY_STATUS_INVALID_CURSOR:
		return domain.ViewerFrame{}, process.ErrInvalidCursor
	default:
		return domain.ViewerFrame{}, errViewerReply
	}
}

func (c *serverConn) viewerCall(ctx context.Context, t domain.Terminal, cmd *linkv1.Command) (*linkv1.CommandReply, error) {
	cmd.TerminalId, cmd.StartSequence = t.ID.String(), t.BootSequence
	reply, err := c.call(ctx, cmd)
	if err != nil {
		return nil, err
	}
	if reply.GetStatus() == linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND {
		return nil, public.ErrNotFound()
	}
	return reply, nil
}

func fileInfo(i *linkv1.FileEntry) public.FileInfo {
	return public.FileInfo{
		Name:    i.GetName(),
		Mode:    fs.FileMode(i.GetMode()),
		Size:    i.GetSize(),
		ModTime: time.Unix(0, i.GetModTimeUnixNanos()),
	}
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

func viewerRecord(delta *linkv1.ViewerDelta, after uint64) (domain.ViewerFrame, error) {
	if after == math.MaxUint64 || delta.GetSeq() != after+1 {
		return domain.ViewerFrame{}, errViewerReply
	}
	out, size := delta.GetOutput(), delta.GetSize()
	if size == nil {
		if after == 0 || len(out) == 0 || len(out) > 4096 {
			return domain.ViewerFrame{}, errViewerReply
		}
		return domain.ViewerFrame{Seq: delta.GetSeq(), Output: out}, nil
	}
	rows, cols := size.GetRows(), size.GetCols()
	if len(out) > 0 || rows < 1 || cols < 1 || rows > domain.MaxPTYDimension || cols > domain.MaxPTYDimension {
		return domain.ViewerFrame{}, errViewerReply
	}
	return domain.ViewerFrame{Seq: delta.GetSeq(), Size: domain.PTYSize{Rows: int32(rows), Cols: int32(cols)}}, nil
}

func linkSize(size domain.PTYSize) *linkv1.PtySize {
	if size.Rows < 1 || size.Cols < 1 || size.Rows > domain.MaxPTYDimension || size.Cols > domain.MaxPTYDimension {
		return nil
	}
	return &linkv1.PtySize{Rows: uint32(size.Rows), Cols: uint32(size.Cols)}
}
