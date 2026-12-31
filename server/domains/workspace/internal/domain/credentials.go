package domain

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// WorkspaceCredential identifies a binding, not a bearer credential.
type WorkspaceCredential struct {
	// ID is the credential typed identifier.
	ID CredentialID
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the only Workspace the credential may connect.
	WorkspaceID public.WorkspaceID
	// Environment is the deployment environment the credential was issued in.
	Environment string
	// CreatedBy identifies the actor that issued the credential.
	CreatedBy uuid.UUID
	// CreatedAt is the UTC issue time.
	CreatedAt time.Time
	// RevokedAt is the UTC revocation time, or nil while the credential is active.
	RevokedAt *time.Time
	// NativeSessionID is required. A nil or zero parent is invalid, never a fallback.
	NativeSessionID *uuid.UUID
}

// IsNativeBinding reports whether this credential is bound to a parent IAM native session.
func (c WorkspaceCredential) IsNativeBinding() bool {
	return c.NativeSessionID != nil && *c.NativeSessionID != uuid.Nil()
}
