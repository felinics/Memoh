package link

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func validToolProofSize(proof []byte) bool {
	return len(proof) == 0 || len(proof) == sha256.Size
}

// Spawn writes one start command on the selected peer.
func (c *serverConn) Spawn(ctx context.Context, req process.SpawnRequest) error {
	if req.ClientStart == nil {
		return c.spawn(ctx, req, c.operation(ctx, req.AccessRevision))
	}
	if c.entry == nil || c.service.connections == nil {
		return process.ErrNotSent
	}
	return c.spawn(ctx, req, spawnCaller(req, c.entry.Route()))
}

func (c *serverConn) spawn(ctx context.Context, req process.SpawnRequest, op *operation) error {
	if !c.supportsMode(req.TTY) || req.Script == "" {
		return process.ErrNotSent
	}
	if req.ClientStart != nil {
		start := *req.ClientStart
		op.clientStart = &start
		req.Env = maps.Clone(req.Env)
	}
	spec := &linkv1.SpawnSpec{
		Script:       req.Script,
		Tty:          req.TTY,
		Interpreter:  req.Interpreter,
		Dir:          req.Dir,
		Directories:  slices.Clone(req.Directories),
		TimeoutNanos: req.TimeoutNanos,
	}
	req.ToolProof = slices.Clone(req.ToolProof)
	defer clear(req.ToolProof)
	if c.caps.SupportsCLI && len(req.ToolProof) == sha256.Size {
		cred := slices.Clone(req.ToolProof)
		spec.ToolCredential = cred
		defer clear(cred)
	}
	for _, key := range slices.Sorted(maps.Keys(req.Env)) {
		spec.Env = append(spec.Env, key+"="+req.Env[key])
	}
	cmd := &linkv1.Command{
		ExecutionId:   req.ExecutionID.String(),
		StartSequence: req.BootSequence,
		Operation:     &linkv1.Command_Spawn{Spawn: &linkv1.SpawnCommand{Spec: spec}},
	}
	req.Directories = spec.GetDirectories()
	op.execution, op.boot, op.spawn = req.ExecutionID, req.BootSequence, &req
	return spawnResult(c.callOperation(ctx, cmd, op))
}

// supportsMode never treats one execution mode as a replacement for the other.
func (c *serverConn) supportsMode(tty bool) bool {
	return c.caps.SupportsExec && (!tty || c.caps.SupportsPTY)
}

func (op *operation) validSpawn(cmd *linkv1.Command) bool {
	body, ok := cmd.GetOperation().(*linkv1.Command_Spawn)
	return ok && body != nil && body.Spawn != nil && op.validSpawnSpec(body.Spawn.GetSpec()) && len(body.Spawn.ProtoReflect().GetUnknown()) == 0
}

func (op *operation) validSpawnSpec(spec *linkv1.SpawnSpec) bool {
	if spec == nil || len(spec.ProtoReflect().GetUnknown()) != 0 || spec.GetScript() == "" {
		return false
	}
	cred := spec.GetToolCredential()
	return len(cred) == 0 || (op != nil && op.spawn != nil && validToolProofSize(cred) && subtle.ConstantTimeCompare(cred, op.spawn.ToolProof) == 1)
}

func spawnResult(reply *linkv1.CommandReply, err error) error {
	if errors.Is(err, connections.ErrNotSent) {
		return process.ErrNotSent
	}
	if err != nil {
		return public.ErrOutcomeUnknown
	}
	switch reply.GetStatus() {
	case linkv1.ReplyStatus_REPLY_STATUS_START_FAILED:
		return public.ErrStartFailed
	case linkv1.ReplyStatus_REPLY_STATUS_OK:
		return nil
	case linkv1.ReplyStatus_REPLY_STATUS_FINAL:
		return public.ErrOutcomeUnknown
	case linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT:
		return process.ErrBootChanged
	default:
		return public.ErrOutcomeUnknown
	}
}

// Kill delivers a single stop command without retrying or closing on failure.
func (c *serverConn) Kill(ctx context.Context, id domain.ExecutionID, bootSequence uint64) error {
	reply, err := c.call(ctx, &linkv1.Command{
		ExecutionId:   id.String(),
		StartSequence: bootSequence,
		Operation:     &linkv1.Command_Kill{Kill: &linkv1.KillCommand{}},
	})
	if err != nil {
		return err
	}
	if reply.GetStatus() != linkv1.ReplyStatus_REPLY_STATUS_OK {
		return errors.New("workspace link: kill reply " + reply.GetStatus().String())
	}
	return nil
}

// ReadOutput requests one byte slice from the active boot's ring buffer.
func (c *serverConn) ReadOutput(ctx context.Context, req process.ReadOutputRequest) (domain.OutputChunk, error) {
	if c.entry.CredentialID.IsZero() || c.entry.CredentialID != req.CredentialID || c.entry.Assignment.StartSequence != req.BootSequence {
		return domain.OutputChunk{}, process.ErrBootChanged
	}
	reply, err := c.call(ctx, &linkv1.Command{
		ExecutionId:   req.ExecutionID.String(),
		StartSequence: req.BootSequence,
		Operation: &linkv1.Command_ReadOutput{ReadOutput: &linkv1.ReadOutputCommand{
			Offset: req.Offset,
			Limit:  req.Limit,
		}},
	})
	if err != nil {
		return domain.OutputChunk{}, err
	}
	rng, ok := reply.GetResult().(*linkv1.CommandReply_Range)
	if !ok {
		if reply.GetStatus() == linkv1.ReplyStatus_REPLY_STATUS_NOT_FOUND {
			return domain.OutputChunk{}, public.ErrOutputLost
		}
		return domain.OutputChunk{}, fmt.Errorf("workspace link: read reply %s", reply.GetStatus())
	}
	data := rng.Range.GetData()
	offset := rng.Range.GetOffset()
	if offset < req.Offset || int64(len(data)) > int64(req.Limit) || offset > math.MaxInt64-int64(len(data)) {
		return domain.OutputChunk{}, errors.New("workspace link: invalid output range reply")
	}
	segments := decodeSegments(rng.Range.GetSegments())
	if !public.ValidSegments(segments, len(data)) {
		return domain.OutputChunk{}, errors.New("workspace link: invalid output segments")
	}
	return domain.OutputChunk{
		Data:       data,
		Segments:   segments,
		Offset:     offset,
		NextOffset: offset + int64(len(data)),
		EOF:        rng.Range.GetEof(),
	}, nil
}

func decodeSegments(wire []*linkv1.OutputSegment) []public.OutputSegment {
	if len(wire) == 0 {
		return nil
	}
	segments := make([]public.OutputSegment, len(wire))
	for i, s := range wire {
		segments[i] = public.OutputSegment{Stream: public.OutputStream(s.GetStream()), Length: int(s.GetLength())}
	}
	return segments
}

func encodeSegments(segments []public.OutputSegment) []*linkv1.OutputSegment {
	wire := make([]*linkv1.OutputSegment, len(segments))
	for i, s := range segments {
		wire[i] = &linkv1.OutputSegment{Stream: linkv1.OutputStream(s.Stream), Length: int32(s.Length)} //nolint:gosec // G115: a segment never exceeds the int32 read limit.
	}
	return wire
}

// WriteStdin writes input once on this connection without retrying.
func (c *serverConn) WriteStdin(ctx context.Context, req process.WriteRequest) (domain.WriteOutcome, error) {
	if req.HasClientAccess() {
		access, ok := req.ClientAccess()
		if _, login := authctx.FromContext(ctx); !ok || login || ctx.Err() != nil || c.entry == nil ||
			access.Tenant != c.entry.TenantID || req.WorkspaceID != c.entry.WorkspaceID {
			return "", shared.Forbidden()
		}
		return c.writeStdin(ctx, req, &operation{access: access, actorType: string(authctx.PlaneCustomer), route: c.entry.Route()})
	}
	return c.writeStdin(ctx, req, c.operation(ctx, req.AccessRevision))
}

func (c *serverConn) writeStdin(ctx context.Context, req process.WriteRequest, op *operation) (domain.WriteOutcome, error) {
	if c.entry.Assignment.StartSequence != req.BootSequence || c.entry.CredentialID != req.CredentialID {
		return "", process.ErrBootChanged
	}
	cmd := &linkv1.Command{
		ExecutionId:   req.ExecutionID.String(),
		StartSequence: req.BootSequence,
		Operation: &linkv1.Command_WriteStdin{WriteStdin: &linkv1.WriteStdinCommand{
			WriteId:    req.WriteID.String(),
			Data:       slices.Clone(req.Data),
			CloseStdin: req.CloseStdin,
		}},
	}
	op.execution, op.boot, op.write = req.ExecutionID, req.BootSequence, &req
	reply, err := c.callOperation(ctx, cmd, op)
	if errors.Is(err, connections.ErrNotSent) {
		return writeNotSent(err)
	}
	status := linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME
	if err == nil {
		status = reply.GetStatus()
	}
	switch status {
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

func writeNotSent(err error) (domain.WriteOutcome, error) {
	if errors.Is(err, process.ErrBootChanged) {
		return "", err
	}
	if ae, ok := errors.AsType[*apperr.Error](err); ok {
		if ae.Code == public.CodeCredentialRevoked {
			return "", public.ErrAccessRevoked
		}
		return "", err
	}
	return "", errors.Join(process.ErrNotConnected, err)
}
