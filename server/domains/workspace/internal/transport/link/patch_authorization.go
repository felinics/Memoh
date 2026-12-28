package link

import (
	"context"

	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	files "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
)

func validPatchDispatch(e agentsessionpublic.Invocation, access shared.ForwardAccess, r files.Request) bool {
	return e.Valid() && r.Action == files.ApplyPatch && len(r.Directories) == 1 &&
		access.ValidClientScope() && access.Revision == r.AccessRevision && access.Tenant == e.TenantID
}

// An incomplete connector request must not fall back to customer authority.
func (c *serverConn) fileOperation(ctx context.Context, r files.Request) *operation {
	if r.ClientPatch == nil && r.ClientAccess == (shared.ForwardAccess{}) {
		return c.operation(ctx, r.AccessRevision)
	}
	if c.entry == nil || r.ClientPatch == nil {
		return &operation{err: shared.Forbidden()}
	}
	invocation := *r.ClientPatch
	return &operation{access: r.ClientAccess, route: c.entry.Route(), clientPatch: &invocation}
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
