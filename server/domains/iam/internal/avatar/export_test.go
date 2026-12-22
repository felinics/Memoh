package avatar

import (
	"context"
	"time"
)

// ProcessWithSemaphoreForTest exposes the bounded decode concurrency helper to external package tests.
func ProcessWithSemaphoreForTest(ctx context.Context, raw []byte, sem chan struct{}, waitTimeout time.Duration) ([]byte, error) {
	return processWithSemaphore(ctx, raw, sem, waitTimeout)
}

// MaxConcurrentDecodesForTest returns the capacity of the process-wide avatar decode semaphore.
func MaxConcurrentDecodesForTest() int {
	return cap(decodeSem)
}
