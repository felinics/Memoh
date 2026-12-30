package integration_test

import (
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestForeignAndMissingFinalEventsAreIgnored(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	other := srv.NewWorkspace(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	p := connectLinkDaemon(t, srv, other)
	foreign, own := linkLaunchExecution(t, srv, srv.WorkspaceID), linkLaunchExecution(t, srv, other.WorkspaceID)

	missing := domain.NewExecutionID()
	for _, id := range []domain.ExecutionID{foreign.ID, missing} {
		p.sendExit(t, id)
	}
	p.barrier(t)
	if got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, foreign.ID); got.Result != nil {
		t.Fatalf("another workspace recorded a result on foreign execution: %+v", got.Result)
	}
	if _, found, err := srv.Terminals.Get(t.Context(), srv.TenantID, other.WorkspaceID, missing); err != nil || found {
		t.Fatalf("missing event created a record: found=%t err=%v", found, err)
	}

	p.finishAndWait(t, srv, other.WorkspaceID, exitReport(own.ID.String(), 0, 0))
}

func TestExitCodeIsVisibleBeforeTheSpawnReply(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"pty", "exec_v1"}
	in := srv.Attempt("false")
	id := in.ExecutionID
	spawn := make(chan *linkv1.Command, 1)
	resume := make(chan struct{})
	ctx := srv.Member(t.Context())
	p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
		select {
		case spawn <- cmd:
		case <-ctx.Done():
			return nil
		}
		select {
		case <-resume:
			return linkDefaultReply(cmd)
		case <-ctx.Done():
			return nil
		}
	}
	p.handshake(t, srv.WorkspaceID, "instance")
	welcome := p.next(t).GetWelcome()
	p.welcome = welcome
	p.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	created := make(chan error, 1)
	go func() {
		_, err := srv.API.Launch(ctx, in)
		created <- err
	}()
	select {
	case cmd := <-spawn:
		if cmd.GetExecutionId() != id.String() || cmd.GetSpawn().GetSpec().GetScript() != "false" {
			t.Fatalf("unexpected command: %+v", cmd)
		}
	case <-time.After(linkWaitTimeout):
		t.Fatal("no spawn received")
	}
	event := linkExitEvent(id)
	event.ExitCode = new(int32(17))
	p.sendEvent(t, event)
	linkRequireEventually(t, "the committed exit before the daemon replies", func() bool {
		stored := linkGetExecutionRecord(t, srv, in.WorkspaceID, id)
		select {
		case err := <-created:
			t.Fatalf("start completed before reply: %v", err)
		default:
		}
		return stored.Result != nil && stored.Result.Result == domain.ResultExit &&
			stored.Result.ExitCode != nil && *stored.Result.ExitCode == 17
	})
	close(resume)
	if err := <-created; err != nil {
		t.Fatal(err)
	}
	p.sendEvent(t, event)
	p.barrier(t)
	got := linkGetExecutionRecord(t, srv, in.WorkspaceID, id)
	if got.Result == nil || got.Result.Result != domain.ResultExit || got.Result.ExitCode == nil || *got.Result.ExitCode != 17 || srv.Events.Len() != 1 {
		t.Fatal("a late command reply or replay changed the exit or repeated the notification")
	}
	summary, err := srv.API.GetExecution(ctx, in.WorkspaceID, event.GetExecutionId())
	if err != nil || summary.ID != id.String() || summary.Phase != public.ExecutionPhaseFinished || summary.ExitCode == nil || *summary.ExitCode != 17 || srv.SpawnCount(id) != 1 {
		t.Fatalf("query after replay of %s: %+v, starts %d, error %v", id, summary, srv.SpawnCount(id), err)
	}
}

func TestAFinalEventLatchesFirstOutcomeWithoutSecondNotification(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	execution := linkLaunchExecution(t, srv, srv.WorkspaceID)
	event := linkExitEvent(execution.ID)
	p.finishAndWait(t, srv, srv.WorkspaceID, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: event}})
	p.sendEvent(t, event)

	for name, change := range map[string]func(*linkv1.FinalEvent){
		"exit code":  func(e *linkv1.FinalEvent) { *e.ExitCode = 1 },
		"result":     func(e *linkv1.FinalEvent) { e.Result = linkv1.ResultKind_RESULT_KIND_KILL },
		"offset":     func(e *linkv1.FinalEvent) { e.StdoutOffset = new(int64(99)) },
		"incomplete": func(e *linkv1.FinalEvent) { e.OutputMayBeIncomplete = true },
		"signal":     func(e *linkv1.FinalEvent) { e.Signal = "SIGTERM" },
		"event ID":   func(e *linkv1.FinalEvent) { e.EventId = "another-event" },
	} {
		changed := proto.CloneOf(event)
		change(changed)
		p.sendEvent(t, changed)
		p.barrier(t)
		got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, execution.ID)
		if got.Result == nil || got.Result.Result != domain.ResultExit || got.Result.ExitCode == nil || *got.Result.ExitCode != 0 ||
			got.Result.Signal != "" || got.Result.OutputMayBeIncomplete || got.Result.StdoutOffset != nil {
			t.Fatalf("conflicting event with different %s overwrote result: %+v", name, got.Result)
		}
	}
	if len(srv.Events.Events) != 1 {
		t.Fatalf("published exit events = %d, want 1", len(srv.Events.Events))
	}
}

func TestAResultFromAnotherSourceDoesNotRecordOutcome(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	connectLinkDaemon(t, srv, srv.linkWorkspace)
	execution := linkLaunchExecution(t, srv, srv.WorkspaceID)
	linkRevoke(t, srv, srv.linkWorkspace)
	p := connectLinkDaemon(t, srv, srv.IssueCredential(t, srv.WorkspaceID))

	p.sendExit(t, execution.ID)
	p.barrier(t)
	if got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, execution.ID); got.Result != nil {
		t.Fatalf("replacement credential overwrote original execution result: %+v", got.Result)
	}
}

func TestInvalidEventsNeverRecordResult(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := connectLinkDaemon(t, srv, srv.linkWorkspace)
	negative := int64(-1)
	for name, change := range map[string]func(*linkv1.FinalEvent){
		"no result":               func(e *linkv1.FinalEvent) { e.Result = linkv1.ResultKind_RESULT_KIND_UNSPECIFIED },
		"unknown result":          func(e *linkv1.FinalEvent) { e.Result = linkv1.ResultKind(1000) },
		"negative offset":         func(e *linkv1.FinalEvent) { e.StdoutOffset = &negative },
		"start_failed, no reason": func(e *linkv1.FinalEvent) { e.Result = linkv1.ResultKind_RESULT_KIND_START_FAILED },
		"start_failed, offsets": func(e *linkv1.FinalEvent) {
			e.Result, e.FailureReason, e.StdoutOffset = linkv1.ResultKind_RESULT_KIND_START_FAILED, "other", new(int64)
		},
	} {
		execution := linkLaunchExecution(t, srv, srv.WorkspaceID)
		event := linkExitEvent(execution.ID)
		change(event)
		p.sendEvent(t, event)
		p.barrier(t)
		if got := linkGetExecutionRecord(t, srv, srv.WorkspaceID, execution.ID); got.Result != nil {
			t.Fatalf("%s: invalid event recorded result %+v", name, got.Result)
		}
	}
}

func TestAnUnsupportedProtocolVersionIsRefusedDuringTheHandshake(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	for _, version := range []linkv1.ProtocolVersion{0, 1, 2, 3, 4, 5, 6, 7, 99} {
		t.Run(version.String(), func(t *testing.T) { requireLinkVersionRejected(t, srv, 0, version) })
	}
	for _, tc := range []struct {
		name string
		low  uint32
		high linkv1.ProtocolVersion
	}{
		{"missing maximum", 8, 0},
		{"negative maximum", 8, -1},
		{"legacy only", 1, 5},
		{"v6 only", 6, 6},
		{"v7 only", 7, 7},
		{"through v7", 1, 7},
		{"inverted", 9, 8},
		{"oversized minimum", 1<<32 - 1, 8},
		{"future only", 9, 99},
	} {
		t.Run(tc.name, func(t *testing.T) { requireLinkVersionRejected(t, srv, tc.low, tc.high) })
	}
}

func requireLinkVersionRejected(t *testing.T, srv *linkServer, low uint32, high linkv1.ProtocolVersion) {
	t.Helper()
	client := linkServiceClient(srv, srv.linkWorkspace)
	identity, err := client.GetIdentity(t.Context(), &linkv1.GetIdentityRequest{
		MinProtocolVersion: low, ProtocolVersion: high, Capabilities: nil,
	})
	if identity != nil {
		t.Fatalf("unexpected identity for unsupported range %d..%d", low, high)
	}
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeProtocolUnsupported)
	stream, err := client.Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = stream.Close() }()
	if err = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: srv.WorkspaceID.String(), InstanceId: "old",
		MinProtocolVersion: low, ProtocolVersion: high, Capabilities: nil,
	}}}); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
	first, err := stream.Receive()
	if first != nil {
		t.Fatalf("received %T before rejecting unsupported range %d..%d", first.GetBody(), low, high)
	}
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeProtocolUnsupported)
}

func TestOverlappingProtocolRangesSelectTheSameVersionAndCapabilities(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	client := linkServiceClient(srv, srv.linkWorkspace)
	unknown := []string{"unknown", "unknown"}
	for _, tc := range []struct {
		name  string
		low   uint32
		high  linkv1.ProtocolVersion
		offer []string
		want  []string
	}{
		{"older minimum", 5, linkVersion, unknown, nil},
		{"v7 and v8", 7, linkVersion, unknown, nil},
		{"newer maximum", uint32(linkVersion), 99, unknown, nil},
		{"both", 5, 99, unknown, nil},
		{"pty only", 5, linkVersion, []string{"pty", "exec_v1", "Files_v2", "cli_v2"}, []string{"exec_v1", "pty"}},
		{"unversioned files", 6, linkVersion, []string{"files"}, nil},
		{"files only", 6, 99, []string{"PTY", "files_v3"}, []string{"files_v3"}},
		{"intersection", 5, 99, []string{"files_v3", "pty", "exec_v1", "cli_v3", "unknown", "files_v3"}, []string{"cli_v3", "exec_v1", "files_v3", "pty"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := client.GetIdentity(t.Context(), &linkv1.GetIdentityRequest{
				MinProtocolVersion: tc.low, ProtocolVersion: tc.high, Capabilities: tc.offer,
			})
			if err != nil || resp.GetProtocolVersion() != linkVersion || resp.GetIdentity().GetWorkspaceId() != srv.WorkspaceID.String() ||
				!slices.Equal(slices.Sorted(slices.Values(resp.GetCapabilities())), tc.want) {
				t.Fatalf("GetIdentity = %v, %v; want the shared version and capabilities %v", resp, err, tc.want)
			}
			stream, err := client.Connect(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = stream.Close() }()
			if err = stream.Send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
				WorkspaceId: srv.WorkspaceID.String(), InstanceId: "instance",
				MinProtocolVersion: tc.low, ProtocolVersion: tc.high, Capabilities: tc.offer,
			}}}); err != nil {
				t.Fatal(err)
			}
			msg, err := stream.Receive()
			welcome := msg.GetWelcome()
			if err != nil || welcome.GetProtocolVersion() != linkVersion || !proto.Equal(welcome.GetIdentity(), resp.GetIdentity()) ||
				!slices.Equal(slices.Sorted(slices.Values(welcome.GetCapabilities())), tc.want) {
				t.Fatalf("Welcome = %v, %v; want the selection and identity from GetIdentity", welcome, err)
			}
		})
	}
}

func TestUnversionedFileCapabilityNeverDispatchesFiles(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"files", "pty", "exec_v1"}
	var starts atomic.Int32
	p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
		if cmd.GetSpawn() != nil {
			starts.Add(1)
		}
		return linkDefaultReply(cmd)
	}
	p.handshake(t, srv.WorkspaceID, "instance")
	welcome := p.next(t).GetWelcome()
	if !slices.Equal(welcome.GetCapabilities(), []string{"pty", "exec_v1"}) {
		t.Fatalf("negotiated %q, want only pty and exec_v1", welcome.GetCapabilities())
	}
	p.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)

	ctx := srv.Member(t.Context())
	ws, err := srv.API.Open(ctx, srv.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ws.Files().ReadFile(ctx, "target"); !errors.Is(err, public.ErrUnsupported) {
		t.Fatalf("read without files_v3: %v", err)
	}
	if err = ws.Files().WriteFile(ctx, "target", []byte("data"), 0o600); !errors.Is(err, public.ErrUnsupported) {
		t.Fatalf("write without files_v3: %v", err)
	}
	linkLaunchExecution(t, srv, srv.WorkspaceID)
	if starts.Load() != 1 {
		t.Fatalf("received %d PTY starts, want one", starts.Load())
	}
	if err = p.stream.Close(); err != nil {
		t.Fatal(err)
	}
	_ = p.requireEndedWithout(t, func(msg *linkv1.ConnectResponse) bool { return msg.GetFileRequest() != nil })
}

func TestIdentitySurvivesCredentialRotationAndMatchesTheWelcome(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	other := srv.NewWorkspace(t)
	first := linkGetIdentity(t, srv, srv.linkWorkspace)
	if first.GetInstallationId() == "" || first.GetTenantId() != iampub.FormatTenantID(srv.TenantID) || first.GetWorkspaceId() != srv.WorkspaceID.String() {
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
	if !proto.Equal(welcome.GetIdentity(), first) || welcome.GetProtocolVersion() != linkVersion || len(welcome.GetCapabilities()) != 0 {
		t.Fatalf("Welcome = %+v, want identity %+v and the protocol version", welcome, first)
	}
	p.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
}

func linkGetIdentity(t *testing.T, srv *linkServer, w linkWorkspace) *linkv1.Identity {
	t.Helper()
	resp, err := linkServiceClient(srv, w).GetIdentity(t.Context(), &linkv1.GetIdentityRequest{
		MinProtocolVersion: uint32(linkVersion), ProtocolVersion: linkVersion, Capabilities: nil,
	})
	if err != nil {
		t.Fatalf("GetIdentity: %v", err)
	}
	if resp.GetProtocolVersion() != linkVersion || len(resp.GetCapabilities()) != 0 {
		t.Fatalf("GetIdentity = %v, want %v with no optional capabilities", resp, linkVersion)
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
		MinProtocolVersion: uint32(linkVersion), ProtocolVersion: linkVersion,
	}}}); err != nil {
		t.Fatal(err)
	}
	if reply, e := stream.Receive(); e == nil || reply.GetWelcome() != nil {
		t.Fatalf("accepted invalid platform: %v %v", reply, e)
	}
	if rec := linkLaunchExecution(t, srv, srv.WorkspaceID); rec.BootSequence != old.Sequence || !rec.SpawnMayHaveBeenSent {
		t.Fatal(rec)
	}
	next := openLinkPeer(t, srv, srv.linkWorkspace)
	next.handshake(t, srv.WorkspaceID, "instance")
	if got := next.next(t).GetWelcome().GetStartSequence(); got != old.Sequence {
		t.Fatalf("valid run supplanted: %d -> %d", old.Sequence, got)
	}
}

func TestOutputRangeReplyReportsDataGapEOFAndOffline(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"pty", "exec_v1"}
	p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
		if read := cmd.GetReadOutput(); read != nil {
			switch read.GetOffset() {
			case 0:
				return linkOutputReply([]byte("ab"), 0, false)
			case 2:
				return linkOutputReply([]byte("ef"), 4, true)
			default:
				return linkStatusReply(linkv1.ReplyStatus_REPLY_STATUS_ERROR)
			}
		}
		return linkDefaultReply(cmd)
	}
	p.handshake(t, srv.WorkspaceID, "instance")
	welcome := p.next(t).GetWelcome()
	p.welcome = welcome
	p.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
	record := linkLaunchExecution(t, srv, srv.WorkspaceID)
	key := spi.ProcessKey{WorkspaceID: srv.WorkspaceID, ExecutionID: record.ID}

	out1, err := srv.API.ReadOutput(srv.Member(t.Context()), key, 0, 16)
	if err != nil || string(out1.Data) != "ab" || out1.Offset != 0 || out1.Lost != 0 || out1.EOF {
		t.Fatalf("first read = (%+v, %v)", out1, err)
	}
	out2, err := srv.API.ReadOutput(srv.Member(t.Context()), key, 2, 16)
	if err != nil || string(out2.Data) != "ef" || out2.Offset != 4 || out2.Lost != 2 || !out2.EOF {
		t.Fatalf("gap read = (%+v, %v)", out2, err)
	}
	srv.SetOffline(true)
	if _, err = srv.API.ReadOutput(srv.Member(t.Context()), key, 6, 16); err == nil {
		t.Fatal("offline read returned success")
	}
}
