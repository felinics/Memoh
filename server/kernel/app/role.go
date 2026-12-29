package app

const (
	// RoleCombined serves business RPCs and client connections in one process.
	RoleCombined Role = iota
	// RoleBusinessAPI serves business RPCs without owning client connections.
	RoleBusinessAPI
	// RoleClientConnector owns client connections and accepts internal worker calls.
	RoleClientConnector
)

// Role selects which customer endpoints a host serves.
type Role uint8

// Valid reports whether the host role is defined.
func (r Role) Valid() bool {
	return r == RoleCombined || r == RoleBusinessAPI || r == RoleClientConnector
}
