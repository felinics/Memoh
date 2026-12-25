package domain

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
