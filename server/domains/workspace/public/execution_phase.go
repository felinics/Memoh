package public

import (
	"encoding/json/jsontext"
	"errors"
)

const (
	// ExecutionPhaseUnspecified is missing evidence, not a recorded loss.
	ExecutionPhaseUnspecified ExecutionPhase = iota
	// ExecutionPhaseRegistered records an attempt without evidence of dispatch.
	ExecutionPhaseRegistered
	// ExecutionPhaseStartUnconfirmed means the start may have been sent.
	ExecutionPhaseStartUnconfirmed
	// ExecutionPhaseRunning confirms startup, not continued liveness.
	ExecutionPhaseRunning
	// ExecutionPhaseFinished confirms an exit or a definite non-start.
	ExecutionPhaseFinished
	// ExecutionPhaseOutcomeUnknown may still be corrected by a confirmed result.
	ExecutionPhaseOutcomeUnknown
)

var errInvalidExecutionPhase = errors.New("workspace: invalid execution phase")

var executionPhaseNames = map[ExecutionPhase]string{
	ExecutionPhaseRegistered:       "registered",
	ExecutionPhaseStartUnconfirmed: "start_unconfirmed",
	ExecutionPhaseRunning:          "running",
	ExecutionPhaseFinished:         "finished",
	ExecutionPhaseOutcomeUnknown:   "outcome_unknown",
}

// ExecutionPhase describes an attempt independently of stop requests and output.
// Its numeric value does not order the strength of the evidence.
type ExecutionPhase uint8

// String returns the stable tool result spelling, or an empty string for an invalid phase.
func (p ExecutionPhase) String() string {
	return executionPhaseNames[p]
}

// MarshalText preserves the phase names used in tool results.
func (p ExecutionPhase) MarshalText() ([]byte, error) {
	name := p.String()
	if name == "" {
		return nil, errInvalidExecutionPhase
	}
	return []byte(name), nil
}

// UnmarshalText accepts only known phase names.
func (p *ExecutionPhase) UnmarshalText(text []byte) error {
	for phase, name := range executionPhaseNames {
		if name == string(text) {
			*p = phase
			return nil
		}
	}
	return errInvalidExecutionPhase
}

// UnmarshalJSON rejects explicit null, which would otherwise bypass UnmarshalText.
func (p *ExecutionPhase) UnmarshalJSON(data []byte) error {
	text, err := jsontext.AppendUnquote(nil, data)
	if err != nil {
		return errInvalidExecutionPhase
	}
	return p.UnmarshalText(text)
}
