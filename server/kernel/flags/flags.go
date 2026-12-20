// Package flags provides zero-external-service, in-memory kill-switch and release-flag evaluation.
//
// Operational kill switches (permanent emergency stops with optional tenant exemptions and static
// config precedence) and gradual release flags (expiring tenant/user rollouts with cohorts and
// allow/block lists) are modeled as orthogonal types with separate registries, validation rules,
// and evaluation pipelines.
package flags

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const (
	// MaxRolloutBasisPoints represents a 100% release flag rollout in basis points.
	MaxRolloutBasisPoints uint16 = 10_000

	// ScopeTenant hashes TenantID deterministically across 0..9999 basis points.
	ScopeTenant Scope = "TENANT"
	// ScopeUser hashes UserID deterministically across 0..9999 basis points.
	ScopeUser Scope = "USER"

	eventFeatureFlagEvaluation = "feature_flag.evaluation"
	attrFlagKind               = "feature_flag.kind"
	flagKindKillSwitch         = "kill_switch"
	flagKindRelease            = "release"
	fieldFlagKey               = "key"
	fieldRolloutBasisPt        = "rollout_basis_pt"
)

var (
	reFlagKey    = regexp.MustCompile(`^[a-z][a-z0-9_.]{2,127}$`)
	reSegmentKey = regexp.MustCompile(`^[a-z][a-z0-9_.-]{1,63}$`)

	// ErrUnknownFlagKey is returned when mutating or validating an unregistered key.
	ErrUnknownFlagKey = errors.New("flags: unknown flag key")
	// ErrInvalidFlagRule is returned when a kill-switch or release-flag rule violates invariants.
	ErrInvalidFlagRule = errors.New("flags: invalid flag rule")
	// ErrInvalidSegment is returned when a segment violates key or membership invariants.
	ErrInvalidSegment = errors.New("flags: invalid flag segment")
)

// Scope defines the subject dimension hashed for release-flag percentage rollouts.
type Scope string

// ValidationError wraps a sentinel flags validation error with structured field-level violations.
type ValidationError struct {
	// Sentinel is the underlying sentinel error (ErrUnknownFlagKey, ErrInvalidFlagRule, or ErrInvalidSegment).
	Sentinel error
	// Message is the safe human-readable validation summary.
	Message string
	// Violations lists the structured field-level validation failures.
	Violations []apperr.FieldViolation
}

// EvalContext supplies explicit tenant and user subjects for flag evaluation.
type EvalContext struct {
	// TenantID is the target tenant identifier.
	TenantID uuid.UUID
	// UserID is the target user identifier.
	UserID uuid.UUID
}

// KillSwitchDefinition declares a compile-time operational kill-switch schema and safe defaults.
// ClientVisible and AllowExemptions are immutable code-level contracts and cannot be mutated at runtime.
type KillSwitchDefinition struct {
	// Key is the unique dotted kill-switch identifier.
	Key string
	// DefaultActive sets the fallback active state when no persisted rule overrides it.
	DefaultActive bool
	// AllowExemptions reports whether operators may configure exempt_tenant_ids to bypass the kill switch.
	AllowExemptions bool
	// ClientVisible controls whether the evaluated boolean state may be exposed in client bootstrap responses.
	ClientVisible bool
	// LinkedBreakerKey optionally links this manual kill switch to an automatic circuit breaker key.
	LinkedBreakerKey string
	// Description documents the operational impact of activating the kill switch.
	Description string
}

// KillSwitchRule defines a persisted runtime override for a registered KillSwitchDefinition.
type KillSwitchRule struct {
	// Key is the unique dotted kill-switch identifier matching a registered KillSwitchDefinition.
	Key string `json:"key"`
	// Active reports whether the kill switch is manually engaged.
	Active bool `json:"active"`
	// ExemptTenantIDs lists tenants exempted when Active is true and the definition permits exemptions.
	ExemptTenantIDs []uuid.UUID `json:"exempt_tenant_ids,omitzero"`
	// Description documents the override context or incident note.
	Description string `json:"description,omitzero"`
	// UpdatedByStaffID identifies the staff actor who last updated the kill switch.
	UpdatedByStaffID *uuid.UUID `json:"updated_by_staff_id,omitempty"`
	// UpdatedAt records when the kill switch was last modified.
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// ReleaseDefinition declares a compile-time gradual release flag schema and safe defaults.
// Scope and ClientVisible are immutable code-level contracts and cannot be mutated at runtime.
type ReleaseDefinition struct {
	// Key is the unique dotted release flag identifier.
	Key string
	// Scope selects the subject dimension used for percentage bucketing (TENANT or USER).
	Scope Scope
	// DefaultEnabled sets the fallback enabled state when no persisted rule overrides it.
	DefaultEnabled bool
	// DefaultRolloutPt sets the default rollout percentage in basis points (0..10000).
	DefaultRolloutPt uint16
	// ClientVisible controls whether the evaluated flag may be exposed in client bootstrap responses.
	ClientVisible bool
	// Description documents the release flag's purpose.
	Description string
	// DefaultExpiresAfter specifies the mandatory positive default TTL for release flags.
	DefaultExpiresAfter time.Duration
}

// ReleaseRule defines a persisted gradual release rule synced from the control-plane database.
type ReleaseRule struct {
	// Key is the unique dotted release flag identifier matching a registered ReleaseDefinition.
	Key string `json:"key"`
	// Scope selects the subject dimension used for percentage bucketing (TENANT or USER).
	Scope Scope `json:"scope,omitzero"`
	// Enabled is the master on/off switch for the release flag.
	Enabled bool `json:"enabled"`
	// Segments lists reusable cohort segment keys matched during allow-tier evaluation.
	Segments []string `json:"segments,omitzero"`
	// AllowTenantIDs explicitly enables the flag for the listed tenants.
	AllowTenantIDs []uuid.UUID `json:"allow_tenant_ids,omitzero"`
	// BlockTenantIDs explicitly disables the flag for the listed tenants.
	BlockTenantIDs []uuid.UUID `json:"block_tenant_ids,omitzero"`
	// AllowUserIDs explicitly enables the flag for the listed users.
	AllowUserIDs []uuid.UUID `json:"allow_user_ids,omitzero"`
	// BlockUserIDs explicitly disables the flag for the listed users.
	BlockUserIDs []uuid.UUID `json:"block_user_ids,omitzero"`
	// RolloutBasisPt specifies the deterministic rollout percentage in 0..10000 basis points.
	RolloutBasisPt uint16 `json:"rollout_basis_pt,omitzero"`
	// Description documents the rule's rollout purpose.
	Description string `json:"description,omitzero"`
	// ExpiresAt sets the mandatory expiration timestamp preventing stale release flags.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// UpdatedByStaffID identifies the staff actor who last updated the release rule.
	UpdatedByStaffID *uuid.UUID `json:"updated_by_staff_id,omitempty"`
	// UpdatedAt records when the release rule was last modified.
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// Segment defines a reusable cohort of tenants and users referenced by release flag rules.
type Segment struct {
	// Key is the unique segment identifier.
	Key string `json:"segment_key"`
	// Description documents the cohort criteria.
	Description string `json:"description,omitzero"`
	// TenantIDs lists explicit member tenant UUIDs in the cohort.
	TenantIDs []uuid.UUID `json:"tenant_ids,omitzero"`
	// UserIDs lists explicit member user UUIDs in the cohort.
	UserIDs []uuid.UUID `json:"user_ids,omitzero"`
	// UpdatedByStaffID identifies the staff actor who last updated the segment.
	UpdatedByStaffID *uuid.UUID `json:"updated_by_staff_id,omitempty"`
	// UpdatedAt records when the segment was last modified.
	UpdatedAt time.Time `json:"updated_at,omitzero"`
}

// Registry stores compile-time kill-switch and release-flag definitions and rejects unregistered keys.
type Registry struct {
	mu                 sync.RWMutex
	killSwitches       map[string]KillSwitchDefinition
	forcedKillSwitches map[string]bool
	releases           map[string]ReleaseDefinition
}

// ClientFlagsSnapshot holds orthogonal client-visible evaluations returned to frontend clients.
// Keeping kill switches (true = paused/disabled) separate from release flags (true = enabled)
// prevents polarity inversion at the customer API boundary.
type ClientFlagsSnapshot struct {
	// KillSwitches maps client-visible operational kill-switch keys to their effective active state.
	KillSwitches map[string]bool
	// ReleaseFlags maps client-visible non-expired gradual release flag keys to their enabled state.
	ReleaseFlags map[string]bool
	// EvaluatedTenantID records the tenant UUID applied during evaluation (uuid.Nil when account-only).
	EvaluatedTenantID uuid.UUID
}

// Evaluator evaluates kill switches and gradual release flags in memory with zero external I/O.
type Evaluator interface {
	// IsKillSwitchActive reports whether operational kill switch key is active for tenantID.
	IsKillSwitchActive(ctx context.Context, key string, tenantID uuid.UUID) bool
	// IsReleaseEnabled evaluates gradual release flag key for tenantID with fallback defaultVal.
	IsReleaseEnabled(ctx context.Context, key string, tenantID uuid.UUID, defaultVal bool) bool
}

// ClientEvaluator exposes client-visible flag snapshots for frontend bootstrap queries.
type ClientEvaluator interface {
	// EvaluateClientFlags returns orthogonal client-visible kill-switch and non-expired release-flag evaluations.
	EvaluateClientFlags(ctx context.Context) ClientFlagsSnapshot
}

// NewRegistry creates an empty kill-switch and release-flag definition registry.
func NewRegistry() *Registry {
	return &Registry{
		killSwitches:       make(map[string]KillSwitchDefinition),
		forcedKillSwitches: make(map[string]bool),
		releases:           make(map[string]ReleaseDefinition),
	}
}

// ValidateSegment validates segment key and membership fields.
func ValidateSegment(seg Segment) (Segment, error) {
	if !reSegmentKey.MatchString(seg.Key) {
		return Segment{}, newValidationError(
			ErrInvalidSegment,
			fmt.Sprintf("invalid segment_key %q", seg.Key),
			apperr.FieldViolation{
				Field:       "segment_key",
				Code:        apperr.ViolationInvalidFormat,
				Description: "must start with a lowercase letter and use 2 to 64 lowercase letters, digits, dots, underscores, or hyphens",
			},
		)
	}
	return cloneSegment(seg), nil
}

// SortedMapKeys returns map keys sorted alphabetically for deterministic iteration.
func SortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// MergeUUIDs clones and deduplicates a slice of UUIDs, dropping nil UUIDs.
func MergeUUIDs(ids []uuid.UUID) []uuid.UUID {
	if len(ids) == 0 {
		return nil
	}
	out := make([]uuid.UUID, 0, len(ids))
	seen := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		if id == uuid.Nil() {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// MergeStrings clones and deduplicates non-empty trimmed strings.
func MergeStrings(vals []string) []string {
	if len(vals) == 0 {
		return nil
	}
	out := make([]string, 0, len(vals))
	seen := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

// Valid reports whether s is a supported release flag rollout scope.
func (s Scope) Valid() bool {
	return s == ScopeTenant || s == ScopeUser
}

// Error implements the standard error interface.
func (e *ValidationError) Error() string {
	if e == nil {
		return ""
	}
	if e.Sentinel == nil {
		return e.Message
	}
	return e.Sentinel.Error() + ": " + e.Message
}

// Unwrap returns the underlying sentinel error for errors.Is checks.
func (e *ValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Sentinel
}

// RegisterKillSwitches validates and adds operational kill-switch definitions to r.
func (r *Registry) RegisterKillSwitches(defs ...KillSwitchDefinition) error {
	if r == nil {
		return errors.New("flags: registry is nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range defs {
		if err := validateKillSwitchDefinition(d); err != nil {
			return err
		}
		if r.keyExistsLocked(d.Key) {
			return duplicateKeyError(d.Key)
		}
		r.killSwitches[d.Key] = d
	}
	return nil
}

// MustRegisterKillSwitches registers kill-switch definitions and panics on invalid or duplicate definitions.
func (r *Registry) MustRegisterKillSwitches(defs ...KillSwitchDefinition) {
	if err := r.RegisterKillSwitches(defs...); err != nil {
		panic(err)
	}
}

// RegisterReleases validates and adds gradual release flag definitions to r.
func (r *Registry) RegisterReleases(defs ...ReleaseDefinition) error {
	if r == nil {
		return errors.New("flags: registry is nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, d := range defs {
		if err := validateReleaseDefinition(d); err != nil {
			return err
		}
		if r.keyExistsLocked(d.Key) {
			return duplicateKeyError(d.Key)
		}
		r.releases[d.Key] = d
	}
	return nil
}

// MustRegisterReleases registers release flag definitions and panics on invalid or duplicate definitions.
func (r *Registry) MustRegisterReleases(defs ...ReleaseDefinition) {
	if err := r.RegisterReleases(defs...); err != nil {
		panic(err)
	}
}

// SetKillSwitchForcedByConfig marks a registered kill switch as statically locked active by deployment config.
// When forced is true, the kill switch always evaluates active regardless of database overrides or exemptions.
func (r *Registry) SetKillSwitchForcedByConfig(key string, forced bool) error {
	if r == nil {
		return errors.New("flags: registry is nil")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.killSwitches[key]; !ok {
		return unknownKeyError(key)
	}
	if forced {
		r.forcedKillSwitches[key] = true
	} else {
		delete(r.forcedKillSwitches, key)
	}
	return nil
}

// IsKillSwitchForcedByConfig reports whether key is locked active by static deployment configuration.
func (r *Registry) IsKillSwitchForcedByConfig(key string) bool {
	if r == nil {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.forcedKillSwitches[key]
}

// LookupKillSwitch returns the registered KillSwitchDefinition for key if present.
func (r *Registry) LookupKillSwitch(key string) (KillSwitchDefinition, bool) {
	if r == nil {
		return KillSwitchDefinition{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.killSwitches[key]
	return d, ok
}

// LookupRelease returns the registered ReleaseDefinition for key if present.
func (r *Registry) LookupRelease(key string) (ReleaseDefinition, bool) {
	if r == nil {
		return ReleaseDefinition{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.releases[key]
	return d, ok
}

// KillSwitchDefinitions returns all registered kill-switch definitions sorted by key.
func (r *Registry) KillSwitchDefinitions() []KillSwitchDefinition {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]KillSwitchDefinition, 0, len(r.killSwitches))
	for _, d := range r.killSwitches {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b KillSwitchDefinition) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

// ReleaseDefinitions returns all registered release flag definitions sorted by key.
func (r *Registry) ReleaseDefinitions() []ReleaseDefinition {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ReleaseDefinition, 0, len(r.releases))
	for _, d := range r.releases {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b ReleaseDefinition) int { return cmp.Compare(a.Key, b.Key) })
	return out
}

// ValidateKillSwitchRule verifies rule against its registered KillSwitchDefinition.
func (r *Registry) ValidateKillSwitchRule(rule KillSwitchRule) (KillSwitchRule, error) {
	if err := validateFlagKeySyntax(rule.Key); err != nil {
		return KillSwitchRule{}, err
	}
	def, err := r.requireKillSwitchDef(rule.Key)
	if err != nil {
		return KillSwitchRule{}, err
	}
	normalized := cloneKillSwitchRule(rule)
	normalized.ExemptTenantIDs = MergeUUIDs(normalized.ExemptTenantIDs)
	if !def.AllowExemptions && len(normalized.ExemptTenantIDs) > 0 {
		return KillSwitchRule{}, newValidationError(
			ErrInvalidFlagRule,
			"kill switch does not permit tenant exemptions",
			apperr.FieldViolation{
				Field:       "exempt_tenant_ids",
				Code:        apperr.ViolationNotAllowed,
				Description: "this kill switch does not allow tenant exemptions",
			},
		)
	}
	return normalized, nil
}

// ValidateReleaseRule verifies rule against its registered ReleaseDefinition and release invariants.
func (r *Registry) ValidateReleaseRule(rule ReleaseRule) (ReleaseRule, error) {
	if err := validateFlagKeySyntax(rule.Key); err != nil {
		return ReleaseRule{}, err
	}
	def, err := r.requireReleaseDef(rule.Key)
	if err != nil {
		return ReleaseRule{}, err
	}
	normalized := cloneReleaseRule(rule)
	if err := normalizeReleaseScope(&normalized, def); err != nil {
		return ReleaseRule{}, err
	}
	if err := validateNormalizedReleaseRule(normalized); err != nil {
		return ReleaseRule{}, err
	}
	return normalized, nil
}

func (r *Registry) keyExistsLocked(key string) bool {
	if _, ok := r.killSwitches[key]; ok {
		return true
	}
	_, ok := r.releases[key]
	return ok
}

func (r *Registry) requireKillSwitchDef(key string) (KillSwitchDefinition, error) {
	if r == nil {
		return KillSwitchDefinition{}, missingRegistryError(key)
	}
	def, ok := r.LookupKillSwitch(key)
	if !ok {
		return KillSwitchDefinition{}, unknownKeyError(key)
	}
	return def, nil
}

func (r *Registry) requireReleaseDef(key string) (ReleaseDefinition, error) {
	if r == nil {
		return ReleaseDefinition{}, missingRegistryError(key)
	}
	def, ok := r.LookupRelease(key)
	if !ok {
		return ReleaseDefinition{}, unknownKeyError(key)
	}
	return def, nil
}

func newValidationError(sentinel error, msg string, violations ...apperr.FieldViolation) *ValidationError {
	return &ValidationError{
		Sentinel:   sentinel,
		Message:    msg,
		Violations: violations,
	}
}

func duplicateKeyError(key string) error {
	return newValidationError(
		ErrInvalidFlagRule,
		fmt.Sprintf("duplicate flag definition %q", key),
		apperr.FieldViolation{
			Field:       fieldFlagKey,
			Code:        apperr.ViolationDuplicate,
			Description: "flag definition key is already registered",
		},
	)
}

func unknownKeyError(key string) error {
	return newValidationError(
		ErrUnknownFlagKey,
		fmt.Sprintf("%q", key),
		apperr.FieldViolation{
			Field:       fieldFlagKey,
			Code:        apperr.ViolationInvalidReference,
			Description: "flag key is not registered",
		},
	)
}

func missingRegistryError(key string) error {
	return newValidationError(
		ErrUnknownFlagKey,
		fmt.Sprintf("registry required to validate %q", key),
		apperr.FieldViolation{
			Field:       fieldFlagKey,
			Code:        apperr.ViolationInvalidReference,
			Description: "flag registry is required to validate key",
		},
	)
}

func validateFlagKeySyntax(key string) error {
	if !reFlagKey.MatchString(key) {
		return newValidationError(
			ErrInvalidFlagRule,
			fmt.Sprintf("invalid key %q", key),
			apperr.FieldViolation{
				Field:       fieldFlagKey,
				Code:        apperr.ViolationInvalidFormat,
				Description: "must start with a lowercase letter and use 3 to 128 lowercase letters, digits, underscores, or dots",
			},
		)
	}
	return nil
}

func validateKillSwitchDefinition(d KillSwitchDefinition) error {
	var violations []apperr.FieldViolation
	if !reFlagKey.MatchString(d.Key) {
		violations = append(violations, apperr.FieldViolation{
			Field:       fieldFlagKey,
			Code:        apperr.ViolationInvalidFormat,
			Description: "must be a valid kill switch key",
		})
	}
	if d.LinkedBreakerKey != "" && !reFlagKey.MatchString(d.LinkedBreakerKey) {
		violations = append(violations, apperr.FieldViolation{
			Field:       "linked_breaker_key",
			Code:        apperr.ViolationInvalidFormat,
			Description: "must be a valid circuit breaker key",
		})
	}
	if len(violations) > 0 {
		return newValidationError(ErrInvalidFlagRule, violations[0].Description, violations...)
	}
	return nil
}

func validateReleaseDefinition(d ReleaseDefinition) error {
	var violations []apperr.FieldViolation
	if !reFlagKey.MatchString(d.Key) {
		violations = append(violations, apperr.FieldViolation{
			Field:       fieldFlagKey,
			Code:        apperr.ViolationInvalidFormat,
			Description: "must be a valid release flag key",
		})
	}
	if !d.Scope.Valid() {
		violations = append(violations, apperr.FieldViolation{
			Field:       "scope",
			Code:        apperr.ViolationInvalidEnum,
			Description: "must be TENANT or USER",
		})
	}
	if d.DefaultRolloutPt > MaxRolloutBasisPoints {
		violations = append(violations, apperr.FieldViolation{
			Field:       fieldRolloutBasisPt,
			Code:        apperr.ViolationMaxValue,
			Description: "exceeds maximum rollout basis points",
			Params:      map[string]string{"max": strconv.Itoa(int(MaxRolloutBasisPoints))},
		})
	}
	if d.DefaultExpiresAfter <= 0 {
		violations = append(violations, apperr.FieldViolation{
			Field:       "default_expires_after",
			Code:        apperr.ViolationRequired,
			Description: "release flag requires positive DefaultExpiresAfter",
		})
	}
	if len(violations) > 0 {
		return newValidationError(ErrInvalidFlagRule, violations[0].Description, violations...)
	}
	return nil
}

func normalizeReleaseScope(rule *ReleaseRule, def ReleaseDefinition) error {
	if rule.Scope == "" {
		rule.Scope = def.Scope
		return nil
	}
	if rule.Scope != def.Scope {
		return newValidationError(
			ErrInvalidFlagRule,
			"scope does not match registered release flag definition",
			apperr.FieldViolation{
				Field:       "scope",
				Code:        apperr.ViolationMismatch,
				Description: "scope does not match registered release flag definition",
				Params:      map[string]string{"expected": string(def.Scope)},
			},
		)
	}
	return nil
}

func validateNormalizedReleaseRule(rule ReleaseRule) error {
	var violations []apperr.FieldViolation
	if rule.RolloutBasisPt > MaxRolloutBasisPoints {
		violations = append(violations, apperr.FieldViolation{
			Field:       fieldRolloutBasisPt,
			Code:        apperr.ViolationMaxValue,
			Description: "exceeds maximum rollout basis points",
			Params:      map[string]string{"max": strconv.Itoa(int(MaxRolloutBasisPoints))},
		})
	}
	if rule.ExpiresAt == nil || rule.ExpiresAt.IsZero() {
		violations = append(violations, apperr.FieldViolation{
			Field:       "expires_at",
			Code:        apperr.ViolationRequired,
			Description: "release flag requires expires_at",
		})
	}
	for i, seg := range rule.Segments {
		if !reSegmentKey.MatchString(seg) {
			violations = append(violations, apperr.FieldViolation{
				Field:       "segments[" + strconv.Itoa(i) + "]",
				Code:        apperr.ViolationInvalidFormat,
				Description: "invalid segment reference key",
			})
		}
	}
	if len(violations) > 0 {
		return newValidationError(ErrInvalidFlagRule, violations[0].Description, violations...)
	}
	return nil
}
