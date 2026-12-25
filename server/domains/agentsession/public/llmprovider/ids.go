// Package llmprovider defines model management, discovery and inference contracts.
package llmprovider

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type providerPrefix struct{}

// ProviderID uniquely identifies a tenant-scoped LLM provider configuration ("llmp_<base32>").
type ProviderID = typeid.ID[providerPrefix]

func (providerPrefix) Prefix() string { return "llmp" }

// NewProviderID allocates a fresh UUIDv7-backed ProviderID.
func NewProviderID() ProviderID { return typeid.NewV7[providerPrefix]() }

// ParseProviderID strictly parses a non-empty, non-zero "llmp_<base32>" string into a ProviderID.
func ParseProviderID(s string) (ProviderID, error) { return typeid.ParseStrict[providerPrefix](s) }

// ProviderIDFromUUID wraps a stdlib uuid.UUID into a ProviderID.
func ProviderIDFromUUID(u uuid.UUID) ProviderID { return typeid.FromUUID[providerPrefix](u) }
