//go:build linux || darwin

package connect_test

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

func TestHelloAndHeartbeatCarryLiveExecutionIDs(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	peer, dialer := startPTYPeer(ctx, t, peerVersion)
	ready := make(chan struct{})
	dialer.OnReady = func() { close(ready) }
	if _, err := dialer.Identify(ctx); err != nil {
		t.Fatal(err)
	}
	conn, err := dialer.Dial(ctx, "instance")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	var stage atomic.Int32
	conn.SetLiveSource(func() []string {
		if stage.Load() == 0 {
			return []string{ptyID}
		}
		return nil
	})
	if err = conn.SendHello(ctx, upstream.Hello{StartSeq: conn.StartSeq(), Live: []string{ptyID}}); err != nil {
		t.Fatal(err)
	}
	link := <-peer.ready
	select {
	case msg := <-link.incoming:
		hb := msg.GetHeartbeat()
		if hb == nil || !slices.Equal(hb.GetLiveExecutionIds(), []string{ptyID}) {
			t.Fatalf("first heartbeat = %+v, want live [%s]", hb, ptyID)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	stage.Store(1)
	select {
	case <-ready:
		t.Fatal("Hello without a heartbeat reply reported the connection as ready")
	default:
	}
	if err = link.stream.Send(&linkv1.ConnectResponse{Body: &linkv1.ConnectResponse_Heartbeat{Heartbeat: &linkv1.Heartbeat{}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ready:
	case <-ctx.Done():
		t.Fatal("the first heartbeat reply did not confirm the connection")
	}
	select {
	case msg := <-link.incoming:
		hb := msg.GetHeartbeat()
		if hb == nil || len(hb.GetLiveExecutionIds()) != 0 {
			t.Fatalf("second heartbeat = %+v, want empty live IDs", hb)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestSendEventEncodesSingleStdoutOffsetWithoutWaitingForAck(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	peer, dialer := startPTYPeer(ctx, t, peerVersion)
	if _, err := dialer.Identify(ctx); err != nil {
		t.Fatal(err)
	}
	conn, err := dialer.Dial(ctx, "instance")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err = conn.SendHello(ctx, upstream.Hello{StartSeq: conn.StartSeq()}); err != nil {
		t.Fatal(err)
	}
	link := <-peer.ready
	want := upstream.Event{
		ID:          "evt_once",
		ExecutionID: ptyID,
		Result: upstream.Result{
			Kind:     upstream.ResultExit,
			ExitCode: 42,
			Signal:   "SIGTERM",
			Output:   &upstream.OutputEnd{Stdout: 128, Incomplete: true},
		},
	}
	if err := conn.SendEvent(ctx, want); err != nil {
		t.Fatalf("SendEvent: %v", err)
	}
	for {
		select {
		case msg := <-link.incoming:
			ev := msg.GetEvent()
			if ev == nil {
				continue
			}
			if ev.GetEventId() != want.ID || ev.GetExecutionId() != ptyID ||
				ev.GetResult() != linkv1.ResultKind_RESULT_KIND_EXIT ||
				ev.GetExitCode() != 42 || ev.GetSignal() != "SIGTERM" ||
				ev.StdoutOffset == nil || ev.GetStdoutOffset() != 128 || !ev.GetOutputMayBeIncomplete() {
				t.Fatalf("unexpected wire FinalEvent: %+v", ev)
			}
			return
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestSendHelloRejectsMoreThanMaxLiveExecutions(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, dialer := startPTYPeer(ctx, t, peerVersion)
	if _, err := dialer.Identify(ctx); err != nil {
		t.Fatal(err)
	}
	conn, err := dialer.Dial(ctx, "instance")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	tooMany := make([]string, upstream.MaxLiveExecutions+1)
	if err = conn.SendHello(ctx, upstream.Hello{StartSeq: conn.StartSeq(), Live: tooMany}); err == nil {
		t.Fatal("accepted > 512 live executions in Hello")
	}
}
