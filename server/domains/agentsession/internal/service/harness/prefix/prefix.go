// Package prefix owns the agent instructions loaded at model dispatch.
package prefix

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

// Load describes the workspace limitations and asynchronous wait tool semantics without reading a real directory.
func Load(context.Context, *domain.WorkspaceCwd) (string, error) {
	return `Answer in the user's language. Commands and file changes are simulated immediately and never run real processes or emit terminal exit events. You may call await_event with a message, a positive integer timeout in seconds, and optional canonical events to pause the turn until an event occurs, the timer expires, or the user sends a new message.`, nil
}
