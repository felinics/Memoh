package domain

import (
	"fmt"
	"time"
)

// One result wait may span at most one active turn's safety window.
// This is not a limit on the lifetime of the process.
const (
	MaxExecutionWait   = 2 * time.Hour
	MaxExecutionWaitMS = int64(MaxExecutionWait / time.Millisecond)
)

var ErrExecutionWaitTooLong = fmt.Errorf("agentcore: execution wait cannot exceed %d milliseconds", MaxExecutionWaitMS)
