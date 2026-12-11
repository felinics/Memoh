// Package public exposes the pure Go contracts, typed IDs, permissions, events, and error codes for the template domain.
package public

import (
	"context"
	"time"
	"uuid"
)

// Item represents a team-scoped resource in the template domain.
type Item struct {
	// ID is the typed identifier of the item.
	ID ItemID
	// TeamID identifies the owning tenant team.
	TeamID uuid.UUID
	// Name is the human-readable item name.
	Name string
	// CreatedBy identifies the actor that created the item.
	CreatedBy uuid.UUID
	// CreatedAt records when the item was created in UTC.
	CreatedAt time.Time
}

// CreateItemInput carries validated parameters for creating a team-scoped Item.
type CreateItemInput struct {
	// TeamID identifies the owning tenant team.
	TeamID uuid.UUID
	// ActorID identifies the actor initiating the creation.
	ActorID uuid.UUID
	// Name is the requested item name.
	Name string
}

// API is the narrow synchronous capability contract exposed to peer domains.
type API interface {
	// CreateItem creates a new team-scoped item and records its outbox event.
	CreateItem(ctx context.Context, in CreateItemInput) (Item, error)
	// ListItems returns up to limit items owned by teamID ordered newest first.
	ListItems(ctx context.Context, teamID uuid.UUID, limit int32) ([]Item, error)
}
