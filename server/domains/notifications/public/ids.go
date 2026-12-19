// Package public exposes pure Go contracts, typed inbox template payloads, typed IDs,
// 4NF preference contracts, and error codes for the personal inbox notifications domain.
package public

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type (
	inboxItemPrefix struct{}

	// InboxItemID identifies a personal in-app inbox item ("ntfi_<base32>").
	InboxItemID = typeid.ID[inboxItemPrefix]
)

func (inboxItemPrefix) Prefix() string { return "ntfi" }

// NewInboxItemID generates a new UUIDv7-backed InboxItemID.
func NewInboxItemID() InboxItemID { return typeid.NewV7[inboxItemPrefix]() }

// ParseInboxItemID strictly parses a non-empty, non-zero "ntfi_<base32>" string into an InboxItemID.
func ParseInboxItemID(s string) (InboxItemID, error) { return typeid.ParseStrict[inboxItemPrefix](s) }

// InboxItemIDFromUUID wraps a stdlib uuid.UUID into an InboxItemID.
func InboxItemIDFromUUID(u uuid.UUID) InboxItemID { return typeid.FromUUID[inboxItemPrefix](u) }
