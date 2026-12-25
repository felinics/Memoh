// Package prefix owns the agent instructions loaded at model dispatch.
package prefix

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
)

// Load describes the workspace limitations without reading a real directory.
func Load(context.Context, *domain.WorkspaceCwd) (string, error) {
	return `Answer in the user's language. Commands, file changes and event waits are simulated and return immediately. Never claim that commands ran, files changed, events occurred or a simulated wait elapsed.`, nil
}
