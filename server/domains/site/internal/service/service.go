// Package service resolves public deployment capability discovery metadata
// with defensive cloning, feature merging, and OpenTelemetry request counting.
package service

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
)

const (
	scopeName          = "github.com/felinics/memoh/v2/server/domains/site"
	metricMetaRequests = "site.meta.requests"
	unitRequest        = "{request}"
)

var _ sitepub.MetaProvider = (*Service)(nil)

// AdmissionState carries the three orthogonal customer signup admission booleans resolved per request.
type AdmissionState struct {
	OpenSignup              bool
	WaitlistEnabled         bool
	AllowTenantInviteSignup bool
}

// Options supplies optional dynamic resolvers and telemetry for constructing Service.
type Options struct {
	ExtraFeatures     []string
	Admission         func(context.Context) AdmissionState
	NeedsInitialSetup func(context.Context) (bool, error)
	Captcha           func(context.Context) *sitepub.CaptchaConfig
	MeterProvider     metric.MeterProvider
}

// Service resolves public deployment capability metadata with optional dynamic capability resolvers.
type Service struct {
	base              sitepub.Meta
	admission         func(context.Context) AdmissionState
	needsInitialSetup func(context.Context) (bool, error)
	captcha           func(context.Context) *sitepub.CaptchaConfig
	metaRequests      metric.Int64Counter
}

// NewService constructs a normalized site metadata Service.
func NewService(base sitepub.Meta, opts Options) *Service {
	normalized := normalizeMeta(base)
	normalized.Capabilities.Features = mergeFeatures(normalized.Capabilities.Features, opts.ExtraFeatures)
	return &Service{
		base:              normalized,
		admission:         opts.Admission,
		needsInitialSetup: opts.NeedsInitialSetup,
		captcha:           opts.Captcha,
		metaRequests:      newMetaRequestsCounter(opts.MeterProvider),
	}
}

// GetSiteMeta returns a defensive snapshot of deployment capabilities, applying any dynamic resolvers.
func (s *Service) GetSiteMeta(ctx context.Context) (sitepub.Meta, error) {
	if s.metaRequests != nil && ctx != nil {
		s.metaRequests.Add(ctx, 1)
	}
	out := cloneMeta(s.base)
	if s.admission != nil {
		state := s.admission(ctx)
		out.Capabilities.OpenSignup = state.OpenSignup
		out.Capabilities.WaitlistEnabled = state.WaitlistEnabled
		out.Capabilities.AllowTenantInviteSignup = state.AllowTenantInviteSignup
	}
	if s.needsInitialSetup != nil {
		needsSetup, err := s.needsInitialSetup(ctx)
		if err != nil {
			return sitepub.Meta{}, err
		}
		out.Capabilities.NeedsInitialSetup = needsSetup
	}
	if s.captcha != nil {
		out.Captcha = normalizeCaptchaConfig(s.captcha(ctx))
	}
	return out, nil
}

func newMetaRequestsCounter(mp metric.MeterProvider) metric.Int64Counter {
	if mp == nil {
		mp = otel.GetMeterProvider()
	}
	cnt, err := mp.Meter(scopeName).Int64Counter(
		metricMetaRequests,
		metric.WithUnit(unitRequest),
		metric.WithDescription("Count of public SiteService.GetSiteMeta requests."),
	)
	if err != nil {
		otel.Handle(err)
		return nil
	}
	return cnt
}
