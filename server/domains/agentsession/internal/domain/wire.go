package domain

import (
	"context"
	"errors"
	"net"
	"slices"

	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	"github.com/felinics/memoh/v2/server/domains/agentsession/spi"
)

// ConsumerError wraps an error returned by the caller's Stream onEvent callback
// so service boundaries preserve caller-aborted errors instead of reclassifying them as retryable upstream failures.
type ConsumerError struct {
	Err error
}

// ResolvedTarget combines a provider's resolved HTTP endpoint, its scoped state digest,
// derived capabilities, validated credential, and authoritative model catalog for outbound execution.
type ResolvedTarget struct {
	ProviderID     llm.ProviderID
	Endpoint       ResolvedEndpoint
	EndpointDigest string
	Capabilities   llm.ProviderCapabilities
	Credential     spi.ResolvedCredential
	Models         []llm.ModelSpec
	Projection     *CatalogProjection
	boundModelID   string
}

// IsTimeout checks the entire transport error tree. A wrapper that reports
// Timeout() == false may still contain a timeout in one of its causes.
func IsTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || hasNetTimeout(err)
}

func hasNetTimeout(err error) bool {
	for err != nil {
		if ne, ok := any(err).(net.Error); ok && ne.Timeout() {
			return true
		}
		if group, ok := err.(interface{ Unwrap() []error }); ok {
			return slices.ContainsFunc(group.Unwrap(), hasNetTimeout)
		}
		err = errors.Unwrap(err)
	}
	return false
}

// BindModel selects the catalog row and pins its validated ID for wire dispatch.
func (t *ResolvedTarget) BindModel(requested string) (llm.ModelSpec, error) {
	var (
		spec llm.ModelSpec
		err  error
	)
	if t.Projection != nil {
		spec, err = t.Projection.Resolve(requested)
	} else {
		spec, err = ResolveEffectiveModel(requested, t.Endpoint.ListModels(t.Models))
	}
	if err != nil {
		t.boundModelID = ""
		return llm.ModelSpec{}, err
	}
	t.boundModelID = spec.ID
	return spec, nil
}

// BoundModelID is empty for targets sent directly to an adapter without binding.
func (t *ResolvedTarget) BoundModelID() string {
	return t.boundModelID
}

// Error implements error.
func (e *ConsumerError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// Unwrap exposes the underlying callback error.
func (e *ConsumerError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
