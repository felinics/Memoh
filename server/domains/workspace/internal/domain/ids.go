package domain

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type (
	credentialPrefix struct{}
	pairingPrefix    struct{}
)

// ExecutionID identifies one attempt. It grants no access to the process.
type ExecutionID = public.ExecutionID

// CredentialID is a typed ID serialized as "wcr_<base32>".
type CredentialID = typeid.ID[credentialPrefix]

// PairingID is a typed ID serialized as "wpr_<base32>".
type PairingID = typeid.ID[pairingPrefix]

func (credentialPrefix) Prefix() string { return "wcr" }
func (pairingPrefix) Prefix() string    { return "wpr" }

// NewExecutionID generates an ID for a new attempt before dispatch.
func NewExecutionID() ExecutionID { return public.NewExecutionID() }

// NewCredentialID generates a Workspace credential ID.
func NewCredentialID() CredentialID { return typeid.NewV7[credentialPrefix]() }

// NewPairingID generates a Workspace pairing ID.
func NewPairingID() PairingID { return typeid.NewV7[pairingPrefix]() }

// ParseExecutionID requires a nonzero execution ID.
func ParseExecutionID(s string) (ExecutionID, error) { return public.ParseExecutionID(s) }

// ParseCredentialID parses a Workspace credential ID.
func ParseCredentialID(s string) (CredentialID, error) {
	return typeid.ParseStrict[credentialPrefix](s)
}

// ParsePairingID parses a Workspace pairing ID.
func ParsePairingID(s string) (PairingID, error) {
	return typeid.ParseStrict[pairingPrefix](s)
}

// CredentialIDFromUUID wraps a UUID as a Workspace credential ID.
func CredentialIDFromUUID(u uuid.UUID) CredentialID { return typeid.FromUUID[credentialPrefix](u) }

// PairingIDFromUUID wraps a UUID as a Workspace pairing ID.
func PairingIDFromUUID(u uuid.UUID) PairingID { return typeid.FromUUID[pairingPrefix](u) }

// ExecutionIDFromUUID restores an execution ID from storage.
func ExecutionIDFromUUID(id uuid.UUID) ExecutionID { return public.ExecutionIDFromUUID(id) }
