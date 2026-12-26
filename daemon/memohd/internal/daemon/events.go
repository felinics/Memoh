package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// reasonUnreadable marks an event this daemon cannot decode.
const reasonUnreadable = "unreadable"

// eventSender pushes pending events, oldest first. An event the server puts
// off waits on its own: it holds back later events of its terminal, which
// must arrive in order, and no others.
type eventSender struct {
	d        *Daemon
	deferred map[string]*deferral
}

type deferral struct {
	backoff *backoff
	until   time.Time
}

// sendEvents pushes pending events whenever a connection is adopted, an
// event is queued, or a deferred event is due.
func (d *Daemon) sendEvents(ctx context.Context) {
	s := &eventSender{d: d, deferred: make(map[string]*deferral)}
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.eventsChanged:
		case <-timer.C:
		}
		conn := d.currentConn()
		if conn == nil {
			continue
		}
		wait, err := s.pushPending(ctx, conn)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			d.log.WarnContext(ctx, "final events not delivered", slog.Any("error", err))
			wait = d.cfg.RedialDelay
		}
		if wait > 0 {
			timer.Reset(wait)
		}
	}
}

// pushPending offers every event that is due. It returns the time until the
// next deferred event is due, or zero if there is none.
func (s *eventSender) pushPending(ctx context.Context, conn upstream.Conn) (time.Duration, error) {
	var next time.Time
	held := make(map[string]bool)
	err := s.d.cfg.Store.VisitPending(ctx, func(ev store.Event) error {
		if held[ev.TerminalID] {
			return nil
		}
		wait := s.deferred[ev.EventID]
		if wait == nil || !time.Now().Before(wait.until) {
			delivered, err := s.push(ctx, conn, ev)
			if err != nil {
				return err
			}
			if delivered {
				return nil
			}
			wait = s.deferred[ev.EventID]
		}
		held[ev.TerminalID] = true
		if wait != nil && (next.IsZero() || wait.until.Before(next)) {
			next = wait.until
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if next.IsZero() {
		return 0, nil
	}
	return max(time.Until(next), time.Millisecond), nil
}

// push offers one event and reports whether the server stored it. An event
// that was not stored is quarantined or deferred. It returns an error only if
// the connection or the local store failed.
func (s *eventSender) push(ctx context.Context, conn upstream.Conn, ev store.Event) (bool, error) {
	payload, err := decodeEvent(ev)
	if err != nil {
		return false, s.quarantine(ctx, ev, reasonUnreadable, err)
	}
	pushCtx, cancel := context.WithTimeout(ctx, s.d.cfg.AnswerTimeout)
	defer cancel()
	err = conn.PushEvent(pushCtx, payload)
	if err == nil {
		delete(s.deferred, ev.EventID)
		// An output registered on an earlier run still needs its ACK time
		// when this run has disabled local cleanup.
		return true, s.d.cfg.Store.AcknowledgeOutput(ctx, ev.EventID, time.Now())
	}
	if rejected, ok := errors.AsType[*upstream.RejectedError](err); ok {
		return false, s.quarantine(ctx, ev, string(rejected.Reason), err)
	}
	if !errors.Is(err, upstream.ErrRetry) && (pushCtx.Err() == nil || ctx.Err() != nil) {
		return false, err
	}
	wait := s.deferred[ev.EventID]
	if wait == nil {
		wait = &deferral{backoff: s.d.newBackoff()}
		s.deferred[ev.EventID] = wait
	}
	wait.until = time.Now().Add(wait.backoff.next())
	s.d.log.WarnContext(ctx, "final event will be sent again",
		slog.String("event_id", ev.EventID), slog.String("terminal_id", ev.TerminalID), slog.Any("error", err))
	return false, nil
}

// quarantine keeps an event that must not be sent again. Nothing about the
// terminal is deleted: the event is the only record of its result.
func (s *eventSender) quarantine(ctx context.Context, ev store.Event, reason string, cause error) error {
	if err := s.d.cfg.Store.Quarantine(ctx, ev.EventID, reason); err != nil {
		return err
	}
	delete(s.deferred, ev.EventID)
	level := slog.LevelError
	if reason == string(upstream.RejectConflict) {
		// The server may already hold a different terminal outcome.
		level = slog.LevelWarn
	}
	s.d.log.Log(ctx, level, "final event quarantined; its result is kept locally and was not stored by the server",
		slog.String("event_id", ev.EventID), slog.String("terminal_id", ev.TerminalID), slog.String("reason", reason), slog.Any("error", cause))
	return nil
}
