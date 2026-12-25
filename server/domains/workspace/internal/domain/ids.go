package domain

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type (
	terminalPrefix   struct{}
	credentialPrefix struct{}
)

// TerminalID is a machine-specific typed ID serialized as "trm_<base32>".
type TerminalID = typeid.ID[terminalPrefix]

// CredentialID is a typed ID serialized as "wcr_<base32>".
type CredentialID = typeid.ID[credentialPrefix]

func (terminalPrefix) Prefix() string { return "trm" }

func (credentialPrefix) Prefix() string { return "wcr" }

// NewTerminalID generates a provider-side Terminal ID.
func NewTerminalID() TerminalID { return typeid.NewV7[terminalPrefix]() }

// NewCredentialID generates a Workspace credential ID.
func NewCredentialID() CredentialID { return typeid.NewV7[credentialPrefix]() }

// ParseTerminalID parses a Terminal ID.
func ParseTerminalID(s string) (TerminalID, error) { return typeid.ParseStrict[terminalPrefix](s) }

// ParseCredentialID parses a Workspace credential ID.
func ParseCredentialID(s string) (CredentialID, error) {
	return typeid.ParseStrict[credentialPrefix](s)
}

// CredentialIDFromUUID wraps a UUID as a Workspace credential ID.
func CredentialIDFromUUID(u uuid.UUID) CredentialID { return typeid.FromUUID[credentialPrefix](u) }

// TerminalIDFromUUID wraps a UUID as a Terminal ID.
func TerminalIDFromUUID(u uuid.UUID) TerminalID { return typeid.FromUUID[terminalPrefix](u) }
