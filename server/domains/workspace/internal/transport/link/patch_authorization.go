package link

import (
	"context"

	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func validPatchDispatch(e agentsessionpublic.Invocation, access shared.ForwardAccess, r files.Request) bool {
	return e.Valid() && r.Action == files.ApplyPatch && len(r.Directories) == 1 &&
		access.ValidClientScope() && access.Revision == r.AccessRevision && access.Tenant == e.TenantID
}

func validContextRead(access shared.ForwardAccess, r files.Request) bool {
	return access.ValidClientScope() && access.Revision == r.AccessRevision && r.ValidContextRead()
}

func validToolRead(access shared.ForwardAccess, r files.Request) bool {
	return access.ValidClientScope() && access.Revision == r.AccessRevision && r.ValidToolRead()
}

// An incomplete connector request must not fall back to customer authority.
func (c *serverConn) fileOperation(ctx context.Context, r files.Request) *operation {
	if !r.ContextRead && !r.ToolRead && r.ClientPatch == nil && r.ClientAccess == (shared.ForwardAccess{}) {
		return c.operation(ctx, r.AccessRevision)
	}
	if c.entry == nil {
		return &operation{err: shared.Forbidden()}
	}
	if r.ContextRead {
		return c.readOnlyFileOperation(ctx, r, false)
	}
	if r.ToolRead {
		return c.readOnlyFileOperation(ctx, r, true)
	}
	if r.ClientPatch == nil {
		return &operation{err: shared.Forbidden()}
	}
	invocation := *r.ClientPatch
	return &operation{access: r.ClientAccess, route: c.entry.Route(), clientPatch: &invocation}
}

func (c *serverConn) readOnlyFileOperation(ctx context.Context, r files.Request, toolRead bool) *operation {
	if _, login := authctx.FromContext(ctx); login || r.ClientPatch != nil || r.ClientAccess.Tenant != c.entry.TenantID {
		return &operation{err: shared.Forbidden()}
	}
	if toolRead {
		if !validToolRead(r.ClientAccess, r) {
			return &operation{err: shared.Forbidden()}
		}
		return &operation{access: r.ClientAccess, route: c.entry.Route(), toolRead: true}
	}
	if !validContextRead(r.ClientAccess, r) {
		return &operation{err: shared.Forbidden()}
	}
	return &operation{access: r.ClientAccess, route: c.entry.Route(), contextRead: true}
}

// Run once under sendMu, never on capability probes or reply delivery.
func (c *serverConn) checkClientPatch(ctx context.Context, checker ClientChecks, op *operation) error {
	if op.file == nil || op.clientStart != nil || !op.execution.IsZero() ||
		!validPatchDispatch(*op.clientPatch, op.access, *op.file) || !c.matchesOperation(op) ||
		op.clientPatch.WorkspaceID != c.entry.WorkspaceID {
		return shared.Forbidden()
	}
	checkCtx, cancel := context.WithTimeout(ctx, credentialCheckTimeout)
	defer cancel()
	return checker.CheckClientPatch(checkCtx, *op.clientPatch, op.access, c.entry.WorkspaceID, *op.file, func(ctx context.Context) error {
		_, err := c.checkOperationTarget(ctx, op, true)
		return err
	})
}
