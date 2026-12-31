// Package ownerauth manages the single-host daemon's unified owner
// authentication state machine, atomic durable state persistence, singleflight
// short-lived ticket issuance, active team switching, explicit link bindings,
// and fail-closed logout tombstones.
//
// Remote IAM communication is injected through the narrow RemoteClient
// interface so the state machine remains decoupled from transport codegen and
// fully testable offline.
package ownerauth
