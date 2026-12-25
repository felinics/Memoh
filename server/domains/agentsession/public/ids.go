// Package public defines shared session identifiers, permissions, errors and history positions.
package public

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type sessionPrefix struct{}

// SessionID identifies an agent session ("asess_<base32>").
type SessionID = typeid.ID[sessionPrefix]

// CommitPos identifies a record within an ordered group in the session history.
type CommitPos struct {
	// CommitIndex is the 1-based monotonic commit group index.
	CommitIndex int64
	// PartIndex is the 0-based ordering index within CommitIndex.
	PartIndex int32
}

func (sessionPrefix) Prefix() string { return "asess" }

// NewSessionID generates a new UUIDv7-backed SessionID.
func NewSessionID() SessionID { return typeid.NewV7[sessionPrefix]() }

// ParseSessionID strictly parses a non-empty, non-zero "asess_<base32>" string into a SessionID.
func ParseSessionID(s string) (SessionID, error) { return typeid.ParseStrict[sessionPrefix](s) }

// SessionIDFromUUID wraps a stdlib uuid.UUID into a SessionID.
func SessionIDFromUUID(u uuid.UUID) SessionID { return typeid.FromUUID[sessionPrefix](u) }

// After compares two positions in the same session, including parts of one group.
func (p CommitPos) After(other CommitPos) bool {
	return p.CommitIndex > other.CommitIndex || (p.CommitIndex == other.CommitIndex && p.PartIndex > other.PartIndex)
}
