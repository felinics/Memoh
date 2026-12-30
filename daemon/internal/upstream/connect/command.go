package connect

import (
	"math"
	"slices"
	"time"
	"uuid"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/executionid"
)

// Do not ignore an unknown operation or option on a command with side effects.
func knownMessage(msg proto.Message) bool {
	m := msg.ProtoReflect()
	return m.IsValid() && len(m.GetUnknown()) == 0
}

func validExecutionID(id string) bool {
	_, err := executionid.Parse(id)
	return err == nil
}

// Leave Kind unset for an error reply without running a malformed command.
func (c *Conn) commandFromProto(msg *linkv1.Command) upstream.Command {
	cmd := upstream.Command{ID: msg.GetId(), ExecutionID: msg.GetExecutionId()}
	seq := msg.GetStartSequence()
	if cmd.ID == "" || !validExecutionID(cmd.ExecutionID) || seq == 0 || seq > math.MaxInt64 || !knownMessage(msg) {
		return cmd
	}
	cmd.StartSeq = int64(seq)
	return c.decodeOperation(msg, cmd)
}

func (c *Conn) decodeOperation(msg *linkv1.Command, cmd upstream.Command) upstream.Command {
	switch op := msg.GetOperation().(type) {
	case *linkv1.Command_Spawn:
		if op != nil && knownMessage(op.Spawn) {
			return c.spawnFromProto(cmd, op.Spawn.GetSpec())
		}
	case *linkv1.Command_Kill:
		if op != nil && knownMessage(op.Kill) {
			cmd.Kind = upstream.CommandKill
		}
	case *linkv1.Command_ReadOutput:
		if op != nil {
			return readFromProto(cmd, op.ReadOutput)
		}
	case *linkv1.Command_WriteStdin:
		if op != nil {
			return writeFromProto(cmd, op.WriteStdin)
		}
	}
	return cmd
}

func (c *Conn) spawnFromProto(cmd upstream.Command, spec *linkv1.SpawnSpec) upstream.Command {
	if !slices.Contains(c.capabilities, capabilityExec) || !knownMessage(spec) || spec.GetScript() == "" || spec.GetTimeoutNanos() < 0 {
		return cmd
	}
	if spec.GetTty() && !slices.Contains(c.capabilities, capabilityPTY) {
		return cmd
	}
	cred := spec.GetToolCredential()
	if len(cred) != 0 {
		if !slices.Contains(c.capabilities, capabilityCLI) ||
			!upstream.ValidToolCredential(cred) ||
			cmd.StartSeq != c.startSeq ||
			c.epoch == 0 {
			return cmd
		}
	}
	cmd.Kind = upstream.CommandSpawn
	cmd.Spawn = upstream.SpawnSpec{
		ToolCredential: slices.Clone(cred),
		Timeout:        time.Duration(spec.GetTimeoutNanos()),
		Script:         spec.GetScript(),
		TTY:            spec.GetTty(),
		Interpreter:    spec.GetInterpreter(),
		Env:            spec.GetEnv(),
		Dir:            spec.GetDir(),
		Directories:    spec.GetDirectories(),
	}
	return cmd
}

func readFromProto(cmd upstream.Command, read *linkv1.ReadOutputCommand) upstream.Command {
	if !knownMessage(read) || read.GetOffset() < 0 || read.GetLimit() < 0 {
		return cmd
	}
	cmd.Kind = upstream.CommandReadOutput
	cmd.Read.Offset, cmd.Read.Limit = read.GetOffset(), int(read.GetLimit())
	return cmd
}

func writeFromProto(cmd upstream.Command, write *linkv1.WriteStdinCommand) upstream.Command {
	id, err := uuid.Parse(write.GetWriteId())
	if err != nil || id == uuid.Nil() || !knownMessage(write) || (len(write.GetData()) == 0 && !write.GetCloseStdin()) {
		return cmd
	}
	cmd.Kind = upstream.CommandWriteStdin
	cmd.Write = upstream.WriteRequest{ID: id, Data: write.GetData(), CloseStdin: write.GetCloseStdin()}
	return cmd
}

func commandReply(kind upstream.CommandKind, r upstream.Reply) *linkv1.CommandReply {
	if r.CommandID == "" || r.FileError != nil {
		return nil
	}
	msg := &linkv1.CommandReply{CommandId: r.CommandID}
	if r.OutputRange != nil {
		if kind != upstream.CommandReadOutput || r.Status != upstream.ReplyOK || r.OutputRange.Offset < 0 {
			return nil
		}
		out := &linkv1.OutputRange{
			Data:   r.OutputRange.Data,
			Offset: r.OutputRange.Offset,
			Eof:    r.OutputRange.EOF,
		}
		for _, s := range r.OutputRange.Segments {
			out.Segments = append(out.Segments, &linkv1.OutputSegment{Stream: outputStream(s.Stream), Length: int32(s.Length)}) //nolint:gosec // G115: a segment never exceeds one bounded read.
		}
		msg.Result = &linkv1.CommandReply_Range{Range: out}
		return msg
	}
	status := replyStatus(kind, r.Status)
	if status == linkv1.ReplyStatus_REPLY_STATUS_UNSPECIFIED {
		return nil
	}
	msg.Result = &linkv1.CommandReply_Status{Status: status}
	return msg
}

func outputStream(s upstream.OutputStream) linkv1.OutputStream {
	switch s {
	case upstream.StreamStdout:
		return linkv1.OutputStream_OUTPUT_STREAM_STDOUT
	case upstream.StreamStderr:
		return linkv1.OutputStream_OUTPUT_STREAM_STDERR
	case upstream.StreamTerminal:
		return linkv1.OutputStream_OUTPUT_STREAM_TERMINAL
	default:
		return linkv1.OutputStream_OUTPUT_STREAM_UNSPECIFIED
	}
}

func replyStatus(kind upstream.CommandKind, status upstream.ReplyStatus) linkv1.ReplyStatus {
	only := func(wire linkv1.ReplyStatus, kinds ...upstream.CommandKind) linkv1.ReplyStatus {
		if slices.Contains(kinds, kind) {
			return wire
		}
		return linkv1.ReplyStatus_REPLY_STATUS_UNSPECIFIED
	}
	switch status {
	case upstream.ReplyOK:
		return only(linkv1.ReplyStatus_REPLY_STATUS_OK, upstream.CommandSpawn, upstream.CommandKill, upstream.CommandWriteStdin)
	case upstream.ReplyStaleBoot:
		return only(linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT, upstream.CommandSpawn, upstream.CommandWriteStdin)
	case upstream.ReplyFinal:
		return only(linkv1.ReplyStatus_REPLY_STATUS_FINAL, upstream.CommandSpawn)
	case upstream.ReplyStartFailed:
		return only(linkv1.ReplyStatus_REPLY_STATUS_START_FAILED, upstream.CommandSpawn)
	case upstream.ReplyNotFound:
		return only(linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND, upstream.CommandReadOutput, upstream.CommandWriteStdin)
	case upstream.ReplyNotApplied:
		return only(linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED, upstream.CommandWriteStdin)
	case upstream.ReplyUnknown:
		return only(linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME, upstream.CommandWriteStdin)
	case upstream.ReplyError:
		return linkv1.ReplyStatus_REPLY_STATUS_ERROR
	default:
		return linkv1.ReplyStatus_REPLY_STATUS_UNSPECIFIED
	}
}
