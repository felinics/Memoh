package ports

import (
	"context"

	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
)

// Metrics records low-cardinality operational metrics for site capability discovery.
type Metrics interface {
	RecordGetMeta(ctx context.Context)
}

// MetaService serves public capability discovery metadata to transport adapters.
type MetaService interface {
	GetSiteMeta(ctx context.Context) (sitepub.Meta, error)
}
