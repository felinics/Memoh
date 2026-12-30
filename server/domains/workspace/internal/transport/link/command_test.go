package link

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"uuid"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type writeForwarder struct {
	daemon.Forwarder
	target shared.Route
	writes []uuid.UUID
}

func (f *writeForwarder) Lookup(context.Context, uuid.UUID, public.WorkspaceID) (shared.Route, bool, error) {
	return f.target, true, nil
}

func (f *writeForwarder) HasPeer(id uuid.UUID) bool { return id == f.target.Holder }

func (f *writeForwarder) WriteStdin(_ context.Context, target shared.Route, req process.WriteRequest) (domain.WriteOutcome, error) {
	f.writes = append(f.writes, req.WriteID)
	if target != f.target {
		return "", process.ErrNotConnected
	}
	return domain.WriteOK, nil
}

func TestLostLocalReplyDoesNotForwardTheWrite(t *testing.T) {
	t.Parallel()
	withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
		t.Helper()
		remote := &writeForwarder{target: c.entry.Route()}
		remote.target.Holder = uuid.NewV7()
		remote.target.Epoch++
		d := daemon.NewClient(c.service.registry).WithForwarder(remote, remote)
		req := process.WriteRequest{
			TenantID: c.entry.TenantID, WorkspaceID: c.entry.WorkspaceID, CredentialID: c.entry.CredentialID,
			ExecutionID: domain.NewExecutionID(), BootSequence: c.entry.Assignment.StartSequence, WriteID: uuid.NewV7(), Data: []byte("x"),
		}
		var outcome domain.WriteOutcome
		cmd, err := answerCommand(t, c, commands, nil, func() error {
			var writeErr error
			outcome, writeErr = d.WriteStdin(t.Context(), req)
			return writeErr
		})
		if err != nil || outcome != domain.WriteUnknown || cmd.GetWriteStdin().GetWriteId() != req.WriteID.String() || len(remote.writes) != 0 {
			t.Fatalf("lost local reply: outcome=%q, err=%v, forwards=%d", outcome, err, len(remote.writes))
		}
		req.WriteID, req.Data = uuid.NewV7(), []byte("y")
		outcome, err = d.WriteStdin(t.Context(), req)
		if err != nil || outcome != domain.WriteOK || !slices.Equal(remote.writes, []uuid.UUID{req.WriteID}) || len(commands) != 0 {
			t.Fatalf("new write: outcome=%q, err=%v, forwards=%v", outcome, err, remote.writes)
		}
	})
}

func TestLinkV8CapabilityNegotiation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		terminals bool
		offer     []string
		want      []string
	}{
		{true, nil, nil},
		{true, []string{"PTY", "files_v3 ", "other"}, nil},
		{true, []string{"files_v2", "pty", "cli_v2"}, []string{"pty"}},
		{true, []string{"files_v3", "pty", "cli_v3"}, []string{"pty", "files_v3", "cli_v3"}},
		{true, []string{"files_v3", "exec_v1", "pty", "cli_v3"}, []string{"pty", "exec_v1", "files_v3", "cli_v3"}},
		{false, []string{"files_v3", "exec_v1", "pty", "cli_v3"}, []string{"files_v3"}},
	} {
		s := &Service{TerminalsEnabled: tc.terminals}
		version, got, err := s.negotiateProtocol(uint32(protocolVersion), protocolVersion, tc.offer)
		if err != nil || version != protocolVersion || !slices.Equal(got, tc.want) {
			t.Errorf("terminals=%t offered %q: got %v, %q, %v; want %v and %q", tc.terminals, tc.offer, version, got, err, protocolVersion, tc.want)
		}
	}
	s := &Service{TerminalsEnabled: true}
	if _, _, err := s.negotiateProtocol(uint32(protocolVersion)+1, protocolVersion+1, nil); err == nil {
		t.Fatal("accepted incompatible higher protocol")
	}
	if _, _, err := s.negotiateProtocol(1, protocolVersion-1, nil); err == nil {
		t.Fatal("accepted retired lower protocol")
	}
}

func TestMissingOperationsAndUnnegotiatedModesNeverReachTheWire(t *testing.T) {
	t.Parallel()
	withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
		t.Helper()
		for _, cmd := range []*linkv1.Command{
			{},
			{Operation: &linkv1.Command_Kill{}},
			{Operation: &linkv1.Command_Spawn{Spawn: &linkv1.SpawnCommand{}}},
		} {
			if _, err := c.call(t.Context(), cmd); !errors.Is(err, connections.ErrNotSent) {
				t.Fatalf("incomplete operation reached transport: %v", err)
			}
		}
		c.caps.SupportsPTY = false
		if err := c.Spawn(t.Context(), process.SpawnRequest{Script: "echo hi", TTY: true}); !errors.Is(err, process.ErrNotSent) || len(commands) != 0 {
			t.Fatal("PTY spawn without negotiated capability reached transport")
		}
		c.caps.SupportsExec, c.caps.SupportsPTY = false, true
		for _, tty := range []bool{false, true} {
			if err := c.Spawn(t.Context(), process.SpawnRequest{Script: "echo hi", TTY: tty}); !errors.Is(err, process.ErrNotSent) || len(commands) != 0 {
				t.Fatalf("spawn without negotiated modes reached transport with tty=%t", tty)
			}
		}
		c.caps.SupportsExec = true
		if err := c.Spawn(t.Context(), process.SpawnRequest{}); !errors.Is(err, process.ErrNotSent) || len(commands) != 0 {
			t.Fatal("empty script reached transport")
		}
	})
}

func TestOnlyExplicitSpawnOKConfirmsStartup(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		cli    bool
		status linkv1.ReplyStatus
		want   error
	}{
		"ok":             {true, linkv1.ReplyStatus_REPLY_STATUS_OK, nil},
		"ok without cli": {false, linkv1.ReplyStatus_REPLY_STATUS_OK, nil},
		"tombstone":      {true, linkv1.ReplyStatus_REPLY_STATUS_FINAL, public.ErrOutcomeUnknown},
		"start failure":  {true, linkv1.ReplyStatus_REPLY_STATUS_START_FAILED, public.ErrStartFailed},
		"old run":        {true, linkv1.ReplyStatus_REPLY_STATUS_STALE_BOOT, process.ErrBootChanged},
	} {
		t.Run(name, func(t *testing.T) {
			withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
				t.Helper()
				c.caps.SupportsCLI = tc.cli
				cred := make([]byte, sha256.Size)
				cred[0] = 7
				req := process.SpawnRequest{
					ExecutionID: domain.NewExecutionID(), BootSequence: 7,
					Script: "echo hi", TTY: tc.cli, Dir: "src", Directories: []string{"a", "b"},
					Env: map[string]string{"Z": "1", "A": ""}, TimeoutNanos: 123, ToolProof: cred,
				}
				cmd, err := answerCommand(t, c, commands, statusReply(tc.status), func() error { return c.Spawn(t.Context(), req) })
				if !errors.Is(err, tc.want) || c.Closed() || cmd.GetExecutionId() != req.ExecutionID.String() || cmd.GetStartSequence() != 7 {
					t.Fatalf("spawn: %v, want %v on the original connection", err, tc.want)
				}
				spec := cmd.GetSpawn().GetSpec()
				var wantCred []byte
				if tc.cli {
					wantCred = make([]byte, sha256.Size)
					wantCred[0] = 7
				}
				if !proto.Equal(spec, &linkv1.SpawnSpec{Script: "echo hi", Tty: tc.cli, Dir: req.Dir, Directories: req.Directories, Env: []string{"A=", "Z=1"}, TimeoutNanos: 123, ToolCredential: wantCred}) {
					t.Fatalf("spawn specification changed: %v", spec)
				}
			})
		})
	}
}

func TestSpawnReplyAfterExitKeepsOnlyTheAuthorizedAttempt(t *testing.T) {
	t.Parallel()
	access := clientExecutionAccess(uuid.NewV7(), 4)
	proof := make([]byte, sha256.Size)
	proof[0] = 1
	start := domain.Execution{
		TenantID: access.Tenant, ID: domain.NewExecutionID(), WorkspaceID: public.NewWorkspaceID(),
		CredentialID: domain.NewCredentialID(), BootSequence: 2, SpawnMayHaveBeenSent: true,
		Initiator: access.Principal, InitiatorType: string(authctx.PlaneCustomer),
		ToolOrigin: domain.ToolOrigin{
			MemberID: access.Principal, Revision: access.Revision, Kind: string(authctx.CredentialSession),
			CredentialID: iampub.NewSessionID().String(), ProofHash: sha256.Sum256(proof),
		},
	}
	req := process.SpawnRequest{
		TenantID: start.TenantID, WorkspaceID: start.WorkspaceID, ExecutionID: start.ID,
		CredentialID: start.CredentialID, BootSequence: start.BootSequence,
		Script: "true", Initiator: start.Initiator, InitiatorType: start.InitiatorType,
		Scope: access.Scope, AccessRevision: access.Revision, ToolProof: proof,
	}
	op := spawnCaller(req, shared.Route{Credential: start.CredentialID, Start: start.BootSequence, Epoch: 3})
	op.spawn, op.execution, op.boot = &req, start.ID, start.BootSequence
	if !op.permits(start, true) {
		t.Fatal("valid original send was rejected")
	}
	finished := start
	finished.Result = &domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32)}
	finished.ToolRevoked = true
	clear(finished.ToolOrigin.ProofHash[:])
	if !op.permits(finished, false) {
		t.Fatal("exit before the spawn reply invalidated the confirmed launch")
	}
	if op.permits(finished, true) {
		t.Fatal("erased proof authorized another send")
	}
	other := finished
	other.ToolOrigin.CredentialID = iampub.NewSessionID().String()
	if op.permits(other, false) {
		t.Fatal("another login inherited the receipt")
	}
	other = finished
	other.BootSequence++
	if op.permits(other, false) {
		t.Fatal("another boot inherited the receipt")
	}
}

func TestWriteRequiresAConclusiveMatchingReply(t *testing.T) {
	t.Parallel()
	ambiguous := statusReply(linkv1.ReplyStatus_REPLY_STATUS_OK)
	ambiguous.ProtoReflect().SetUnknown([]byte{0x5a, 0})
	for name, tc := range map[string]struct {
		reply *linkv1.CommandReply
		want  domain.WriteOutcome
	}{
		"applied":        {statusReply(linkv1.ReplyStatus_REPLY_STATUS_OK), domain.WriteOK},
		"refused":        {statusReply(linkv1.ReplyStatus_REPLY_STATUS_NOT_APPLIED), domain.WriteFailed},
		"uncertain":      {statusReply(linkv1.ReplyStatus_REPLY_STATUS_UNKNOWN_OUTCOME), domain.WriteUnknown},
		"lost":           {nil, domain.WriteUnknown},
		"missing":        {&linkv1.CommandReply{}, domain.WriteUnknown},
		"unspecified":    {statusReply(0), domain.WriteUnknown},
		"unknown status": {statusReply(99), domain.WriteUnknown},
		"unknown arm":    {ambiguous, domain.WriteUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
				t.Helper()
				req := process.WriteRequest{CredentialID: c.entry.CredentialID, ExecutionID: domain.NewExecutionID(), BootSequence: 7, WriteID: uuid.NewV7(), Data: []byte("x")}
				var got domain.WriteOutcome
				cmd, err := answerCommand(t, c, commands, tc.reply, func() error {
					var writeErr error
					got, writeErr = c.WriteStdin(t.Context(), req)
					return writeErr
				})
				write := cmd.GetWriteStdin()
				if write.GetWriteId() != req.WriteID.String() || string(write.GetData()) != "x" {
					t.Fatal("write lost its identity or data")
				}
				if err != nil || got != tc.want {
					t.Fatalf("write: %q, %v; want %q", got, err, tc.want)
				}
			})
		})
	}
}

func TestCanceledWriteAfterDispatchIsUnknownAndNotReplayed(t *testing.T) {
	t.Parallel()
	withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
		t.Helper()
		req := process.WriteRequest{
			CredentialID: c.entry.CredentialID, ExecutionID: domain.NewExecutionID(), BootSequence: 7,
			WriteID: uuid.NewV7(), Data: []byte("x"),
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var got domain.WriteOutcome
		var err error
		go func() { got, err = c.WriteStdin(ctx, req) }()
		synctest.Wait()
		if len(commands) != 1 {
			t.Fatalf("expected one write before cancellation, got %d", len(commands))
		}
		if (<-commands).GetWriteStdin().GetWriteId() != req.WriteID.String() {
			t.Fatal("write lost its identity")
		}
		cancel()
		synctest.Wait()
		if got != domain.WriteUnknown || err != nil || len(commands) != 0 || c.Closed() {
			t.Fatalf("canceled write: %q, %v, replays=%d, closed=%t", got, err, len(commands), c.Closed())
		}
	})
}

func TestWriteStdinPreservesAppErrorsWhenNotSent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		authErr  error
		wantErr  error
		wantCode string
		wantOff  bool
	}{
		{"forbidden", shared.Forbidden(), connections.ErrNotSent, authctx.CodeForbidden, false},
		{"workspace disabled", apperr.New(apperr.KindPrecondition, public.CodeWorkspaceDisabled, "workspace disabled"), connections.ErrNotSent, public.CodeWorkspaceDisabled, false},
		{"credential revoked", public.ErrCredentialRevoked(), public.ErrAccessRevoked, "", false},
		{"connection closed", connections.ErrConnectionClosed, connections.ErrNotSent, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
				t.Helper()
				c.authorize = func(context.Context, *operation, bool) error { return tc.authErr }
				req := process.WriteRequest{
					CredentialID: c.entry.CredentialID, ExecutionID: domain.NewExecutionID(),
					BootSequence: c.entry.Assignment.StartSequence, WriteID: uuid.NewV7(), Data: []byte("x"),
				}
				_, err := c.WriteStdin(t.Context(), req)
				if !errors.Is(err, tc.wantErr) || len(commands) != 0 {
					t.Fatalf("writeStdin = %v, commands = %d; want %v and 0 commands", err, len(commands), tc.wantErr)
				}
				if tc.wantCode != "" {
					_ = apperrtest.RequireCode(t, err, tc.wantCode)
				} else if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Code == public.CodeCredentialRevoked {
					t.Fatalf("writeStdin leaked %s: %v", public.CodeCredentialRevoked, err)
				}
				if errors.Is(err, process.ErrNotConnected) != tc.wantOff {
					t.Fatalf("errors.Is(err, ErrNotConnected) = %t, want %t (err=%v)", errors.Is(err, process.ErrNotConnected), tc.wantOff, err)
				}
			})
		})
	}
}

func TestReadOutputRangeAndExplicitGap(t *testing.T) {
	t.Parallel()
	withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
		t.Helper()
		req := process.ReadOutputRequest{CredentialID: c.entry.CredentialID, ExecutionID: domain.NewExecutionID(), BootSequence: 7, Offset: 10, Limit: 20}
		reply := &linkv1.CommandReply{Result: &linkv1.CommandReply_Range{Range: &linkv1.OutputRange{Offset: 15, Data: []byte("tail"), Eof: true, Segments: []*linkv1.OutputSegment{
			{Stream: linkv1.OutputStream_OUTPUT_STREAM_STDERR, Length: 1}, {Stream: linkv1.OutputStream_OUTPUT_STREAM_STDOUT, Length: 3},
		}}}}
		var got domain.OutputChunk
		cmd, err := answerCommand(t, c, commands, reply, func() error {
			var readErr error
			got, readErr = c.ReadOutput(t.Context(), req)
			return readErr
		})
		if err != nil || cmd.GetReadOutput().GetOffset() != 10 || cmd.GetReadOutput().GetLimit() != 20 {
			t.Fatalf("read output = (%+v, %v)", got, err)
		}
		if got.Offset != 15 || string(got.Data) != "tail" || got.NextOffset != 19 || !got.EOF ||
			!slices.Equal(got.Segments, []public.OutputSegment{{Stream: public.StreamStderr, Length: 1}, {Stream: public.StreamStdout, Length: 3}}) {
			t.Fatalf("unexpected range chunk: %+v", got)
		}
		// Reject mismatched boot sequence without touching the wire.
		req.BootSequence = 6
		if _, err = c.ReadOutput(t.Context(), req); !errors.Is(err, process.ErrBootChanged) || len(commands) != 0 {
			t.Fatalf("stale boot read = %v, commands=%d", err, len(commands))
		}
	})
}

func TestReadOutputRequiresCompleteSegments(t *testing.T) {
	t.Parallel()
	withCommandPeer(t, func(t *testing.T, c *serverConn, commands <-chan *linkv1.Command) {
		t.Helper()
		req := process.ReadOutputRequest{CredentialID: c.entry.CredentialID, ExecutionID: domain.NewExecutionID(), BootSequence: 7, Limit: 20}
		read := func(segments ...*linkv1.OutputSegment) (domain.OutputChunk, error) {
			var got domain.OutputChunk
			reply := &linkv1.CommandReply{Result: &linkv1.CommandReply_Range{Range: &linkv1.OutputRange{Data: []byte("tail"), Segments: segments}}}
			_, err := answerCommand(t, c, commands, reply, func() error {
				var readErr error
				got, readErr = c.ReadOutput(t.Context(), req)
				return readErr
			})
			return got, err
		}
		stdout, terminal := linkv1.OutputStream_OUTPUT_STREAM_STDOUT, linkv1.OutputStream_OUTPUT_STREAM_TERMINAL
		for name, segments := range map[string][]*linkv1.OutputSegment{
			"missing":  nil,
			"short":    {{Stream: stdout, Length: 3}},
			"long":     {{Stream: stdout, Length: 5}},
			"negative": {{Stream: stdout, Length: 5}, {Stream: stdout, Length: -1}},
			"unknown":  {{Stream: 9, Length: 4}},
			"mixed":    {{Stream: stdout, Length: 2}, {Stream: terminal, Length: 2}},
		} {
			if got, err := read(segments...); err == nil {
				t.Errorf("%s segments were accepted: %+v", name, got)
			}
		}
		got, err := read(&linkv1.OutputSegment{Stream: terminal, Length: 4})
		if err != nil || !slices.Equal(got.Segments, []public.OutputSegment{{Stream: public.StreamTerminal, Length: 4}}) {
			t.Fatalf("terminal output = %+v, %v", got, err)
		}
	})
}

func statusReply(status linkv1.ReplyStatus) *linkv1.CommandReply {
	return &linkv1.CommandReply{Result: &linkv1.CommandReply_Status{Status: status}}
}

func answerCommand(t *testing.T, c *serverConn, commands <-chan *linkv1.Command, reply *linkv1.CommandReply, call func() error) (*linkv1.Command, error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		t.Fatalf("command returned before dispatch: %v", err)
		return nil, err
	case cmd := <-commands:
		if cmd.GetId() == "" {
			t.Fatal("missing command ID")
		}
		if reply == nil {
			c.Close(connections.CloseUnspecified)
		} else {
			reply.CommandId = cmd.GetId()
			data, err := proto.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			var decoded linkv1.CommandReply
			if err = proto.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			if err = c.receive(t.Context(), &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: &decoded}}); err != nil {
				t.Fatal(err)
			}
		}
		return cmd, <-done
	}
}
