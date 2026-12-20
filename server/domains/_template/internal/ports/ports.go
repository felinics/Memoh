// Package ports defines repository interfaces, internal DTOs, metrics ports, and pure JSON job payloads for the template domain.
package ports

import (
	"context"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/_template/public"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

// QueueName and job kind identifiers shared across service, jobs, and transport layers.
const (
	QueueName           = "domain_template"
	SyncItemJobKind     = "template.sync_item"
	SyncItemMaxAttempts = 5
)

var (
	_ jobs.JobArgs       = SyncItemJobArgs{}
	_ jobs.ScopedJobArgs = SyncItemJobArgs{}
)

// SyncItemJobArgs is the pure JSON job payload enqueued atomically inside CreateItem.
// Trace propagation is handled automatically by kernel/jobs metadata; do not add TraceParent fields.
type SyncItemJobArgs struct {
	TenantID uuid.UUID `json:"tenant_id"`
	ItemID   uuid.UUID `json:"item_id"`
}

// ItemRepo defines the narrow persistence port consumed by item use cases using opaque db tokens.
type ItemRepo interface {
	InsertItem(ctx context.Context, tx db.Tx, item public.Item) (public.Item, error)
	CountItems(ctx context.Context, r db.Reader, tenantID uuid.UUID) (int64, error)
	ListItems(ctx context.Context, r db.Reader, tenantID uuid.UUID, limit int32) ([]public.Item, error)
}

// MetricsRecorder records template domain metrics without coupling service packages to OTel SDK types.
type MetricsRecorder interface {
	RecordItemCreated(ctx context.Context)
}

// Kind returns the canonical background job kind identifier.
func (SyncItemJobArgs) Kind() string { return SyncItemJobKind }

// LogScope exposes the non-zero tenant identifier for worker trace attributes and structured logs.
func (a SyncItemJobArgs) LogScope() (string, string) {
	if a.TenantID == uuid.Nil() {
		return "", ""
	}
	return a.TenantID.String(), ""
}

// InsertPolicy declares the canonical queue and retry budget for SyncItemJobArgs.
func (SyncItemJobArgs) InsertPolicy() jobs.InsertOpts {
	return jobs.InsertOpts{
		Queue:       QueueName,
		MaxAttempts: SyncItemMaxAttempts,
	}
}
