package meta

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/site/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/site/internal/ports"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
)

var _ ports.MetaService = (*Service)(nil)

// AdmissionState carries the three orthogonal customer signup admission booleans resolved per request.
type AdmissionState struct {
	OpenSignup              bool
	WaitlistEnabled         bool
	AllowTenantInviteSignup bool
}

// Options supplies optional dynamic resolvers and metrics for constructing Service.
type Options struct {
	ExtraFeatures     []string
	Admission         func(context.Context) AdmissionState
	NeedsInitialSetup func(context.Context) (bool, error)
	Captcha           func(context.Context) *sitepub.CaptchaConfig
	Metrics           ports.Metrics
}

// Service resolves public deployment capability metadata with optional dynamic capability resolvers.
type Service struct {
	base              sitepub.Meta
	admission         func(context.Context) AdmissionState
	needsInitialSetup func(context.Context) (bool, error)
	captcha           func(context.Context) *sitepub.CaptchaConfig
	metrics           ports.Metrics
}

// NewService constructs a normalized site metadata Service.
func NewService(base sitepub.Meta, opts Options) *Service {
	normalized := domain.NormalizeMeta(base)
	normalized.Capabilities.Features = domain.MergeFeatures(normalized.Capabilities.Features, opts.ExtraFeatures)
	return &Service{
		base:              normalized,
		admission:         opts.Admission,
		needsInitialSetup: opts.NeedsInitialSetup,
		captcha:           opts.Captcha,
		metrics:           opts.Metrics,
	}
}

// GetSiteMeta returns a defensive snapshot of deployment capabilities, applying any dynamic resolvers.
func (s *Service) GetSiteMeta(ctx context.Context) (sitepub.Meta, error) {
	if s.metrics != nil {
		s.metrics.RecordGetMeta(ctx)
	}
	out := domain.CloneMeta(s.base)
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
		out.Captcha = domain.NormalizeCaptchaConfig(s.captcha(ctx))
	}
	return out, nil
}
