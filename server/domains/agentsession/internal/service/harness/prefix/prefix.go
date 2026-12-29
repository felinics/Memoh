// Package prefix owns the in-memory project snapshot of one worker turn.
package prefix

import (
	"context"
	"sync"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const SystemPrompt = "You are Memoh, working directly with the user."

// Cache is shared by all state machines created for the same turn. An
// unavailable snapshot is a result too: only a new turn retries the scan.
type Cache struct {
	mu      sync.Mutex
	bound   domain.WorkspaceCwd
	source  string
	project *public.WorkspaceContext
	catalog *public.WorkspaceCatalog
}

type Probe func(context.Context, public.BindingRequest) (public.WorkspaceCapabilities, error)

func (c *Cache) Load(ctx context.Context, cwd *domain.WorkspaceCwd, binding public.BindingRequest, probe Probe) (domain.AgentContextPrefix, error) {
	view := domain.AgentContextPrefix{Cwd: *cwd}
	id, err := workspace.ParseWorkspaceID(cwd.EnvironmentID)
	if err != nil {
		return view, nil
	}
	binding.WorkspaceID = id
	c.mu.Lock()
	defer c.mu.Unlock()
	binding.IncludeContext = c.bound != *cwd
	caps, err := probe(ctx, binding)
	if ctx.Err() != nil {
		return view, ctx.Err()
	}
	if err != nil || caps.Directory != cwd.Path || caps.Source == "" {
		caps = public.WorkspaceCapabilities{}
	}
	if binding.IncludeContext {
		c.bound, c.source, c.project, c.catalog = *cwd, caps.Source, caps.Project, caps.Catalog
	}
	caps.Project, caps.Catalog = nil, nil
	if caps.Source == c.source && caps.CanPatch {
		caps.Project = c.project
	}
	if caps.Source == c.source {
		caps.Catalog = c.catalog
	}
	view.Workspace = caps
	return view, nil
}
