package domain

import (
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

// WorkspaceCredential describes the credential a Workspace's daemon connects with. It never holds the token.
type WorkspaceCredential struct {
	// ID is the credential typed identifier.
	ID CredentialID
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID
	// WorkspaceID identifies the only Workspace the credential may connect.
	WorkspaceID public.WorkspaceID
	// TokenPrefix holds the leading token characters for display.
	TokenPrefix string
	// Environment is the deployment environment the credential was issued in.
	Environment string
	// CreatedBy identifies the actor that issued the credential.
	CreatedBy uuid.UUID
	// CreatedAt is the UTC issue time.
	CreatedAt time.Time
	// RevokedAt is the UTC revocation time, or nil while the credential is active.
	RevokedAt *time.Time
	// NativeSessionID identifies the parent IAM native session when this row is a native
	// session binding, or nil for legacy static machine credentials.
	NativeSessionID *uuid.UUID
}

// IssuedWorkspaceCredential carries the plaintext token, which is available only at issue time.
type IssuedWorkspaceCredential struct {
	// Credential holds the stored metadata.
	Credential WorkspaceCredential
	// Token is the plaintext secret.
	Token string `json:"-"`
}

// IsNativeBinding reports whether this credential is bound to a parent IAM native session.
func (c WorkspaceCredential) IsNativeBinding() bool {
	return c.NativeSessionID != nil && *c.NativeSessionID != uuid.Nil()
}
