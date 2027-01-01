// Package ownerauth manages the single-host daemon's unified owner
// authentication state machine, atomic durable state persistence, singleflight
// short-lived ticket issuance, active team switching, explicit link bindings,
// and fail-closed logout tombstones.
//
// The running service uses an injected RemoteClient. Portal setup performs
// its one-shot exchange locally without exposing the verifier or grant over IPC.
package ownerauth
