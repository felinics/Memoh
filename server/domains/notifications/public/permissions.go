package public

import "github.com/felinics/memoh/v2/server/kernel/authctx"

// Customer account-scoped capabilities enforced on NotificationService ConnectRPC procedures.
const (
	// PermInboxRead authorizes reading personal inbox unread counts, items, and notification preferences.
	PermInboxRead authctx.Permission = "notifications:inbox:read"
	// PermInboxWrite authorizes mutating personal inbox read state, deletions, and notification preferences.
	PermInboxWrite authctx.Permission = "notifications:inbox:write"
)
