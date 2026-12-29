package sessionoperator

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
)

func (o *observer) SessionSQL(ctx context.Context, schema bool, query string) ([]byte, error) {
	if err := authorize(ctx, o.tenant, o.actor); err != nil {
		return nil, err
	}
	return store.SessionSQL(ctx, o.svc.pool, o.tenant, o.actor, schema, query)
}
