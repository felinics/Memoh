package public

import "context"

// OutputReader is an optional process capability for reading saved pipe
// output independently of the live iterator, including after Wait.
type OutputReader interface {
	// ReadOutput reads up to limit bytes at a zero-based byte offset. A short
	// or empty read without EOF is not final. The process may still be writing.
	// Invalid ranges return fs.ErrInvalid. An unavailable range within a
	// completed stream returns ErrOutputLost. PTYs return ErrUnsupported.
	ReadOutput(ctx context.Context, stream Stream, offset, limit int64) (Output, error)
}
