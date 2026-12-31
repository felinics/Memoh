package store

import (
	"time"
	"uuid"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// ProviderRecord represents a persisted public.llm_providers row including its encrypted secret envelope.
// Used exclusively for write mutations and credential-bearing execution resolution.
type ProviderRecord struct {
	ID                 llm.ProviderID
	TenantID           uuid.UUID
	OwnerScope         llm.OwnerScope
	OwnerUserID        *uuid.UUID
	DisplayName        string
	Protocol           llm.Protocol
	ConfigJSON         []byte
	ModelsJSON         []byte
	ModelReferenceJSON []byte
	ExtraModelIDsJSON  []byte
	ModelOverridesJSON []byte
	AuthMode           llm.AuthMode
	SecretCiphertext   []byte
	SecretHint         string
	Enabled            bool
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// ProviderView represents a safe read/management projection of public.llm_providers omitting secret_ciphertext.
type ProviderView struct {
	ID                 llm.ProviderID
	TenantID           uuid.UUID
	OwnerScope         llm.OwnerScope
	OwnerUserID        *uuid.UUID
	DisplayName        string
	Protocol           llm.Protocol
	ConfigJSON         []byte
	ModelsJSON         []byte
	ModelReferenceJSON []byte
	ExtraModelIDsJSON  []byte
	ModelOverridesJSON []byte
	AuthMode           llm.AuthMode
	SecretHint         string
	Enabled            bool
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// ProviderListQuery describes a keyset-paginated tenant-scoped provider list query.
type ProviderListQuery struct {
	TenantID   uuid.UUID
	Protocol   llm.Protocol
	OwnerScope llm.OwnerScope
	Enabled    *bool
	CursorTS   *time.Time
	CursorID   *uuid.UUID
	Backward   bool
	PageLimit  int32
}

// ProviderUsageSummary holds aggregated session telemetry for one provider.
type ProviderUsageSummary struct {
	RequestCount        int64
	InputTokens         int64
	OutputTokens        int64
	CachedTokens        int64
	CacheCreationTokens int64
	ReasoningTokens     int64
	TotalTokens         int64
	LastUsedAt          *time.Time
}
