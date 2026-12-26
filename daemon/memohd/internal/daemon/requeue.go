package daemon

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"math"
	"strings"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/store"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/terminal"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/upstream"
)

// ErrInvalidEvent never includes data from a damaged local record.
var ErrInvalidEvent = errors.New("invalid final event; kept in quarantine")

// ValidateQuarantinedEvent accepts only complete events in the daemon's
// own storage format. Never discard unknown fields or invent missing values.
func ValidateQuarantinedEvent(ev store.Event) error {
	_, err := decodeEvent(ev)
	return err
}

// Both delivery and requeue must preserve the original event. Decoding a
// missing exit code as zero, for example, would report a successful command.
func decodeEvent(ev store.Event) (upstream.Event, error) {
	var event upstream.Event
	if err := json.Unmarshal(ev.Payload, &event); err != nil {
		return upstream.Event{}, ErrInvalidEvent
	}
	if event.ID == "" || event.ID != ev.EventID || event.TerminalID != ev.TerminalID || terminal.ValidateID(event.TerminalID) != nil {
		return upstream.Event{}, ErrInvalidEvent
	}
	if out := event.Result.Output; out != nil && (out.Stdout < 0 || out.Stderr < 0) {
		return upstream.Event{}, ErrInvalidEvent
	}
	if !validLocalResult(event.Result) {
		return upstream.Event{}, ErrInvalidEvent
	}
	encoded, err := json.Marshal(event)
	if err != nil || !bytes.Equal(encoded, ev.Payload) {
		return upstream.Event{}, ErrInvalidEvent
	}
	return event, nil
}

func validLocalResult(r upstream.Result) bool {
	if r.Kind != upstream.ResultExit && (r.Signal != "" || r.ExitCode != 0) {
		return false
	}
	if r.Kind != upstream.ResultStartFailed && r.StartFailure != nil {
		return false
	}
	switch r.Kind {
	case upstream.ResultExit:
		return r.ExitCode >= math.MinInt32 && r.ExitCode <= math.MaxInt32 && !strings.ContainsRune(r.Signal, 0)
	case upstream.ResultKill, upstream.ResultTimeout, upstream.ResultDied:
		return true
	case upstream.ResultCanceled:
		return r.Output == nil
	case upstream.ResultStartFailed:
		return r.Output == nil && validLocalFailure(r.StartFailure)
	default:
		return false
	}
}

func validLocalFailure(f *upstream.StartFailure) bool {
	if f == nil || strings.ContainsRune(f.Message, 0) {
		return false
	}
	switch f.Reason {
	case upstream.FailureProgramNotFound, upstream.FailurePermissionDenied, upstream.FailureWorkDirNotFound, upstream.FailureOther:
		return true
	default:
		return false
	}
}
