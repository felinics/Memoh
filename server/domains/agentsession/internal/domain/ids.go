package domain

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type commitPrefix struct{}

// CommitID identifies an individual row in agent_session_commits ("acmt_<base32>").
type CommitID = typeid.ID[commitPrefix]

func (commitPrefix) Prefix() string { return "acmt" }

// NewCommitID generates a new UUIDv7-backed CommitID.
func NewCommitID() CommitID { return typeid.NewV7[commitPrefix]() }

// ParseCommitID strictly parses a non-empty, non-zero "acmt_<base32>" string into a CommitID.
func ParseCommitID(s string) (CommitID, error) { return typeid.ParseStrict[commitPrefix](s) }

// CommitIDFromUUID wraps a stdlib uuid.UUID into a CommitID.
func CommitIDFromUUID(u uuid.UUID) CommitID { return typeid.FromUUID[commitPrefix](u) }

// NewToolInstanceID generates a new UUIDv7-backed tool invocation instance identifier.
func NewToolInstanceID() string { return uuid.NewV7().String() }
