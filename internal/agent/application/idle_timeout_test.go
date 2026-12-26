package application

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/felinics/memoh/internal/agent/event"
	"github.com/felinics/memoh/internal/agent/runtime/native"
	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/schedule"
)

func TestIdleTimeoutPublishesStableResponseTimeoutCause(t *testing.T) {
	ctx, idle := withIdleTimeout(context.Background(), 10*time.Millisecond)
	defer idle.Stop()

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("idle timeout did not cancel context")
	}

	cause := context.Cause(ctx)
	if got := apperror.CodeOf(cause); got != apperror.CodeAgentResponseTimeout {
		t.Fatalf("timeout code = %q, want %q", got, apperror.CodeAgentResponseTimeout)
	}
	if private := apperror.CauseOf(cause); !errors.Is(private, context.DeadlineExceeded) {
		t.Fatalf("private cause = %v, want context deadline exceeded", private)
	}
}

func TestDefaultIdleTimeoutMatchesModelRequestWindow(t *testing.T) {
	if defaultIdleTimeout != 5*time.Minute {
		t.Fatalf("default idle timeout = %v, want 5m", defaultIdleTimeout)
	}
	_, idle := withIdleTimeout(context.Background())
	defer idle.Stop()
	if got := idle.currentTimeout(); got != 5*time.Minute {
		t.Fatalf("initial idle window = %v, want 5m", got)
	}
}

func TestIdleTimeoutCapsInitialWindow(t *testing.T) {
	ctx, idle := withIdleTimeout(context.Background(), time.Second, 20*time.Millisecond)
	defer idle.Stop()
	select {
	case <-ctx.Done():
		if !idle.DidFire() {
			t.Fatal("idle window ended without firing")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("initial idle window ignored the configured maximum")
	}
}

func TestServiceHTTPClientsHaveSeparateTimeoutOwnership(t *testing.T) {
	service := NewService(slog.New(slog.DiscardHandler), nil, nil, nil, nil, nil, nil, time.UTC, time.Minute)
	if service.streamHTTPClient.Timeout != 0 {
		t.Fatalf("stream client timeout = %v, want no whole-request deadline", service.streamHTTPClient.Timeout)
	}
	streamTransport, ok := service.streamHTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("stream transport = %T, want *http.Transport", service.streamHTTPClient.Transport)
	}
	if streamTransport.ResponseHeaderTimeout != 0 {
		t.Fatalf("stream response header timeout = %v, want application watchdog ownership", streamTransport.ResponseHeaderTimeout)
	}

	if service.nonStreamingHTTPClient.Timeout != 10*time.Minute {
		t.Fatalf("non-streaming client timeout = %v, want 10m", service.nonStreamingHTTPClient.Timeout)
	}
	nonStreamingTransport, ok := service.nonStreamingHTTPClient.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("non-streaming transport = %T, want *http.Transport", service.nonStreamingHTTPClient.Transport)
	}
	if nonStreamingTransport == streamTransport {
		t.Fatal("streaming and non-streaming clients share a mutable transport")
	}
	if nonStreamingTransport.ResponseHeaderTimeout != 30*time.Second {
		t.Fatalf("non-streaming response header timeout = %v, want 30s", nonStreamingTransport.ResponseHeaderTimeout)
	}
}

func TestScaleIdleTimeoutForEffort(t *testing.T) {
	t.Parallel()

	base := 90 * time.Second
	cases := []struct {
		effort string
		want   time.Duration
	}{
		{"", base},
		{"low", base},
		{"medium", 3 * time.Minute},
		{"high", 6 * time.Minute},
		{"xhigh", 9 * time.Minute},
		{"max", 12 * time.Minute},
	}
	for _, tc := range cases {
		if got := scaleIdleTimeoutForEffort(base, tc.effort); got != tc.want {
			t.Fatalf("effort %q = %v, want %v", tc.effort, got, tc.want)
		}
	}
}

func TestIdleTimeoutPhases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, idle := withIdleTimeout(t.Context(), time.Minute)
		defer idle.Stop()
		idle.Observe(native.StreamEvent{Type: native.EventToolCallStart, ToolCallID: "tool"})
		time.Sleep(2 * time.Minute)
		if ctx.Err() != nil {
			t.Fatal("model deadline interrupted a tool")
		}
		idle.Observe(native.StreamEvent{Type: native.EventToolCallEnd, ToolCallID: "tool"})
		time.Sleep(time.Minute)
		synctest.Wait()
		if !idle.DidFire() {
			t.Fatal("completed tool extended the next model window")
		}
	})
}

func TestIdleTimeoutWaitsForAllDecisions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, idle := withIdleTimeout(t.Context(), time.Minute)
		defer idle.Stop()
		for _, id := range []string{"a", "b"} {
			idle.Observe(native.StreamEvent{Type: native.EventToolCallStart, ToolCallID: id})
			idle.Observe(native.StreamEvent{Type: native.EventToolApprovalRequest, ToolCallID: id, ApprovalID: id, Status: "pending"})
		}
		time.Sleep(9 * time.Minute)
		idle.Observe(native.StreamEvent{Type: native.EventToolApprovalRequest, ToolCallID: "a", ApprovalID: "a", Status: "approved"})
		idle.Observe(native.StreamEvent{Type: native.EventToolCallEnd, ToolCallID: "a"})
		time.Sleep(2 * time.Minute)
		if ctx.Err() != nil {
			t.Fatal("remaining decision lost its wait")
		}
		idle.Observe(native.StreamEvent{Type: native.EventToolApprovalRequest, ToolCallID: "b", ApprovalID: "b", Status: "approved"})
		idle.Observe(native.StreamEvent{Type: native.EventToolCallEnd, ToolCallID: "b"})
		time.Sleep(time.Minute)
		synctest.Wait()
		if !idle.DidFire() {
			t.Fatal("model watchdog did not resume")
		}
	})
}

func TestIdleTimeoutParallelToolStillExpiresDuringDecision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, idle := withIdleTimeout(t.Context())
		defer idle.Stop()
		idle.Observe(native.StreamEvent{Type: native.EventToolCallStart, ToolCallID: "waiting"})
		idle.Observe(native.StreamEvent{Type: native.EventUserInputRequest, ToolCallID: "waiting", UserInputID: "q", Status: "pending"})
		idle.Observe(native.StreamEvent{Type: native.EventToolCallStart, ToolCallID: "stalled"})
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if apperror.CodeOf(context.Cause(ctx)) != apperror.CodeAgentToolTimeout {
			t.Fatalf("cause = %v", context.Cause(ctx))
		}
	})
}

func TestIdleTimeoutStopCannotBeRearmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, idle := withIdleTimeout(t.Context(), time.Second)
		idle.Stop()
		idle.Reset()
		time.Sleep(2 * time.Second)
		if ctx.Err() != nil {
			t.Fatal("stopped timer fired")
		}
	})
}

func TestIdleTimeoutPauseSuspendsUntilResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, idle := withIdleTimeout(t.Context(), time.Second)
		defer idle.Stop()
		idle.Pause()
		idle.Observe(native.StreamEvent{Type: native.EventProgress})
		time.Sleep(time.Minute)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("paused watchdog fired")
		}
		idle.Resume()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if !idle.DidFire() || apperror.CodeOf(context.Cause(ctx)) != apperror.CodeAgentResponseTimeout {
			t.Fatalf("resumed watchdog did not own the model window: %v", context.Cause(ctx))
		}
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, idle := withIdleTimeout(t.Context(), time.Second)
		idle.Pause()
		idle.Stop()
		idle.Resume()
		time.Sleep(2 * time.Second)
		if ctx.Err() != nil {
			t.Fatal("resume rearmed a stopped watchdog")
		}
	})
}

func TestScheduleBudgetHasDistinctCause(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(schedule.ErrExecutionTimeout)
	cause := agentAbortCause(ctx)
	if apperror.CodeOf(cause) != apperror.CodeScheduleExecutionTimeout {
		t.Fatalf("cause=%v", cause)
	}
	if snapshotFailureCode(false, cause) != apperror.CodeScheduleExecutionTimeout {
		t.Fatal("budget cause lost in terminal snapshot")
	}
}

// A command an agent left running in the background reports no progress of
// its own. While the agent keeps working — every model request it finishes is
// a runtime activity report — that silence is not a hang. Once the agent goes
// quiet too, the tool window applies as before.
func TestIdleTimeoutRuntimeActivityKeepsBackgroundCommands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, idle := withIdleTimeout(t.Context())
		defer idle.Stop()
		idle.Observe(native.StreamEvent{Type: native.EventToolCallStart, ToolCallID: "background"})
		activity := native.StreamEvent{Type: native.EventProgress, ProgressStatus: event.ProgressRuntimeActivity}
		for range 8 {
			time.Sleep(5 * time.Minute)
			idle.Observe(activity)
		}
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatalf("a working agent's background command timed out after 40 minutes: %v", context.Cause(ctx))
		}
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if apperror.CodeOf(context.Cause(ctx)) != apperror.CodeAgentToolTimeout {
			t.Fatalf("cause = %v, want a tool timeout once the agent is quiet", context.Cause(ctx))
		}
	})
}

// Tool output is not agent activity: a command that keeps printing does not
// keep a silent parallel tool from timing out.
func TestIdleTimeoutToolOutputIsNotAgentActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, idle := withIdleTimeout(t.Context())
		defer idle.Stop()
		idle.Observe(native.StreamEvent{Type: native.EventToolCallStart, ToolCallID: "server"})
		idle.Observe(native.StreamEvent{Type: native.EventToolCallStart, ToolCallID: "stalled"})
		for range 4 {
			time.Sleep(5 * time.Minute)
			idle.Observe(native.StreamEvent{Type: native.EventToolCallProgress, ToolCallID: "server", Progress: "log line"})
		}
		synctest.Wait()
		if apperror.CodeOf(context.Cause(ctx)) != apperror.CodeAgentToolTimeout {
			t.Fatalf("cause = %v, want the silent tool to time out", context.Cause(ctx))
		}
	})
}

func TestCodexCompactionReturnsToModelWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, idle := withIdleTimeout(t.Context(), time.Minute, 4*time.Minute)
		defer idle.Stop()
		for range 2 {
			idle.observeRuntime("codex", event.StreamEvent{Type: event.RuntimeStatus, Code: "compacting"})
			time.Sleep(3*time.Minute + 30*time.Second)
			synctest.Wait()
			if ctx.Err() != nil {
				t.Fatalf("premature timeout while compacting: %v", context.Cause(ctx))
			}
			idle.observeRuntime("codex", event.StreamEvent{Type: event.RuntimeStatus})
			time.Sleep(45 * time.Second)
			synctest.Wait()
			if ctx.Err() != nil {
				t.Fatalf("old deadline interrupted the next request: %v", context.Cause(ctx))
			}
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if got := apperror.CodeOf(context.Cause(ctx)); got != apperror.CodeAgentResponseTimeout {
			t.Fatalf("ordinary model timeout = %q", got)
		}
	})
}

func TestCodexCompactionRespectsOtherDeadlines(t *testing.T) {
	start := event.StreamEvent{Type: event.RuntimeStatus, Code: "compacting"}
	t.Run("user stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			parent, stop := context.WithCancel(t.Context())
			ctx, idle := withIdleTimeout(parent)
			defer idle.Stop()
			idle.observeRuntime("codex", start)
			stop()
			if ctx.Err() != context.Canceled || idle.DidFire() {
				t.Fatal("compaction blocked the user stop")
			}
		})
	})
	t.Run("parallel tool", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, idle := withIdleTimeout(t.Context())
			defer idle.Stop()
			idle.Observe(event.StreamEvent{Type: event.ToolCallStart, ToolCallID: "tool"})
			time.Sleep(4 * time.Minute)
			idle.observeRuntime("codex", start)
			time.Sleep(11 * time.Minute)
			synctest.Wait()
			if got := apperror.CodeOf(context.Cause(ctx)); got != apperror.CodeAgentToolTimeout {
				t.Fatalf("tool deadline lost to compaction: %q", got)
			}
		})
	})
	t.Run("other runtime", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, idle := withIdleTimeout(t.Context())
			defer idle.Stop()
			idle.observeRuntime("claude-code", start)
			time.Sleep(5 * time.Minute)
			synctest.Wait()
			if got := apperror.CodeOf(context.Cause(ctx)); got != apperror.CodeAgentResponseTimeout {
				t.Fatalf("changed another runtime's timeout: %q", got)
			}
		})
	})
}
