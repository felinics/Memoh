// Package spi defines host dependencies for model resolution and usage reporting.
package spi

import (
	"context"
	"time"
	"uuid"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
)

// Supported metering operation classifications.
const (
	// OperationStream identifies a Client.Stream execution.
	OperationStream Operation = "stream"
	// OperationProbe identifies a Client.Probe execution.
	OperationProbe Operation = "probe"
)

// Operation identifies which LLM client operation produced a UsageEvent.
type Operation string

// UsageEvent captures normalized telemetry and token accounting for one completed or failed LLM call.
type UsageEvent struct {
	// TenantID identifies the owning tenant attributed for the call.
	TenantID uuid.UUID
	// ProviderID identifies the tenant-scoped provider record invoked.
	ProviderID llm.ProviderID
	// Protocol identifies the protocol used for this request.
	Protocol llm.Protocol
	// Model is the resolved model identifier sent upstream.
	Model string
	// Operation classifies the call as OperationStream or OperationProbe.
	Operation Operation
	// Usage holds the independently copied token counts reported by upstream.
	// Nil indicates unreported or discarded negative upstream sentinels; zero is an explicitly reported zero.
	Usage llm.Usage
	// TTFT is the time to first response event for streaming operations.
	TTFT time.Duration
	// Elapsed is the total wall-clock duration of the operation.
	Elapsed time.Duration
	// StatusCode is the upstream HTTP status code when available.
	StatusCode int
	// ErrorCode is the canonical error code when the call failed, or empty on success.
	ErrorCode string
}

// UsageMeteringHook receives non-blocking usage observations after each LLM operation finishes.
type UsageMeteringHook interface {
	// RecordUsage observes a completed or failed LLM operation.
	RecordUsage(ctx context.Context, ev UsageEvent)
}

// Extension bundles optional host-injected SPI hooks for model requests.
type Extension struct {
	// Metering optionally observes normalized LLM token usage and latency.
	Metering UsageMeteringHook
	// TargetResolver optionally resolves host-owned provider targets before falling back to tenant DB lookup.
	TargetResolver TargetResolver
}
