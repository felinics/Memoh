package link

import (
	"fmt"
	"math"
	"strings"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func (holderProbe) replyScope() string            { return "probe" }
func (holderRefreshExecutors) replyScope() string { return "refresh_executors" }
func (holderKill) replyScope() string             { return "kill" }
func (holderInput) replyScope() string            { return "input" }
func (holderOutput) replyScope() string           { return "read_output" }
func (p holderFile) replyScope() string           { return "file:" + string(p.Request.Action) }

func (call holderCall) replyBinding(binding string) string {
	a := call.Access
	return fmt.Sprintf("%s:%s:%d:%s:%s:%s:%t:%t:%d:%s:%d:%s", binding, call.ID, call.Expires, a.Tenant,
		a.Principal, a.Scope.MemberID, a.Scope.Session, a.Scope.TenantKey, a.Revision, call.Execution, call.ProcessBoot, call.Payload.replyScope())
}

func sealReply(keys *crypto.Keyring, call holderCall, reply holderReply, binding string) (*forwardingv1.Sealed, error) {
	if call.Payload == nil || reply.Status != "ok" && (reply.File.Patch != nil || reply.File.PatchError != nil) {
		return nil, process.ErrCommandUnreadable
	}
	var body *forwardingv1.Reply
	switch reply.Status {
	case "ok":
		var err error
		body, err = call.successReply(reply)
		if err != nil {
			return nil, err
		}
	case statusConflict:
		if _, ok := call.Payload.(holderFile); !ok {
			return nil, process.ErrCommandUnreadable
		}
		body = &forwardingv1.Reply{Result: &forwardingv1.Reply_File{File: &linkv1.FileSystemReply{
			Id: call.ID.String(), Status: linkv1.FileStatus_FILE_STATUS_CONFLICT,
		}}}
	default:
		if reply.Status != statusNotFound && holderErrors[reply.Status] == nil {
			return nil, process.ErrCommandUnreadable
		}
		body = &forwardingv1.Reply{Result: &forwardingv1.Reply_Failure{Failure: reply.Status}}
	}
	return sealPayload(keys, body, call.replyBinding(binding))
}

func (call holderCall) successReply(reply holderReply) (*forwardingv1.Reply, error) {
	var body forwardingv1.Reply
	switch p := call.Payload.(type) {
	case holderProbe, holderRefreshExecutors:
		e := reply.Environment
		if e.Availability != public.Online {
			return nil, process.ErrCommandUnreadable
		}
		body.Cli = reply.CLI
		body.Acp = reply.ACP
		body.Result = &forwardingv1.Reply_Environment{Environment: &workspacev1.Environment{
			Availability: workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE,
			Os:           e.OS, Arch: e.Arch, Files: e.Files, Process: e.Process, Pty: e.PTY,
			ProcessInspection: e.ProcessInspection, OutputHistory: e.OutputHistory,
			Interpreters: e.InterpreterList(),
		}}
	case holderFile:
		result := encodeFileReply(call.ID.String(), &p.Request, reply.File)
		if result == nil {
			return nil, process.ErrCommandUnreadable
		}
		body.Result = &forwardingv1.Reply_File{File: result}
	default:
		cmd, err := call.commandReply(reply)
		if err != nil {
			return nil, err
		}
		body.Result = &forwardingv1.Reply_Command{Command: cmd}
	}
	return &body, nil
}

func (call holderCall) commandReply(reply holderReply) (*linkv1.CommandReply, error) {
	cmd := &linkv1.CommandReply{CommandId: call.ID.String()}
	status := linkv1.ReplyStatus_REPLY_STATUS_OK
	switch p := call.Payload.(type) {
	case holderInput:
		switch reply.Outcome {
		case domain.WriteOK:
		case domain.WriteFailed:
			status = linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED
		case domain.WriteUnknown:
			status = linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME
		default:
			return nil, process.ErrCommandUnreadable
		}
	case holderOutput:
		out := reply.Output
		if !p.validRange(out.Offset, out.Data) || out.NextOffset != out.Offset+int64(len(out.Data)) || !public.ValidSegments(out.Segments, len(out.Data)) {
			return nil, process.ErrCommandUnreadable
		}
		cmd.Result = &linkv1.CommandReply_Range{Range: &linkv1.OutputRange{
			Data: out.Data, Offset: out.Offset, Eof: out.EOF, Segments: encodeSegments(out.Segments),
		}}
		return cmd, nil
	case holderKill:
	default:
		return nil, process.ErrCommandUnreadable
	}
	cmd.Result = &linkv1.CommandReply_Status{Status: status}
	return cmd, nil
}

func openReply(keys *crypto.Keyring, call holderCall, sealed *forwardingv1.Sealed, binding string) (holderReply, error) {
	if call.Payload == nil {
		return holderReply{}, process.ErrCommandUnreadable
	}
	var body forwardingv1.Reply
	if err := openPayload(keys, sealed, call.replyBinding(binding), &body); err != nil {
		return holderReply{}, err
	}
	return call.decodeReply(&body)
}

func (call holderCall) decodeReply(body *forwardingv1.Reply) (holderReply, error) {
	if (body.GetCli() || body.GetAcp()) && body.GetEnvironment() == nil {
		return holderReply{}, process.ErrCommandUnreadable
	}
	reply := holderReply{Status: "ok", CLI: body.GetCli(), ACP: body.GetAcp()}
	switch result := body.GetResult().(type) {
	case *forwardingv1.Reply_Failure:
		if result.Failure != statusNotFound && holderErrors[result.Failure] == nil {
			return holderReply{}, process.ErrCommandUnreadable
		}
		reply.Status = result.Failure
	case *forwardingv1.Reply_Environment:
		env, ok := call.decodeEnvironmentReply(result.Environment)
		if !ok {
			return holderReply{}, process.ErrCommandUnreadable
		}
		reply.Environment = env
	case *forwardingv1.Reply_File:
		return call.fileReply(result.File)
	case *forwardingv1.Reply_Command:
		if result.Command.GetCommandId() != call.ID.String() || !reply.decodeCommand(call, result.Command) {
			return holderReply{}, process.ErrCommandUnreadable
		}
	default:
		return holderReply{}, process.ErrCommandUnreadable
	}
	return reply, nil
}

func (call holderCall) decodeEnvironmentReply(e *workspacev1.Environment) (public.EnvironmentInfo, bool) {
	_, isProbe := call.Payload.(holderProbe)
	_, isRefresh := call.Payload.(holderRefreshExecutors)
	if (!isProbe && !isRefresh) || e.GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE {
		return public.EnvironmentInfo{}, false
	}
	return public.EnvironmentInfo{
		Availability: public.Online, OS: e.GetOs(), Arch: e.GetArch(), Files: e.GetFiles(), Process: e.GetProcess(), PTY: e.GetPty(),
		ProcessInspection: e.GetProcessInspection(), OutputHistory: e.GetOutputHistory(),
		Interpreters: strings.Join(sanitizeInterpreters(e.GetInterpreters()), ","),
	}, true
}

func (reply *holderReply) decodeCommand(call holderCall, cmd *linkv1.CommandReply) bool {
	switch p := call.Payload.(type) {
	case holderKill:
		return cmd.GetStatus() == linkv1.ReplyStatus_REPLY_STATUS_OK
	case holderInput:
		switch cmd.GetStatus() {
		case linkv1.ReplyStatus_REPLY_STATUS_OK:
			reply.Outcome = domain.WriteOK
		case linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED:
			reply.Outcome = domain.WriteFailed
		case linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME:
			reply.Outcome = domain.WriteUnknown
		default:
			return false
		}
	case holderOutput:
		rng, ok := cmd.GetResult().(*linkv1.CommandReply_Range)
		if !ok || rng.Range == nil || !p.validRange(rng.Range.GetOffset(), rng.Range.GetData()) {
			return false
		}
		data := rng.Range.GetData()
		offset := rng.Range.GetOffset()
		segments := decodeSegments(rng.Range.GetSegments())
		if !public.ValidSegments(segments, len(data)) {
			return false
		}
		reply.Output = domain.OutputChunk{
			Data: data, Segments: segments, Offset: offset, NextOffset: offset + int64(len(data)), EOF: rng.Range.GetEof(),
		}
	default:
		return false
	}
	return true
}

func (p holderOutput) validRange(actualOffset int64, data []byte) bool {
	return p.Offset >= 0 && p.Limit > 0 && actualOffset >= p.Offset &&
		int64(len(data)) <= int64(p.Limit) && actualOffset <= math.MaxInt64-int64(len(data))
}
