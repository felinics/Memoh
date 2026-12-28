// Package executionid shares execution identifiers between Workspace and memohd.
package executionid

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type prefix struct{}

// ID identifies one execution attempt. It grants no access to the process.
type ID = typeid.ID[prefix]

func (prefix) Prefix() string { return "exec" }

// New generates an ID for a new attempt before dispatch.
func New() ID { return typeid.NewV7[prefix]() }

// Parse requires a nonzero execution ID in canonical text form.
func Parse(s string) (ID, error) { return typeid.ParseStrict[prefix](s) }

// FromUUID restores an execution ID from storage.
func FromUUID(u uuid.UUID) ID { return typeid.FromUUID[prefix](u) }
