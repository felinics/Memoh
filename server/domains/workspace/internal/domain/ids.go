package domain

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type (
	credentialPrefix struct{}
	pairingPrefix    struct{}
	enrollmentPrefix struct{}
)

// ExecutionID identifies one attempt. It grants no access to the process.
type ExecutionID = public.ExecutionID

// CredentialID is a typed ID serialized as "wcr_<base32>".
type CredentialID = typeid.ID[credentialPrefix]

// PairingID is a typed ID serialized as "wpr_<base32>".
type PairingID = typeid.ID[pairingPrefix]

// EnrollmentID is a typed ID serialized as "wen_<base32>".
type EnrollmentID = typeid.ID[enrollmentPrefix]

func (credentialPrefix) Prefix() string { return "wcr" }
func (pairingPrefix) Prefix() string    { return "wpr" }
func (enrollmentPrefix) Prefix() string { return "wen" }

// NewExecutionID generates an ID for a new attempt before dispatch.
func NewExecutionID() ExecutionID { return public.NewExecutionID() }

// NewCredentialID generates a Workspace credential ID.
func NewCredentialID() CredentialID { return typeid.NewV7[credentialPrefix]() }

// NewPairingID generates a Workspace pairing ID.
func NewPairingID() PairingID { return typeid.NewV7[pairingPrefix]() }

// NewEnrollmentID generates a Workspace enrollment ID.
func NewEnrollmentID() EnrollmentID { return typeid.NewV7[enrollmentPrefix]() }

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

// ParseEnrollmentID parses a Workspace enrollment ID.
func ParseEnrollmentID(s string) (EnrollmentID, error) {
	return typeid.ParseStrict[enrollmentPrefix](s)
}

// CredentialIDFromUUID wraps a UUID as a Workspace credential ID.
func CredentialIDFromUUID(u uuid.UUID) CredentialID { return typeid.FromUUID[credentialPrefix](u) }

// PairingIDFromUUID wraps a UUID as a Workspace pairing ID.
func PairingIDFromUUID(u uuid.UUID) PairingID { return typeid.FromUUID[pairingPrefix](u) }

// EnrollmentIDFromUUID wraps a UUID as a Workspace enrollment ID.
func EnrollmentIDFromUUID(u uuid.UUID) EnrollmentID { return typeid.FromUUID[enrollmentPrefix](u) }

// ExecutionIDFromUUID restores an execution ID from storage.
func ExecutionIDFromUUID(id uuid.UUID) ExecutionID { return public.ExecutionIDFromUUID(id) }
