package agentsession

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestStartupEventPreflightCannotCertifyLateResults(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := 3 * time.Second
		for _, limit := range []time.Duration{time.Second, time.Minute} {
			parent, cancel := context.WithTimeout(t.Context(), limit)
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			start := time.Now()
			owner, err := NewAgentEventsMaintenance(nil, nil).RunStartupPreflight(parent, StartupEventPreflightOptions{
				Timeout: budget,
				Enabled: true,
				Logger:  logger,
				OpenEvents: func(ctx context.Context) (AgentEventsMaintenance, error) {
					<-ctx.Done()
					return AgentEventsMaintenance{}, errors.New("private-driver-detail")
				},
			})
			cancel()
			if owner || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != min(limit, budget) {
				t.Fatalf("parent %s, elapsed %s: %v", limit, time.Since(start), err)
			}
			if !strings.Contains(err.Error(), "open_events") || strings.Contains(logs.String()+err.Error(), "private-driver-detail") ||
				!strings.Contains(logs.String(), "result=timeout") || !strings.Contains(logs.String(), "stage_elapsed=") {
				t.Fatalf("missing or unsafe diagnostics: %v, %s", err, logs.String())
			}
		}
	})
}

func TestEventPreflightChecksDeadlineAfterFinalDiagnostic(t *testing.T) {
	t.Parallel()
	for _, result := range []error{nil, errors.New("private-driver-detail")} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
				ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
					if a.Key == "stage" {
						<-ctx.Done()
					}
					return a
				},
			}))
			p := eventPreflight{ctx: ctx, logger: logger, start: time.Now(), since: time.Now(), stage: "open_waits"}
			err := p.finish(result)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "open_waits") ||
				!strings.Contains(logs.String(), "result=timeout") || strings.Contains(logs.String()+err.Error(), "private-driver-detail") {
				t.Fatalf("late diagnostics lost the rejection stage: %v, %s", err, logs.String())
			}
		})
	}
}
