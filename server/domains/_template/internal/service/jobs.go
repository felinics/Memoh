package service

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/jobs"
)

// QueueName and job kind identifiers shared between the service and jobs layers.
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
