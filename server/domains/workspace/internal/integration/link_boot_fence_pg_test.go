package integration_test

import (
	"errors"
	"sync/atomic"
	"testing"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
)

func TestMachineInputBetweenAllocationAndHello(t *testing.T) {
	for _, path := range []string{"local", "forwarded"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			var original *linkPeer
			var effects atomic.Int32
			srv, caller, rpc := remoteOperations(t, func(p *linkPeer) {
				original = p
				p.capabilities = []string{"pty", "exec_v1"}
				p.answer = func(cmd *linkv1.Command) *linkv1.CommandReply {
					if cmd.GetWriteStdin() != nil {
						effects.Add(1)
					}
					return linkDefaultReply(cmd)
				}
			})
			if path == "local" {
				caller = srv.Receiver.Executions
			}
			ctx := srv.Member(t.Context())
			term, err := srv.API.Launch(ctx, srv.Attempt("sh"))
			if err != nil {
				t.Fatal(err)
			}
			key := spi.ProcessKey{WorkspaceID: srv.WorkspaceID, ExecutionID: term.ID}

			// Welcome proves the allocation committed. Neither new connection
			// sends Hello until after the write, so the published route stays put.
			srv.StartAnotherHolder(t)
			if _, boot := linkNewRun(t, srv, "run"); boot != term.BootSequence {
				t.Fatalf("reconnect changed boot from %d to %d", term.BootSequence, boot)
			}
			if err = caller.SendInput(ctx, key, []byte("first"), false); err != nil || effects.Load() != 1 {
				t.Fatalf("unfinished reconnect displaced input: effects=%d err=%v", effects.Load(), err)
			}

			next, boot := linkNewRunAnswering(t, srv, "replacement", func(cmd *linkv1.Command) *linkv1.CommandReply {
				if cmd.GetReadOutput() == nil || cmd.GetExecutionId() != term.ID.String() {
					t.Error("unexpected operation on replacement")
				}
				return linkOutputReply([]byte("tail"), 0, true)
			})
			if boot <= term.BootSequence {
				t.Fatal("a different instance did not receive a later boot")
			}
			before := rpc.calls
			writeErr := caller.SendInput(ctx, key, []byte("late"), false)
			if !errors.Is(writeErr, public.ErrOutcomeUnknown) {
				t.Errorf("expected unknown input outcome: write=%v", writeErr)
			}
			if path == "local" && !errors.Is(writeErr, public.ErrWorkspaceRestarted) {
				t.Errorf("local holder missed the restart: write=%v", writeErr)
			}
			if path == "forwarded" && rpc.calls-before != 1 {
				t.Fatalf("expected one attempt at the original holder, got %d", rpc.calls-before)
			}
			if got := effects.Load(); got != 1 {
				t.Fatalf("old daemon received %d extra input commands", got-1)
			}
			if info, e := caller.GetProcess(ctx, key); e != nil || info.Outcome != nil {
				t.Fatal("allocation alone must not settle the execution", e)
			}

			original.finishAndWait(t, srv, srv.WorkspaceID, exitReport(term.ID.String(), 0, 4))
			next.hello(t, boot)
			waitForConnectionRoute(t, srv, srv.WorkspaceID)
			out, err := srv.API.ReadOutput(ctx, key, 0, 4)
			if !errors.Is(err, public.ErrWorkspaceRestarted) || len(out.Data) != 0 {
				t.Fatalf("output after replacement boot = (%+v, %v), want ErrWorkspaceRestarted", out, err)
			}
		})
	}
}
