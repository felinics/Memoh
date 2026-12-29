package public

import "context"

// OutputReader is an optional process capability for reading retained terminal
// output independently of the live iterator, including after Wait.
type OutputReader interface {
	// ReadOutput reads up to limit bytes starting at a zero-based byte offset.
	// A returned Offset greater than the requested offset reports an explicit gap.
	// Invalid ranges return fs.ErrInvalid.
	ReadOutput(ctx context.Context, offset, limit int64) (Output, error)
}
