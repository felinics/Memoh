package llmprovider_test

import (
	"fmt"
	"testing"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

func TestNilProtocolError(t *testing.T) {
	t.Parallel()
	var err *llm.ProtocolError
	for name, matches := range map[string]func(error) bool{
		"expired":   llm.IsContinuationExpired,
		"context":   llm.IsContextWindowExceeded,
		"uncertain": llm.IsOutcomeUncertain,
		"retryable": llm.IsRetryableProtocolError,
	} {
		t.Run(name, func(t *testing.T) {
			if matches(err) || matches(fmt.Errorf("stream: %w", err)) {
				t.Fatal("a nil protocol error has no flags")
			}
		})
	}
}
