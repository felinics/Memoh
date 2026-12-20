package public

import (
	"time"
	"uuid"
)

// CloudEvents v1.0 source and versioned event type constants for the template domain.
const (
	// EventSource is the CloudEvents source identifier for template domain events.
	EventSource = "memoh.template"
	// EventItemCreatedV1 is emitted after a new item is committed.
	EventItemCreatedV1 = "template.item.created.v1"
)

// ItemCreatedV1 is the thin CloudEvents payload emitted when an Item is created.
type ItemCreatedV1 struct {
	// ItemID is the raw UUID of the created item.
	ItemID uuid.UUID `json:"item_id"`
	// TenantID identifies the owning tenant.
	TenantID uuid.UUID `json:"tenant_id"`
	// Name is the created item name.
	Name string `json:"name"`
	// CreatedBy identifies the actor that created the item.
	CreatedBy uuid.UUID `json:"created_by"`
	// CreatedAt records when the item was created in UTC.
	CreatedAt time.Time `json:"created_at"`
}
