package sessionoperator

// Event ties a request or tool settlement to its committed history group.
type Event struct {
	// RequestIndex numbers model requests within the turn from one; zero means no associated request.
	RequestIndex int32
	// CommitIndex identifies the committed history group, or is zero for an update without a commit.
	CommitIndex int64
	// Offset is the exclusive resume cursor for WatchTurn. Keep the previous cursor if empty.
	Offset string
	// Content is a TextDelta, ReasoningDelta, RequestCommitted, Tool, or FailureNotice.
	Content EventContent
}

// EventContent is a closed set of customer-visible stream updates.
type EventContent interface{ streamContent() }

// TextDelta is provisional assistant text from one output item.
type TextDelta struct {
	// RequestBaseCommitIndex is the history head at dispatch, not the response's commit index.
	RequestBaseCommitIndex int64
	// OutputIndex identifies the output item within the request, not the fragment's sequence number.
	OutputIndex int
	// Text is the new fragment to append to this item's preview.
	Text string
}

// ReasoningDelta is provisional customer-visible reasoning text from one output item.
type ReasoningDelta struct {
	// RequestBaseCommitIndex is the history head at dispatch, not the response's commit index.
	RequestBaseCommitIndex int64
	// OutputIndex identifies the output item within the request, not the fragment's sequence number.
	OutputIndex int
	// Text is the new fragment to append to this item's reasoning preview.
	Text string
}

// RequestCommitted closes text and reasoning previews even for a response without visible deltas.
type RequestCommitted struct{}

func (TextDelta) streamContent()        {}
func (ReasoningDelta) streamContent()   {}
func (RequestCommitted) streamContent() {}
func (Tool) streamContent()             {}
