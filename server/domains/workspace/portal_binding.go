package workspace

import (
	"context"
	"time"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
)

// GetPortalApproval reads the immutable facts needed to acquire IAM locks.
func (m *Module) GetPortalApproval(ctx context.Context, t iampub.TenantID, id, attempt uuid.UUID) (spi.PortalApproval, error) {
	return m.credentialSvc.GetPortalApproval(ctx, t, id, attempt)
}

// PortalBindingWriter supplies the transaction participant to the host bridge.
func (m *Module) PortalBindingWriter() spi.PortalBindingWriter {
	return m.credentialSvc
}

// CheckPortalLink checks the active route before entering the write transaction.
func (m *Module) CheckPortalLink(ctx context.Context, c spi.PortalCompletion) (time.Time, error) {
	var lookup credential.RouteLookup
	if m.portalRoutes != nil {
		lookup = m.portalRoutes.LookupRoute
	}
	return m.credentialSvc.CheckPortalLink(ctx, c, lookup)
}
