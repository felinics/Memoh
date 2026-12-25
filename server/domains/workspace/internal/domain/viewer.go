package domain

import "uuid"

// UpdateViewerInput identifies one authenticated viewer of an interactive terminal.
type UpdateViewerInput struct {
	// TenantID owns the terminal.
	TenantID uuid.UUID
	// TerminalID selects the stored interactive terminal.
	TerminalID TerminalID
	// PrincipalID scopes the client-supplied viewer ID to the verified caller.
	PrincipalID uuid.UUID
	// ViewerID identifies an attachment across its sessions.
	ViewerID uuid.UUID
	// Session increases on each attachment.
	Session int64
	// Seq increases on a change within the session.
	Seq int64
	// Detach ends the attachment.
	Detach bool
	// Size is required except on detach.
	Size PTYSize
}

// ViewerFrame is either a single record or the state of an empty read.
// The zero value means the reader is caught up on a live feed.
type ViewerFrame struct {
	// Seq is positive for an output or resize record.
	Seq uint64
	// Output carries raw bytes, never a screen snapshot.
	Output []byte
	// Size gives the effective dimensions for a resize record.
	Size PTYSize
	// EOF indicates a drained feed, independent of command result delivery.
	EOF bool
	// SnapshotRequired means the cursor fell behind retention.
	SnapshotRequired bool
}
