package sessionoperator

import "uuid"

// OpeningConversationID maps a canonical opening message UUID to the same
// independent conversation on every CLI invocation. Invalid IDs return nil.
// The service still scopes the conversation by tenant and member and admits
// the initial input only at turn clock zero.
func OpeningConversationID(messageID string) uuid.UUID {
	id, err := uuid.Parse(messageID)
	if err != nil || id == uuid.Nil() || id.String() != messageID {
		return uuid.Nil()
	}
	// Add the root domain tag bytewise to the random tail. Each byte
	// wraps independently, preserving the UUIDv7 time, version and variant.
	// Skip zero in the permutation so every nonzero message has a distinct
	// nonzero conversation, even for UUIDs without version bits.
	const tag = "root:v1"
	tail := id[len(id)-len(tag):]
	for i := range tail {
		tail[i] += tag[i]
	}
	if id == uuid.Nil() {
		copy(tail, tag)
	}
	return id
}
