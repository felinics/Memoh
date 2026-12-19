package public

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type itemPrefix struct{}

// ItemID is a compile-time typed ID serialized externally as "tpl_<base32>".
type ItemID = typeid.ID[itemPrefix]

func (itemPrefix) Prefix() string { return "tpl" }

// NewItemID generates a new UUIDv7-backed ItemID.
func NewItemID() ItemID {
	return typeid.NewV7[itemPrefix]()
}

// ParseItemID strictly parses a non-empty, non-zero "tpl_<base32>" string into an ItemID.
func ParseItemID(s string) (ItemID, error) {
	return typeid.ParseStrict[itemPrefix](s)
}

// ItemIDFromUUID wraps a raw stdlib uuid.UUID as an ItemID.
func ItemIDFromUUID(u uuid.UUID) ItemID {
	return typeid.FromUUID[itemPrefix](u)
}
