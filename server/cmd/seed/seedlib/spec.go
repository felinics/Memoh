package seedlib

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	// MaxSpecCount bounds any single actor or volume fixture count in CoreSpec.
	MaxSpecCount = 10000
	// MaxSpecScale bounds the bulk volume scale multiplier in CoreSpec.
	MaxSpecScale = 100
)

// ErrInvalidSpec indicates a seed specification failed bounds or format validation.
var ErrInvalidSpec = errors.New("seed: invalid seed specification")

// CoreActorSpec configures the counts of named interactive actors and extra user/tenant pools.
type CoreActorSpec struct {
	// Owners is the number of named owner accounts (founder@dev.memoh.ai, founder-2@dev.memoh.ai, ...).
	Owners int `yaml:"owners" json:"owners"`
	// Admins is the number of named tenant-admin accounts (admin@dev.memoh.ai, admin-2@dev.memoh.ai, ...).
	Admins int `yaml:"admins" json:"admins"`
	// Members is the number of named tenant-member accounts (member@dev.memoh.ai, member-2@dev.memoh.ai, ...).
	Members int `yaml:"members" json:"members"`
	// ExtraUsers is the number of additional generated pool users with diverse statuses and locales.
	ExtraUsers int `yaml:"extra_users" json:"extra_users"`
	// ExtraTenants is the number of additional generated tenants with diverse lifecycle states and rosters.
	ExtraTenants int `yaml:"extra_tenants" json:"extra_tenants"`
	// IncludeSuspendedUser controls whether the anchor suspended@dev.memoh.ai user is seeded.
	IncludeSuspendedUser bool `yaml:"include_suspended_user" json:"include_suspended_user"`
	// IncludeJITCustomer controls whether the unseeded jit-customer@dev.memoh.ai account is rendered into Dex.
	IncludeJITCustomer bool `yaml:"include_jit_customer" json:"include_jit_customer"`
}

// CoreVolumeSpec configures parametric fixture volumes for OSS IAM and Notifications domains.
type CoreVolumeSpec struct {
	// SecurityEvents is the count of auth security events distributed across users, tenants, and time windows.
	SecurityEvents int `yaml:"security_events" json:"security_events"`
	// InboxItems is the count of personal inbox notification items distributed across active users and tenants.
	InboxItems int `yaml:"inbox_items" json:"inbox_items"`
}

// CoreSpec defines the fully resolved, deterministic parameters for OSS fixture seeding.
type CoreSpec struct {
	// Profile is the base preset profile (minimal, rich, or scale).
	Profile Profile `yaml:"profile" json:"profile"`
	// Seed is the deterministic derivation seed string (defaults to DefaultSeed).
	Seed string `yaml:"seed" json:"seed"`
	// At is an optional RFC3339 reference timestamp; empty means current UTC time at seed execution.
	At string `yaml:"at,omitempty" json:"at,omitzero"`
	// Scale multiplies parametric bulk volumes (extra_users, extra_tenants, security_events, inbox_items).
	Scale int `yaml:"scale" json:"scale"`
	// Actors holds named and generated customer/tenant counts.
	Actors CoreActorSpec `yaml:"actors" json:"actors"`
	// Volumes holds domain data volume counts.
	Volumes CoreVolumeSpec `yaml:"volumes" json:"volumes"`
}

// CoreActorPatch is the optional YAML overlay representation of CoreActorSpec.
type CoreActorPatch struct {
	// Owners overrides CoreActorSpec.Owners when non-nil.
	Owners *int `yaml:"owners"`
	// Admins overrides CoreActorSpec.Admins when non-nil.
	Admins *int `yaml:"admins"`
	// Members overrides CoreActorSpec.Members when non-nil.
	Members *int `yaml:"members"`
	// ExtraUsers overrides CoreActorSpec.ExtraUsers when non-nil.
	ExtraUsers *int `yaml:"extra_users"`
	// ExtraTenants overrides CoreActorSpec.ExtraTenants when non-nil.
	ExtraTenants *int `yaml:"extra_tenants"`
	// IncludeSuspendedUser overrides CoreActorSpec.IncludeSuspendedUser when non-nil.
	IncludeSuspendedUser *bool `yaml:"include_suspended_user"`
	// IncludeJITCustomer overrides CoreActorSpec.IncludeJITCustomer when non-nil.
	IncludeJITCustomer *bool `yaml:"include_jit_customer"`
}

// CoreVolumePatch is the optional YAML overlay representation of CoreVolumeSpec.
type CoreVolumePatch struct {
	// SecurityEvents overrides CoreVolumeSpec.SecurityEvents when non-nil.
	SecurityEvents *int `yaml:"security_events"`
	// InboxItems overrides CoreVolumeSpec.InboxItems when non-nil.
	InboxItems *int `yaml:"inbox_items"`
}

// CoreSpecPatch is the partial YAML overlay parsed before resolving a CoreSpec.
// Unknown top-level keys are intentionally ignored so host specifications may embed extra sections.
type CoreSpecPatch struct {
	// Profile overrides the preset profile when non-nil.
	Profile *Profile `yaml:"profile"`
	// Seed overrides CoreSpec.Seed when non-nil.
	Seed *string `yaml:"seed"`
	// At overrides CoreSpec.At when non-nil.
	At *string `yaml:"at"`
	// Scale overrides CoreSpec.Scale when non-nil.
	Scale *int `yaml:"scale"`
	// Actors overlays actor counts.
	Actors CoreActorPatch `yaml:"actors"`
	// Volumes overlays volume counts.
	Volumes CoreVolumePatch `yaml:"volumes"`
}

// CoreSpecOverride mutates a CoreSpecPatch with explicit caller/CLI overrides.
type CoreSpecOverride func(*CoreSpecPatch)

// DefaultCoreSpec returns the canonical preset CoreSpec for profile.
func DefaultCoreSpec(profile Profile) CoreSpec {
	switch profile {
	case ProfileMinimal:
		return CoreSpec{
			Profile: ProfileMinimal,
			Seed:    DefaultSeed,
			Scale:   1,
			Actors: CoreActorSpec{
				Owners:               2,
				Admins:               0,
				Members:              0,
				ExtraUsers:           0,
				ExtraTenants:         0,
				IncludeSuspendedUser: false,
				IncludeJITCustomer:   true,
			},
			Volumes: CoreVolumeSpec{
				SecurityEvents: 0,
				InboxItems:     0,
			},
		}
	case ProfileScale:
		return CoreSpec{
			Profile: ProfileScale,
			Seed:    DefaultSeed,
			Scale:   1,
			Actors: CoreActorSpec{
				Owners:               3,
				Admins:               3,
				Members:              5,
				ExtraUsers:           120,
				ExtraTenants:         45,
				IncludeSuspendedUser: true,
				IncludeJITCustomer:   true,
			},
			Volumes: CoreVolumeSpec{
				SecurityEvents: 120,
				InboxItems:     120,
			},
		}
	default:
		return CoreSpec{
			Profile: ProfileRich,
			Seed:    DefaultSeed,
			Scale:   1,
			Actors: CoreActorSpec{
				Owners:               2,
				Admins:               2,
				Members:              2,
				ExtraUsers:           RichExtraUserCount,
				ExtraTenants:         RichExtraTenantCount,
				IncludeSuspendedUser: true,
				IncludeJITCustomer:   true,
			},
			Volumes: CoreVolumeSpec{
				SecurityEvents: SecurityEventSeedCount,
				InboxItems:     DefaultRichInboxItems,
			},
		}
	}
}

// ParseCoreSpecPatch unmarshals optional YAML bytes into a CoreSpecPatch.
func ParseCoreSpecPatch(yamlBytes []byte) (CoreSpecPatch, error) {
	if len(strings.TrimSpace(string(yamlBytes))) == 0 {
		return CoreSpecPatch{}, nil
	}
	var patch CoreSpecPatch
	if err := yaml.Unmarshal(yamlBytes, &patch); err != nil {
		return CoreSpecPatch{}, fmt.Errorf("%w: parse yaml spec: %w", ErrInvalidSpec, err)
	}
	return patch, nil
}

// ResolveCoreSpec resolves a CoreSpec using strict precedence: Preset < YAML < explicit overrides,
// applies Scale to parametric bulk volumes, and validates all bounds and timestamps.
func ResolveCoreSpec(profile Profile, yamlBytes []byte, overrides ...CoreSpecOverride) (CoreSpec, error) {
	yamlPatch, err := ParseCoreSpecPatch(yamlBytes)
	if err != nil {
		return CoreSpec{}, err
	}
	var cliPatch CoreSpecPatch
	for _, fn := range overrides {
		if fn != nil {
			fn(&cliPatch)
		}
	}

	effectiveProfile, err := resolveEffectiveProfile(profile, yamlPatch.Profile, cliPatch.Profile)
	if err != nil {
		return CoreSpec{}, err
	}
	spec := DefaultCoreSpec(effectiveProfile)
	applyCoreSpecPatch(&spec, yamlPatch)
	applyCoreSpecPatch(&spec, cliPatch)
	spec.Profile = effectiveProfile
	spec.Seed = strings.TrimSpace(spec.Seed)
	if spec.Seed == "" {
		spec.Seed = DefaultSeed
	}
	spec.At = strings.TrimSpace(spec.At)

	if err := validateScale(spec.Scale); err != nil {
		return CoreSpec{}, err
	}
	if spec.Scale > 1 {
		spec.Actors.ExtraUsers = ApplyScale(spec.Actors.ExtraUsers, spec.Scale)
		spec.Actors.ExtraTenants = ApplyScale(spec.Actors.ExtraTenants, spec.Scale)
		spec.Volumes.SecurityEvents = ApplyScale(spec.Volumes.SecurityEvents, spec.Scale)
		spec.Volumes.InboxItems = ApplyScale(spec.Volumes.InboxItems, spec.Scale)
	}
	if err := spec.Validate(); err != nil {
		return CoreSpec{}, err
	}
	return spec, nil
}

// Validate verifies that s has a valid profile, sane bounds, and a valid optional At timestamp.
func (s CoreSpec) Validate() error {
	if _, err := ParseProfile(string(s.Profile)); err != nil {
		return err
	}
	if err := validateScale(s.Scale); err != nil {
		return err
	}
	if s.Actors.Owners < 1 || s.Actors.Owners > MaxSpecCount {
		return fmt.Errorf("%w: actors.owners must be between 1 and %d, got %d", ErrInvalidSpec, MaxSpecCount, s.Actors.Owners)
	}
	for _, item := range []struct {
		name string
		val  int
	}{
		{"actors.admins", s.Actors.Admins},
		{"actors.members", s.Actors.Members},
		{"actors.extra_users", s.Actors.ExtraUsers},
		{"actors.extra_tenants", s.Actors.ExtraTenants},
		{"volumes.security_events", s.Volumes.SecurityEvents},
		{"volumes.inbox_items", s.Volumes.InboxItems},
	} {
		if item.val < 0 || item.val > MaxSpecCount {
			return fmt.Errorf("%w: %s must be between 0 and %d, got %d", ErrInvalidSpec, item.name, MaxSpecCount, item.val)
		}
	}
	if s.At != "" {
		if _, err := ParseAt(s.At); err != nil {
			return err
		}
	}
	return nil
}

// ReferenceTime resolves the seed reference timestamp in UTC: s.At when set, or now.UTC() otherwise.
func (s CoreSpec) ReferenceTime(now time.Time) (time.Time, error) {
	if strings.TrimSpace(s.At) != "" {
		return ParseAt(s.At)
	}
	if now.IsZero() {
		return time.Now().UTC(), nil
	}
	return now.UTC(), nil
}

// WithProfile explicitly overrides the base profile preset.
func WithProfile(profile Profile) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Profile = &profile }
}

// WithSeed overrides the deterministic seed string.
func WithSeed(seed string) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Seed = &seed }
}

// WithAt overrides the RFC3339 reference timestamp.
func WithAt(at string) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.At = &at }
}

// WithScale overrides the parametric bulk volume multiplier.
func WithScale(scale int) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Scale = &scale }
}

// WithOwners overrides the named owner count.
func WithOwners(n int) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Actors.Owners = &n }
}

// WithAdmins overrides the named tenant-admin count.
func WithAdmins(n int) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Actors.Admins = &n }
}

// WithMembers overrides the named tenant-member count.
func WithMembers(n int) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Actors.Members = &n }
}

// WithExtraUsers overrides the generated extra user count.
func WithExtraUsers(n int) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Actors.ExtraUsers = &n }
}

// WithExtraTenants overrides the generated extra tenant count.
func WithExtraTenants(n int) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Actors.ExtraTenants = &n }
}

// WithIncludeSuspendedUser overrides whether the anchor suspended user is seeded.
func WithIncludeSuspendedUser(include bool) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Actors.IncludeSuspendedUser = &include }
}

// WithIncludeJITCustomer overrides whether the unseeded JIT customer account is included in Dex.
func WithIncludeJITCustomer(include bool) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Actors.IncludeJITCustomer = &include }
}

// WithSecurityEvents overrides the generated security event count.
func WithSecurityEvents(n int) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Volumes.SecurityEvents = &n }
}

// WithInboxItems overrides the generated personal inbox item count.
func WithInboxItems(n int) CoreSpecOverride {
	return func(p *CoreSpecPatch) { p.Volumes.InboxItems = &n }
}

// ApplyScale multiplies a non-negative base volume by scale, saturating safely without overflow.
func ApplyScale(base, scale int) int {
	if base <= 0 || scale <= 1 {
		return base
	}
	if base > math.MaxInt/scale {
		return math.MaxInt
	}
	return base * scale
}

// ParseAt parses an RFC3339 or RFC3339Nano timestamp string and normalizes it to UTC.
func ParseAt(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("%w: empty timestamp", ErrInvalidSpec)
	}
	parsed, err := time.Parse(time.RFC3339Nano, trimmed)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: invalid --at timestamp %q (want RFC3339): %w", ErrInvalidSpec, raw, err)
	}
	return parsed.UTC(), nil
}

// ReadSpecYAML reads a YAML specification file using os.OpenRoot for path-safe file access.
// When path is blank, it returns (nil, nil).
func ReadSpecYAML(path string) ([]byte, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, nil
	}
	cleaned := filepath.Clean(trimmed)
	dir := filepath.Dir(cleaned)
	base := filepath.Base(cleaned)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open spec dir %q: %w", dir, err)
	}
	defer func() { _ = root.Close() }()
	data, err := root.ReadFile(base)
	if err != nil {
		return nil, fmt.Errorf("read spec file %q: %w", cleaned, err)
	}
	return data, nil
}

// LoadYAMLFile reads path via ReadSpecYAML and unmarshals it into dst using go.yaml.in/yaml/v3.
func LoadYAMLFile(path string, dst any) error {
	raw, err := ReadSpecYAML(path)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	if err := yaml.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%w: unmarshal %q: %w", ErrInvalidSpec, path, err)
	}
	return nil
}

func resolveEffectiveProfile(fallback Profile, yamlProfile, cliProfile *Profile) (Profile, error) {
	raw := string(fallback)
	if yamlProfile != nil && strings.TrimSpace(string(*yamlProfile)) != "" {
		raw = string(*yamlProfile)
	}
	if cliProfile != nil && strings.TrimSpace(string(*cliProfile)) != "" {
		raw = string(*cliProfile)
	}
	if strings.TrimSpace(raw) == "" {
		return ProfileRich, nil
	}
	return ParseProfile(raw)
}

func applyCoreSpecPatch(spec *CoreSpec, patch CoreSpecPatch) {
	if patch.Seed != nil {
		spec.Seed = *patch.Seed
	}
	if patch.At != nil {
		spec.At = *patch.At
	}
	if patch.Scale != nil {
		spec.Scale = *patch.Scale
	}
	if patch.Actors.Owners != nil {
		spec.Actors.Owners = *patch.Actors.Owners
	}
	if patch.Actors.Admins != nil {
		spec.Actors.Admins = *patch.Actors.Admins
	}
	if patch.Actors.Members != nil {
		spec.Actors.Members = *patch.Actors.Members
	}
	if patch.Actors.ExtraUsers != nil {
		spec.Actors.ExtraUsers = *patch.Actors.ExtraUsers
	}
	if patch.Actors.ExtraTenants != nil {
		spec.Actors.ExtraTenants = *patch.Actors.ExtraTenants
	}
	if patch.Actors.IncludeSuspendedUser != nil {
		spec.Actors.IncludeSuspendedUser = *patch.Actors.IncludeSuspendedUser
	}
	if patch.Actors.IncludeJITCustomer != nil {
		spec.Actors.IncludeJITCustomer = *patch.Actors.IncludeJITCustomer
	}
	if patch.Volumes.SecurityEvents != nil {
		spec.Volumes.SecurityEvents = *patch.Volumes.SecurityEvents
	}
	if patch.Volumes.InboxItems != nil {
		spec.Volumes.InboxItems = *patch.Volumes.InboxItems
	}
}

func validateScale(scale int) error {
	if scale < 1 || scale > MaxSpecScale {
		return fmt.Errorf("%w: scale must be between 1 and %d, got %d", ErrInvalidSpec, MaxSpecScale, scale)
	}
	return nil
}
