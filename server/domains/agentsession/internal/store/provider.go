package store

import (
	"time"
	"uuid"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// ProviderRecord represents a persisted public.llm_providers row including its encrypted secret envelope.
// Used exclusively for write mutations and credential-bearing execution resolution.
type ProviderRecord struct {
	ID               llm.ProviderID
	TenantID         uuid.UUID
	DisplayName      string
	Protocol         llm.Protocol
	ConfigJSON       []byte
	ModelsJSON       []byte
	AuthMode         llm.AuthMode
	SecretCiphertext []byte
	SecretHint       string
	Enabled          bool
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// ProviderView represents a safe read/management projection of public.llm_providers omitting secret_ciphertext.
type ProviderView struct {
	ID          llm.ProviderID
	TenantID    uuid.UUID
	DisplayName string
	Protocol    llm.Protocol
	ConfigJSON  []byte
	ModelsJSON  []byte
	AuthMode    llm.AuthMode
	HasSecret   bool
	SecretHint  string
	Enabled     bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// ProviderListQuery describes a keyset-paginated tenant-scoped provider list query.
type ProviderListQuery struct {
	TenantID  uuid.UUID
	Protocol  llm.Protocol
	Enabled   *bool
	CursorTS  *time.Time
	CursorID  *uuid.UUID
	Backward  bool
	PageLimit int32
}
