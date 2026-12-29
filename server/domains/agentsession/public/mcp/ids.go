// Package mcp defines public contracts for personal and team-scoped MCP server providers.
package mcp

import (
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

type serverPrefix struct{}

// ServerID uniquely identifies a configured MCP server ("mcps_<base32>").
type ServerID = typeid.ID[serverPrefix]

func (serverPrefix) Prefix() string { return "mcps" }

// NewServerID allocates a fresh UUIDv7-backed ServerID.
func NewServerID() ServerID { return typeid.NewV7[serverPrefix]() }

// ParseServerID strictly parses a non-empty, non-zero "mcps_<base32>" string into a ServerID.
func ParseServerID(s string) (ServerID, error) { return typeid.ParseStrict[serverPrefix](s) }

// ServerIDFromUUID wraps a stdlib uuid.UUID into a ServerID.
func ServerIDFromUUID(u uuid.UUID) ServerID { return typeid.FromUUID[serverPrefix](u) }
