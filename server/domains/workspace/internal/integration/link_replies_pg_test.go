package integration_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestRejectedMessagesDoNotTellMissingFromForeignTerminals(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	other := srv.NewWorkspace(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	p := connectLinkDaemon(t, srv, other)
	foreign, own := linkCreateTerminal(t, srv, srv.WorkspaceID), linkCreateTerminal(t, srv, other.WorkspaceID)

	for _, id := range []domain.TerminalID{foreign.ID, domain.NewTerminalID()} {
		p.sendExit(t, id)
		p.requireEventReject(t, id, linkv1.EventRejectReason_EVENT_REJECT_REASON_TERMINAL_UNAVAILABLE)
		p.sendOutput(t, id, "data")
		p.requireOutputReject(t, linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TERMINAL_UNAVAILABLE)
	}
	if linkGetTerminal(t, srv, foreign.ID).UnresolvedReported {
		t.Fatal("another Workspace marked the terminal as having an undelivered result")
	}

	p.sendExit(t, own.ID)
	p.requireEventAck(t, own.ID)
}

func TestExitCodeIsVisibleBeforeTheSpawnReply(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	id := domain.NewTerminalID()
	spawn := make(chan *linkv1.Command, 1)
	resume := make(chan struct{})
	ctx := t.Context()
	p.answer = func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
		select {
		case spawn <- cmd:
		case <-ctx.Done():
			return 0, false
		}
		select {
		case <-resume:
			return linkv1.ReplyStatus_REPLY_STATUS_OK, true
		case <-ctx.Done():
			return 0, false
		}
	}
	p.handshake(t, srv.WorkspaceID, "instance")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForLinkRoute(t, srv, srv.WorkspaceID)
	created := make(chan error, 1)
	go func() {
		_, err := srv.API.Launch(srv.Manager(ctx), process.LaunchInput{
			TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id, Argv: []string{"false"},
		})
		created <- err
	}()
	select {
	case cmd := <-spawn:
		if cmd.GetTerminalId() != id.String() || cmd.GetKind() != linkv1.CommandKind_COMMAND_KIND_SPAWN {
			t.Fatal("unexpected command")
		}
	case <-time.After(linkWaitTimeout):
		t.Fatal("no spawn received")
	}
	event := linkExitEvent(id)
	event.ExitCode = new(int32(17))
	p.sendEvent(t, event)
	linkRequireEventually(t, "the committed exit before the daemon replies", func() bool {
		stored := linkGetTerminal(t, srv, id)
		select {
		case err := <-created:
			t.Fatalf("start completed before reply: %v", err)
		default:
		}
		return stored.Result != nil && stored.Result.Result == domain.ResultExit &&
			stored.Result.ExitCode != nil && *stored.Result.ExitCode == 17
	})
	close(resume)
	p.requireEventAck(t, id)
	if err := <-created; err != nil {
		t.Fatal(err)
	}
	p.sendEvent(t, event)
	p.requireEventAck(t, id)
	got := linkGetTerminal(t, srv, id)
	if got.Result == nil || got.Result.Result != domain.ResultExit || got.Result.ExitCode == nil || *got.Result.ExitCode != 17 || srv.Events.Len() != 1 {
		t.Fatal("a late command reply or replay changed the exit or repeated the notification")
	}
}

func TestAFinalEventIsAcknowledgedOnlyWhenThatEventIsStored(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	terminal := linkCreateTerminal(t, srv, srv.WorkspaceID)
	event := linkExitEvent(terminal.ID)
	for range 2 {
		p.sendEvent(t, event)
		p.requireEventAck(t, terminal.ID)
	}

	for name, change := range map[string]func(*linkv1.FinalEvent){
		"exit code":  func(e *linkv1.FinalEvent) { *e.ExitCode = 1 },
		"result":     func(e *linkv1.FinalEvent) { e.Result = linkv1.ResultKind_RESULT_KIND_KILL },
		"offset":     func(e *linkv1.FinalEvent) { e.StdoutOffset = new(int64) },
		"incomplete": func(e *linkv1.FinalEvent) { e.OutputMayBeIncomplete = true },
		"signal":     func(e *linkv1.FinalEvent) { e.Signal = "SIGTERM" },
		"event ID":   func(e *linkv1.FinalEvent) { e.EventId = "another-event" },
	} {
		changed := proto.CloneOf(event)
		change(changed)
		p.sendEvent(t, changed)
		reject := p.next(t).GetEventReject()
		if reject.GetEventId() != changed.GetEventId() || reject.GetReason() != linkv1.EventRejectReason_EVENT_REJECT_REASON_RESULT_CONFLICT {
			t.Fatalf("answer to an event with another %s = %+v, want a result conflict", name, reject)
		}
	}
	if len(srv.Events.Events) != 1 {
		t.Fatalf("published exit events = %d, want 1", len(srv.Events.Events))
	}
}

func TestAResultFromAnotherSourceDoesNotAcknowledgeTheEvent(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	terminal := linkCreateTerminal(t, srv, srv.WorkspaceID)
	linkRevoke(t, srv, srv.linkWorkspace)
	p := connectLinkDaemon(t, srv, srv.IssueCredential(t, srv.WorkspaceID))

	p.sendExit(t, terminal.ID)
	p.requireEventReject(t, terminal.ID, linkv1.EventRejectReason_EVENT_REJECT_REASON_RESULT_CONFLICT)
	if got := linkGetTerminal(t, srv, terminal.ID); got.Result != nil || got.AccessRevokedAt == nil || got.AccessRevokedAt.IsZero() || !got.KillRequested {
		t.Fatalf("result = %+v, want revoked", got)
	}
}

func TestATemporaryFailureAsksForTheEventAgain(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	terminal := linkCreateTerminal(t, srv, srv.WorkspaceID)
	srv.Events.Err = errors.New("outbox unavailable")
	p.sendExit(t, terminal.ID)
	if retry := p.next(t).GetEventRetry(); retry.GetEventId() != linkExitEvent(terminal.ID).GetEventId() {
		t.Fatalf("answer to an event that could not be stored = %+v, want a retry", retry)
	}
	srv.Events.Err = nil
	p.sendExit(t, terminal.ID)
	p.requireEventAck(t, terminal.ID)
}

func TestAnUnknownResultKindIsRetried(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	terminal := linkCreateTerminal(t, srv, srv.WorkspaceID)
	event := linkExitEvent(terminal.ID)
	event.Result = linkv1.ResultKind(1000)
	p.sendEvent(t, event)
	if p.next(t).GetEventRetry() == nil {
		t.Fatal("an unknown result kind was not answered with a retry")
	}
}

func TestInvalidEventsAreRejectedAndTheirTerminalIsMarked(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	negative := int64(-1)
	for name, change := range map[string]func(*linkv1.FinalEvent){
		"no result":               func(e *linkv1.FinalEvent) { e.Result = linkv1.ResultKind_RESULT_KIND_UNSPECIFIED },
		"negative offset":         func(e *linkv1.FinalEvent) { e.StdoutOffset = &negative },
		"start_failed, no reason": func(e *linkv1.FinalEvent) { e.Result = linkv1.ResultKind_RESULT_KIND_START_FAILED },
		"start_failed, offsets": func(e *linkv1.FinalEvent) {
			e.Result, e.FailureReason, e.StdoutOffset = linkv1.ResultKind_RESULT_KIND_START_FAILED, "other", new(int64)
		},
	} {
		terminal := linkCreateTerminal(t, srv, srv.WorkspaceID)
		event := linkExitEvent(terminal.ID)
		change(event)
		p.sendEvent(t, event)
		if reject := p.next(t).GetEventReject(); reject.GetReason() != linkv1.EventRejectReason_EVENT_REJECT_REASON_INVALID_EVENT {
			t.Fatalf("%s: answer = %+v, want an invalid event", name, reject)
		}
		if got := linkGetTerminal(t, srv, terminal.ID); got.Result != nil || !got.UnresolvedReported {
			t.Fatalf("%s: terminal = %+v, want no result and an undelivered result on record", name, got)
		}
	}
}

func TestHelloRecordsQuarantinedEventsOfOwnTerminals(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	other := srv.NewWorkspace(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	connectLinkDaemon(t, srv, other)
	own, silent, foreign := linkCreateTerminal(t, srv, srv.WorkspaceID), linkCreateTerminal(t, srv, srv.WorkspaceID), linkCreateTerminal(t, srv, other.WorkspaceID)

	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.handshake(t, srv.WorkspaceID, "restarted")
	boot := p.next(t).GetWelcome().GetStartSequence()
	hello := &linkv1.Hello{StartSequence: boot}
	for _, id := range []string{own.ID.String(), foreign.ID.String(), "not-a-terminal-id"} {
		hello.QuarantinedEvents = append(hello.QuarantinedEvents, &linkv1.PendingEvent{EventId: "event", TerminalId: id})
	}
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: hello}})
	p.sendExit(t, silent.ID)
	p.requireEventAck(t, silent.ID)

	if !linkGetTerminal(t, srv, own.ID).UnresolvedReported {
		t.Fatal("the quarantined event of the Workspace's terminal was not recorded")
	}
	if linkGetTerminal(t, srv, foreign.ID).UnresolvedReported {
		t.Fatal("a Hello marked another Workspace's terminal")
	}
}

func TestTemporaryOutputCheckFailureDoesNotBlockExit(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	terminal := linkCreateTerminal(t, srv, srv.WorkspaceID)
	func() {
		release := srv.BlockCredentialReads(t)
		defer release()
		p.sendOutput(t, terminal.ID, "pending")
		srv.WaitForBlockedCredentialRead(t)
		p.requireOutputReject(t, linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TEMPORARY)
	}()
	if got := srv.Output.Read(t.Context(), terminal, domain.ChannelStdout, 0, 7); len(got) != 0 {
		t.Fatalf("unchecked output was cached: %q", got)
	}
	p.sendExit(t, terminal.ID)
	p.requireEventAck(t, terminal.ID)
}

func TestInvalidOutputIsRejectedWithoutBlockingEvents(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	terminal := linkCreateTerminal(t, srv, srv.WorkspaceID)
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Output{Output: &linkv1.OutputChunk{TerminalId: terminal.ID.String(), RequestId: 41}}})
	p.requireOutputReject(t, linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_INVALID_CHUNK)
	p.sendExit(t, terminal.ID)
	p.requireEventAck(t, terminal.ID)
}

func TestAnUnsupportedProtocolVersionIsRefusedDuringTheHandshake(t *testing.T) {
	t.Parallel()
	for _, version := range []linkv1.ProtocolVersion{0, 2, 3, 99} {
		t.Run(version.String(), func(t *testing.T) { requireLinkVersionRejected(t, version) })
	}
}

func requireLinkVersionRejected(t *testing.T, version linkv1.ProtocolVersion) {
	t.Helper()
	srv := newLinkServer(t)
	stream, err := linkServiceClient(srv, srv.linkWorkspace).Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = stream.Close() }()
	if err = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: srv.WorkspaceID.String(), InstanceId: "old", ProtocolVersion: version,
	}}}); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
	_, err = stream.Receive()
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeProtocolUnsupported)
	_, err = linkServiceClient(srv, srv.linkWorkspace).GetIdentity(t.Context(), &linkv1.GetIdentityRequest{ProtocolVersion: version})
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeProtocolUnsupported)
}

func TestIdentitySurvivesCredentialRotationAndMatchesTheWelcome(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	other := srv.NewWorkspace(t)
	first := linkGetIdentity(t, srv, srv.linkWorkspace)
	if first.GetInstallationId() == "" || first.GetTenantId() != srv.TenantID.String() || first.GetWorkspaceId() != srv.WorkspaceID.String() {
		t.Fatalf("identity = %+v, want the credential's tenant and Workspace and an installation ID", first)
	}
	linkRevoke(t, srv, srv.linkWorkspace)
	reissued := srv.IssueCredential(t, srv.WorkspaceID)
	if again := linkGetIdentity(t, srv, reissued); !proto.Equal(first, again) {
		t.Fatalf("identity after rotation = %+v, want %+v", again, first)
	}
	if got := linkGetIdentity(t, srv, other); got.GetWorkspaceId() != other.WorkspaceID.String() || got.GetInstallationId() != first.GetInstallationId() {
		t.Fatalf("identity of another Workspace = %+v", got)
	}
	p := openLinkPeer(t, srv, reissued)
	p.handshake(t, srv.WorkspaceID, "instance")
	welcome := p.next(t).GetWelcome()
	if !proto.Equal(welcome.GetIdentity(), first) || welcome.GetProtocolVersion() != linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT {
		t.Fatalf("Welcome = %+v, want identity %+v and the protocol version", welcome, first)
	}
}

func linkGetIdentity(t *testing.T, srv *linkServer, w linkWorkspace) *linkv1.Identity {
	t.Helper()
	resp, err := linkServiceClient(srv, w).GetIdentity(t.Context(), &linkv1.GetIdentityRequest{ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT})
	if err != nil {
		t.Fatalf("GetIdentity: %v", err)
	}
	return resp.GetIdentity()
}

func TestInvalidPlatformCannotSupersedeTheExistingRun(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	old, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := linkServiceClient(srv, srv.linkWorkspace).Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if err = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: srv.WorkspaceID.String(), InstanceId: "invalid", Os: strings.Repeat("x", 33),
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT,
	}}}); err != nil {
		t.Fatal(err)
	}
	if reply, e := stream.Receive(); e == nil || reply.GetWelcome() != nil {
		t.Fatalf("accepted invalid platform: %v %v", reply, e)
	}
	if rec := linkCreateTerminal(t, srv, srv.WorkspaceID); rec.BootSequence != old.Sequence || !rec.SpawnMayHaveBeenSent {
		t.Fatal(rec)
	}
	next := openLinkPeer(t, srv, srv.linkWorkspace)
	next.handshake(t, srv.WorkspaceID, "instance")
	if got := next.next(t).GetWelcome().GetStartSequence(); got != old.Sequence {
		t.Fatalf("valid run supplanted: %d -> %d", old.Sequence, got)
	}
}

func TestOutputReadBackfillsThePrefixAndSurvivesDisconnect(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.failureMessage = "cd"
	p.answer = func(cmd *linkv1.Command) (linkv1.ReplyStatus, bool) {
		if cmd.GetKind() == linkv1.CommandKind_COMMAND_KIND_READ_OUTPUT {
			if cmd.GetOffset() != 2 || cmd.GetChannel() != linkv1.Channel_CHANNEL_STDOUT || cmd.GetLimit() != 2 {
				return linkv1.ReplyStatus_REPLY_STATUS_ERROR, true
			}
		}
		return linkv1.ReplyStatus_REPLY_STATUS_OK, true
	}
	p.handshake(t, srv.WorkspaceID, "instance")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForLinkRoute(t, srv, srv.WorkspaceID)
	record := linkCreateTerminal(t, srv, srv.WorkspaceID)

	push := func(offset int64, data string, accepted bool, length int64) {
		t.Helper()
		p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Output{Output: &linkv1.OutputChunk{
			TerminalId: record.ID.String(), Channel: linkv1.Channel_CHANNEL_STDOUT, Offset: offset, Data: []byte(data), RequestId: 7,
		}}})
		ack := p.next(t).GetOutputAck()
		if ack.GetAccepted() != accepted || ack.GetLength() != length {
			t.Fatalf("push at %d = %+v, want accepted=%t length=%d", offset, ack, accepted, length)
		}
	}
	read := func(offset int64, limit int32, want string) {
		t.Helper()
		output, err := srv.API.ReadProcessOutput(srv.Manager(t.Context()), record, public.StreamStdout, offset, int64(limit))
		if err != nil || string(output.Data) != want || output.Offset != offset {
			t.Fatalf("read at %d = (%+v, %v), want %q", offset, output, err, want)
		}
	}

	push(0, "ab", true, 2)
	read(2, 2, "cd")
	push(2, "cd", false, 4)
	push(4, "ef", true, 6)
	read(1, 3, "bcd")
	srv.SetOffline(true)
	read(1, 10, "bcdef")
	if _, err := srv.API.ReadProcessOutput(srv.Manager(t.Context()), record, public.StreamStdout, 6, 1); err == nil {
		t.Fatal("cache end was reported as end of file while the daemon was offline")
	}
}
