package domain

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type (
	credentialPrefix struct{}
	enrollmentPrefix struct{}
)

// ExecutionID identifies one attempt. It grants no access to the process.
type ExecutionID = public.ExecutionID

// CredentialID is a typed ID serialized as "wcr_<base32>".
type CredentialID = typeid.ID[credentialPrefix]

// EnrollmentID is a typed ID serialized as "wen_<base32>".
type EnrollmentID = typeid.ID[enrollmentPrefix]

func (credentialPrefix) Prefix() string { return "wcr" }
func (enrollmentPrefix) Prefix() string { return "wen" }

// NewExecutionID generates an ID for a new attempt before dispatch.
func NewExecutionID() ExecutionID { return public.NewExecutionID() }

// NewCredentialID generates a Workspace credential ID.
func NewCredentialID() CredentialID { return typeid.NewV7[credentialPrefix]() }

// NewEnrollmentID generates a Workspace enrollment ID.
func NewEnrollmentID() EnrollmentID { return typeid.NewV7[enrollmentPrefix]() }

// ParseExecutionID requires a nonzero execution ID.
func ParseExecutionID(s string) (ExecutionID, error) { return public.ParseExecutionID(s) }

// ParseCredentialID parses a Workspace credential ID.
func ParseCredentialID(s string) (CredentialID, error) {
	return typeid.ParseStrict[credentialPrefix](s)
}

// ParseEnrollmentID parses a Workspace enrollment ID.
func ParseEnrollmentID(s string) (EnrollmentID, error) {
	return typeid.ParseStrict[enrollmentPrefix](s)
}

// CredentialIDFromUUID wraps a UUID as a Workspace credential ID.
func CredentialIDFromUUID(u uuid.UUID) CredentialID { return typeid.FromUUID[credentialPrefix](u) }

// EnrollmentIDFromUUID wraps a UUID as a Workspace enrollment ID.
func EnrollmentIDFromUUID(u uuid.UUID) EnrollmentID { return typeid.FromUUID[enrollmentPrefix](u) }

// ExecutionIDFromUUID restores an execution ID from storage.
func ExecutionIDFromUUID(id uuid.UUID) ExecutionID { return public.ExecutionIDFromUUID(id) }
