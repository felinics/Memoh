package public

import "github.com/felinics/memoh/v2/server/kernel/authctx"

// Tenant-scoped capabilities for chat and provider management.
const (
	// PermChatUse authorizes interactive customers to run turns and read their own conversations.
	PermChatUse authctx.Permission = "agentsession:chat:use"
	// PermProvidersRead authorizes reading and listing tenant-scoped LLM provider configurations.
	PermProvidersRead authctx.Permission = "llmrequests:providers:read"
	// PermProvidersWrite authorizes creating, updating, deleting, and probing tenant-scoped LLM providers.
	PermProvidersWrite authctx.Permission = "llmrequests:providers:write"
)
