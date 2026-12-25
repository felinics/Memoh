package linktest_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

// TestRejectedMessagesDoNotTellMissingFromForeignTerminals also checks that
// the connection stays usable after every rejection.
func TestRejectedMessagesDoNotTellMissingFromForeignTerminals(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	other := srv.NewWorkspace(t)
	connectDaemon(t, srv, srv.Workspace)
	p := connectDaemon(t, srv, other)
	foreign, own := createTerminal(t, srv, srv.WorkspaceID), createTerminal(t, srv, other.WorkspaceID)

	for _, id := range []domain.TerminalID{foreign.ID, domain.NewTerminalID()} {
		p.sendExit(t, id)
		p.requireEventReject(t, id, linkv1.EventRejectReason_EVENT_REJECT_REASON_TERMINAL_UNAVAILABLE)
		p.sendOutput(t, id, "data")
		p.requireOutputReject(t, linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_TERMINAL_UNAVAILABLE)
	}
	if getTerminal(t, srv, foreign.ID).UnresolvedReported {
		t.Fatal("another Workspace marked the terminal as having an undelivered result")
	}

	p.sendExit(t, own.ID)
	p.requireEventAck(t, own.ID)
}

func TestExitCodeIsVisibleBeforeTheSpawnReply(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	p := open(t, srv, srv.Workspace)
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
	waitForRoute(t, srv, srv.WorkspaceID)
	created := make(chan error, 1)
	go func() {
		_, err := srv.API.Launch(srv.Manager(ctx), domain.LaunchInput{
			TenantID: srv.TenantID, WorkspaceID: srv.WorkspaceID, TerminalID: id, Argv: []string{"false"},
		})
		created <- err
	}()
	select {
	case cmd := <-spawn:
		if cmd.GetTerminalId() != id.String() || cmd.GetKind() != linkv1.CommandKind_COMMAND_KIND_SPAWN {
			t.Fatal("unexpected command")
		}
	case <-time.After(waitTimeout):
		t.Fatal("no spawn received")
	}
	// Send the exit without any progress messages or a command reply.
	event := exitEvent(id)
	event.ExitCode = new(int32(17))
	p.sendEvent(t, event)
	requireEventually(t, "the committed exit before the daemon replies", func() bool {
		stored := getTerminal(t, srv, id)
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
	got := getTerminal(t, srv, id)
	if got.Result == nil || got.Result.Result != domain.ResultExit || got.Result.ExitCode == nil || *got.Result.ExitCode != 17 || srv.Events.Len() != 1 {
		t.Fatal("a late command reply or replay changed the exit or repeated the notification")
	}
}

func TestAFinalEventIsAcknowledgedOnlyWhenThatEventIsStored(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	p := connectDaemon(t, srv, srv.Workspace)
	terminal := createTerminal(t, srv, srv.WorkspaceID)
	event := exitEvent(terminal.ID)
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

// TestAResultFromAnotherSourceDoesNotAcknowledgeTheEvent covers a daemon that
// reports a result after access to the original execution was revoked.
func TestAResultFromAnotherSourceDoesNotAcknowledgeTheEvent(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	connectDaemon(t, srv, srv.Workspace)
	terminal := createTerminal(t, srv, srv.WorkspaceID)
	revoke(t, srv, srv.Workspace)
	p := connectDaemon(t, srv, srv.IssueCredential(t, srv.WorkspaceID))

	p.sendExit(t, terminal.ID)
	p.requireEventReject(t, terminal.ID, linkv1.EventRejectReason_EVENT_REJECT_REASON_RESULT_CONFLICT)
	if got := getTerminal(t, srv, terminal.ID); got.Result != nil || got.AccessRevokedAt == nil || got.AccessRevokedAt.IsZero() || !got.KillRequested {
		t.Fatalf("result = %+v, want revoked", got)
	}
}

func TestATemporaryFailureAsksForTheEventAgain(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	p := connectDaemon(t, srv, srv.Workspace)
	terminal := createTerminal(t, srv, srv.WorkspaceID)
	srv.Events.Err = errors.New("outbox unavailable")
	p.sendExit(t, terminal.ID)
	if retry := p.next(t).GetEventRetry(); retry.GetEventId() != exitEvent(terminal.ID).GetEventId() {
		t.Fatalf("answer to an event that could not be stored = %+v, want a retry", retry)
	}
	srv.Events.Err = nil
	p.sendExit(t, terminal.ID)
	p.requireEventAck(t, terminal.ID)
}

// TestAnUnknownResultKindIsRetried covers a daemon newer than the server.
func TestAnUnknownResultKindIsRetried(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	p := connectDaemon(t, srv, srv.Workspace)
	terminal := createTerminal(t, srv, srv.WorkspaceID)
	event := exitEvent(terminal.ID)
	event.Result = linkv1.ResultKind(1000)
	p.sendEvent(t, event)
	if p.next(t).GetEventRetry() == nil {
		t.Fatal("an unknown result kind was not answered with a retry")
	}
}

func TestInvalidEventsAreRejectedAndTheirTerminalIsMarked(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	p := connectDaemon(t, srv, srv.Workspace)
	negative := int64(-1)
	for name, change := range map[string]func(*linkv1.FinalEvent){
		"no result":               func(e *linkv1.FinalEvent) { e.Result = linkv1.ResultKind_RESULT_KIND_UNSPECIFIED },
		"negative offset":         func(e *linkv1.FinalEvent) { e.StdoutOffset = &negative },
		"start_failed, no reason": func(e *linkv1.FinalEvent) { e.Result = linkv1.ResultKind_RESULT_KIND_START_FAILED },
		"start_failed, offsets": func(e *linkv1.FinalEvent) {
			e.Result, e.FailureReason, e.StdoutOffset = linkv1.ResultKind_RESULT_KIND_START_FAILED, "other", new(int64)
		},
	} {
		terminal := createTerminal(t, srv, srv.WorkspaceID)
		event := exitEvent(terminal.ID)
		change(event)
		p.sendEvent(t, event)
		if reject := p.next(t).GetEventReject(); reject.GetReason() != linkv1.EventRejectReason_EVENT_REJECT_REASON_INVALID_EVENT {
			t.Fatalf("%s: answer = %+v, want an invalid event", name, reject)
		}
		if got := getTerminal(t, srv, terminal.ID); got.Result != nil || !got.UnresolvedReported {
			t.Fatalf("%s: terminal = %+v, want no result and an undelivered result on record", name, got)
		}
	}
}

func TestHelloRecordsQuarantinedEventsOfOwnTerminals(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	other := srv.NewWorkspace(t)
	connectDaemon(t, srv, srv.Workspace)
	connectDaemon(t, srv, other)
	own, silent, foreign := createTerminal(t, srv, srv.WorkspaceID), createTerminal(t, srv, srv.WorkspaceID), createTerminal(t, srv, other.WorkspaceID)

	p := open(t, srv, srv.Workspace)
	p.handshake(t, srv.WorkspaceID, "restarted")
	boot := p.next(t).GetWelcome().GetStartSequence()
	hello := &linkv1.Hello{StartSequence: boot}
	for _, id := range []string{own.ID.String(), foreign.ID.String(), "not-a-terminal-id"} {
		hello.QuarantinedEvents = append(hello.QuarantinedEvents, &linkv1.PendingEvent{EventId: "event", TerminalId: id})
	}
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: hello}})
	// An answered message shows that the Hello was handled.
	p.sendExit(t, silent.ID)
	p.requireEventAck(t, silent.ID)

	if !getTerminal(t, srv, own.ID).UnresolvedReported {
		t.Fatal("the quarantined event of the Workspace's terminal was not recorded")
	}
	if getTerminal(t, srv, foreign.ID).UnresolvedReported {
		t.Fatal("a Hello marked another Workspace's terminal")
	}
}

func TestTemporaryOutputCheckFailureDoesNotBlockExit(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	p := connectDaemon(t, srv, srv.Workspace)
	terminal := createTerminal(t, srv, srv.WorkspaceID)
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
	srv := linktest.New(t)
	p := connectDaemon(t, srv, srv.Workspace)
	terminal := createTerminal(t, srv, srv.WorkspaceID)
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Output{Output: &linkv1.OutputChunk{TerminalId: terminal.ID.String(), RequestId: 41}}})
	p.requireOutputReject(t, linkv1.OutputRejectReason_OUTPUT_REJECT_REASON_INVALID_CHUNK)
	p.sendExit(t, terminal.ID)
	p.requireEventAck(t, terminal.ID)
}

func TestAnUnsupportedProtocolVersionIsRefusedDuringTheHandshake(t *testing.T) {
	t.Parallel()
	for _, version := range []linkv1.ProtocolVersion{0, 1, 2, 3, 99} {
		t.Run(version.String(), func(t *testing.T) { requireVersionRejected(t, version) })
	}
}

func requireVersionRejected(t *testing.T, version linkv1.ProtocolVersion) {
	t.Helper()
	srv := linktest.New(t)
	stream, err := linkClient(srv, srv.Workspace).Connect(t.Context())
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
	_, err = linkClient(srv, srv.Workspace).GetIdentity(t.Context(), &linkv1.GetIdentityRequest{ProtocolVersion: version})
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeProtocolUnsupported)
}

func TestIdentitySurvivesCredentialRotationAndMatchesTheWelcome(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	other := srv.NewWorkspace(t)
	first := getIdentity(t, srv, srv.Workspace)
	if first.GetInstallationId() == "" || first.GetTenantId() != srv.TenantID.String() || first.GetWorkspaceId() != srv.WorkspaceID.String() {
		t.Fatalf("identity = %+v, want the credential's tenant and Workspace and an installation ID", first)
	}
	revoke(t, srv, srv.Workspace)
	reissued := srv.IssueCredential(t, srv.WorkspaceID)
	if again := getIdentity(t, srv, reissued); !proto.Equal(first, again) {
		t.Fatalf("identity after rotation = %+v, want %+v", again, first)
	}
	if got := getIdentity(t, srv, other); got.GetWorkspaceId() != other.WorkspaceID.String() || got.GetInstallationId() != first.GetInstallationId() {
		t.Fatalf("identity of another Workspace = %+v", got)
	}
	p := open(t, srv, reissued)
	p.handshake(t, srv.WorkspaceID, "instance")
	welcome := p.next(t).GetWelcome()
	if !proto.Equal(welcome.GetIdentity(), first) || welcome.GetProtocolVersion() != linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT {
		t.Fatalf("Welcome = %+v, want identity %+v and the protocol version", welcome, first)
	}
}

func linkClient(srv *linktest.Server, w linktest.Workspace) linkv1connect.LinkServiceClient {
	return linkv1connect.NewLinkServiceClient(rpckit.NewClient(w.HTTPClient(), srv.URL, connecthttp.WithWebSocket()))
}

func getIdentity(t *testing.T, srv *linktest.Server, w linktest.Workspace) *linkv1.Identity {
	t.Helper()
	resp, err := linkClient(srv, w).GetIdentity(t.Context(), &linkv1.GetIdentityRequest{ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT})
	if err != nil {
		t.Fatalf("GetIdentity: %v", err)
	}
	return resp.GetIdentity()
}

func (p *peer) requireEventAck(t *testing.T, id domain.TerminalID) {
	t.Helper()
	msg := p.next(t)
	if ack := msg.GetEventAck(); ack.GetEventId() != exitEvent(id).GetEventId() || ack.GetTerminalId() != id.String() {
		t.Fatalf("answer = %+v, want the acknowledgement of %s", msg, id)
	}
}

func (p *peer) requireEventReject(t *testing.T, id domain.TerminalID, want linkv1.EventRejectReason) {
	t.Helper()
	msg := p.next(t)
	if reject := msg.GetEventReject(); reject.GetEventId() != exitEvent(id).GetEventId() || reject.GetReason() != want {
		t.Fatalf("answer = %+v, want event of %s rejected with %s", msg, id, want)
	}
}

func (p *peer) requireOutputReject(t *testing.T, want linkv1.OutputRejectReason) {
	t.Helper()
	msg := p.next(t)
	if reject := msg.GetOutputReject(); reject.GetRequestId() != 41 || reject.GetReason() != want {
		t.Fatalf("answer = %+v, want output rejected with %s", msg, want)
	}
}

func TestInvalidPlatformCannotSupersedeTheExistingRun(t *testing.T) {
	t.Parallel()
	srv := linktest.New(t)
	connectDaemon(t, srv, srv.Workspace)
	old, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := linkClient(srv, srv.Workspace).Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if err = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{WorkspaceId: srv.WorkspaceID.String(), InstanceId: "invalid", Os: strings.Repeat("x", 33), ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT}}}); err != nil {
		t.Fatal(err)
	}
	if reply, e := stream.Receive(); e == nil || reply.GetWelcome() != nil {
		t.Fatalf("accepted invalid platform: %v %v", reply, e)
	}
	if rec := createTerminal(t, srv, srv.WorkspaceID); rec.BootSequence != old.Sequence || !rec.SpawnMayHaveBeenSent {
		t.Fatal(rec)
	}
	next := open(t, srv, srv.Workspace)
	next.handshake(t, srv.WorkspaceID, "instance")
	if got := next.next(t).GetWelcome().GetStartSequence(); got != old.Sequence {
		t.Fatalf("valid run supplanted: %d -> %d", old.Sequence, got)
	}
}
