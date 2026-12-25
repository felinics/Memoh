package linktest_test

import (
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/linktest"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
)

func TestMemoryOutput(t *testing.T) {
	linktest.CheckOutputCache(t, link.NewMemoryOutput())
}

func TestRedisOutput(t *testing.T) {
	t.Parallel()
	linktest.CheckOutputCache(t, link.NewRedisOutput(redistest.Connect(t).NewClient(t)))
}
