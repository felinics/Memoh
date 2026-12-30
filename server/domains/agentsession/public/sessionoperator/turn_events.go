package sessionoperator

import "time"

// TurnEvents holds the opaque lifecycle addresses visible to an owner.
type TurnEvents struct {
	// Current is the stop event ID for the open turn, if any.
	Current string `json:"current_turn_stopped_event_id,omitzero"`
	// Last is the most recent retained turn stop event ID, if available.
	Last string `json:"last_turn_stopped_event_id,omitzero"`
	// Next is the stop event ID for the next turn to open.
	Next string `json:"next_turn_stopped_event_id,omitzero"`
	// Completion is the session completion event ID, independent of turn stops.
	Completion string `json:"completion_event_id,omitzero"`
}

// EventPoll contains no private payload or execution data.
type EventPoll struct {
	// Status reports the wait outcome. Only "pending" requests another poll.
	Status string
	// EventID identifies the target that resolved the wait, if any.
	EventID string
	// OccurredAt is the event time, or nil if no occurrence was observed.
	OccurredAt *time.Time
}
