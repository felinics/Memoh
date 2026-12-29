package link

import (
	"io/fs"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

func (call holderCall) validFile(p holderFile) bool {
	r := p.Request
	if !call.validFileEnvelope(r) {
		return false
	}
	if p.ContextRead {
		return p.ClientPatch == nil && !p.ToolRead && call.ActorType == "" && validContextRead(call.Access, r)
	}
	if p.ToolRead {
		return p.ClientPatch == nil && call.ActorType == "" && validToolRead(call.Access, r)
	}
	return p.ClientPatch == nil || call.ActorType == "" && validPatchDispatch(*p.ClientPatch, call.Access, r)
}

func (call holderCall) validFileEnvelope(r files.Request) bool {
	return call.Execution.IsZero() && call.ProcessBoot == 0 &&
		r.ClientPatch == nil && !r.ToolRead && r.ClientAccess == (shared.ForwardAccess{}) && !r.ContextRead &&
		r.AccessRevision == call.Access.Revision && r.Validate() == nil
}

// openPayload rejects unknown fields, including retired mutation options.
func decodeFileRequest(req *linkv1.FileSystemRequest, accessRevision int64) *files.Request {
	r := &files.Request{AccessRevision: accessRevision, Directories: req.GetDirectories()}
	switch op := req.GetOperation().(type) {
	case *linkv1.FileSystemRequest_Stat:
		r.Action, r.Path = files.Stat, op.Stat.GetPath()
	case *linkv1.FileSystemRequest_StatTarget:
		r.Action, r.Path = files.StatTarget, op.StatTarget.GetPath()
	case *linkv1.FileSystemRequest_Read:
		r.Action, r.Path, r.Offset, r.Limit = files.Read, op.Read.GetPath(), op.Read.GetOffset(), op.Read.GetLimit()
	case *linkv1.FileSystemRequest_List:
		r.Action, r.Path, r.Cursor, r.Limit = files.List, op.List.GetPath(), op.List.GetCursor(), op.List.GetLimit()
	case *linkv1.FileSystemRequest_Readlink:
		r.Action, r.Path = files.Readlink, op.Readlink.GetPath()
	case *linkv1.FileSystemRequest_Canonicalize:
		r.Action, r.Path = files.Canonicalize, op.Canonicalize.GetPath()
	default:
		return decodeFileMutation(req, r)
	}
	if !validFileRange(*r) {
		return nil
	}
	return r
}

func decodeFileMutation(req *linkv1.FileSystemRequest, r *files.Request) *files.Request {
	switch op := req.GetOperation().(type) {
	case *linkv1.FileSystemRequest_ApplyPatch:
		r.Action, r.Data = files.ApplyPatch, []byte(op.ApplyPatch.GetPatch())
	case *linkv1.FileSystemRequest_Write:
		r.Action, r.Path, r.Mode, r.Data = files.Write, op.Write.GetPath(), fs.FileMode(op.Write.GetMode()), op.Write.GetData()
	case *linkv1.FileSystemRequest_Create:
		r.Action, r.Path, r.Mode, r.Data = files.Create, op.Create.GetPath(), fs.FileMode(op.Create.GetMode()), op.Create.GetData()
	case *linkv1.FileSystemRequest_Mkdir:
		r.Action, r.Path, r.Mode = files.Mkdir, op.Mkdir.GetPath(), fs.FileMode(op.Mkdir.GetMode())
	case *linkv1.FileSystemRequest_Chmod:
		r.Action, r.Path, r.Mode = files.Chmod, op.Chmod.GetPath(), fs.FileMode(op.Chmod.GetMode())
	case *linkv1.FileSystemRequest_Rename:
		r.Action, r.Path, r.Destination = files.Rename, op.Rename.GetPath(), op.Rename.GetDestination()
	case *linkv1.FileSystemRequest_Move:
		r.Action, r.Path, r.Destination = files.Move, op.Move.GetPath(), op.Move.GetDestination()
	case *linkv1.FileSystemRequest_Copy:
		r.Action, r.Path, r.Destination = files.Copy, op.Copy.GetPath(), op.Copy.GetDestination()
	case *linkv1.FileSystemRequest_Remove:
		r.Action, r.Path = files.Remove, op.Remove.GetPath()
	case *linkv1.FileSystemRequest_RemoveAll:
		r.Action, r.Path = files.RemoveAll, op.RemoveAll.GetPath()
	default:
		return nil
	}
	return r
}

func encodeFileReply(id string, req *files.Request, result files.Result) *linkv1.FileSystemReply {
	reply := &linkv1.FileSystemReply{
		Id: id, Status: linkv1.FileStatus_FILE_STATUS_OK,
		Data: result.Data, Path: result.Path, NextCursor: result.NextCursor,
	}
	if req.Action == files.ApplyPatch {
		reply.Patch = encodePatchResult(*req, result)
		if reply.GetPatch() == nil {
			return nil
		}
		return reply
	}
	if result.Patch != nil || result.PatchError != nil {
		return nil
	}
	if req.Action == files.Read && req.Limit > 0 {
		reply.Revision = result.Revision
	}
	if req.Action == files.Stat || req.Action == files.StatTarget || req.Action == files.Read {
		reply.Info = encodeEntry(result.Info)
	}
	for _, entry := range result.Entries {
		reply.Entries = append(reply.Entries, encodeEntry(entry))
	}
	return reply
}

func encodeEntry(info public.FileInfo) *linkv1.FileEntry {
	return &linkv1.FileEntry{Name: info.Name, Size: info.Size, Mode: uint32(info.Mode), ModTimeUnixNanos: info.ModTime.UnixNano()}
}

func (call holderCall) fileReply(result *linkv1.FileSystemReply) (holderReply, error) {
	p, ok := call.Payload.(holderFile)
	if !ok || result.GetId() != call.ID.String() {
		return holderReply{}, process.ErrCommandUnreadable
	}
	if status := result.GetStatus(); status != linkv1.FileStatus_FILE_STATUS_OK && status != linkv1.FileStatus_FILE_STATUS_CONFLICT {
		return holderReply{}, process.ErrCommandUnreadable
	}
	file, err := decodeFileReply(p.Request, result)
	reply := holderReply{File: file}
	reply.setStatus(err)
	return reply, nil
}
