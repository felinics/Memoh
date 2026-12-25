package flags

import (
	"context"
	"hash/fnv"
	"slices"
	"sync/atomic"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.45.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

type snapshotData struct {
	killSwitches map[string]KillSwitchRule
	releases     map[string]ReleaseRule
	segments     map[string]Segment
}

// Store is the in-memory atomic snapshot holder backed by the control-plane database and Redis Pub/Sub.
type Store struct {
	registry *Registry
	snapshot atomic.Pointer[snapshotData]
	nowFn    func() time.Time
}

// NewStore creates an in-memory Store initialized with optional kill switches and release rules.
func NewStore(killSwitches []KillSwitchRule, releases []ReleaseRule) *Store {
	return NewStoreWithRegistry(nil, killSwitches, releases, nil)
}

// NewStoreWithRegistry creates a Store bound to reg and initialized with kill switches, release rules, and segments.
func NewStoreWithRegistry(
	reg *Registry,
	killSwitches []KillSwitchRule,
	releases []ReleaseRule,
	segments []Segment,
) *Store {
	s := &Store{
		registry: reg,
		nowFn:    time.Now,
	}
	s.ReplaceSnapshot(killSwitches, releases, segments)
	return s
}

// SetNowFunc overrides the clock function used for release flag expiration checks (primarily for tests).
func (s *Store) SetNowFunc(fn func() time.Time) {
	if s == nil || fn == nil {
		return
	}
	s.nowFn = fn
}

// Registry returns the optional Definition registry attached to s.
func (s *Store) Registry() *Registry {
	if s == nil {
		return nil
	}
	return s.registry
}

// ReplaceSnapshot atomically swaps kill switches, release rules, and segments in memory.
func (s *Store) ReplaceSnapshot(
	killSwitches []KillSwitchRule,
	releases []ReleaseRule,
	segments []Segment,
) {
	ksMap := make(map[string]KillSwitchRule, len(killSwitches))
	for _, r := range killSwitches {
		ksMap[r.Key] = cloneKillSwitchRule(r)
	}
	relMap := make(map[string]ReleaseRule, len(releases))
	for _, r := range releases {
		relMap[r.Key] = cloneReleaseRule(r)
	}
	segMap := make(map[string]Segment, len(segments))
	for _, seg := range segments {
		segMap[seg.Key] = cloneSegment(seg)
	}
	s.snapshot.Store(&snapshotData{
		killSwitches: ksMap,
		releases:     relMap,
		segments:     segMap,
	})
}

// KillSwitchRules returns a deep-cloned snapshot of persisted kill-switch overrides.
func (s *Store) KillSwitchRules() map[string]KillSwitchRule {
	if s == nil {
		return nil
	}
	ptr := s.snapshot.Load()
	if ptr == nil {
		return nil
	}
	out := make(map[string]KillSwitchRule, len(ptr.killSwitches))
	for k, r := range ptr.killSwitches {
		out[k] = cloneKillSwitchRule(r)
	}
	return out
}

// ReleaseRules returns a deep-cloned snapshot of persisted release flag overrides.
func (s *Store) ReleaseRules() map[string]ReleaseRule {
	if s == nil {
		return nil
	}
	ptr := s.snapshot.Load()
	if ptr == nil {
		return nil
	}
	out := make(map[string]ReleaseRule, len(ptr.releases))
	for k, r := range ptr.releases {
		out[k] = cloneReleaseRule(r)
	}
	return out
}

// Segments returns a deep-cloned snapshot of active segments for admin inspection.
func (s *Store) Segments() map[string]Segment {
	if s == nil {
		return nil
	}
	ptr := s.snapshot.Load()
	if ptr == nil {
		return nil
	}
	out := make(map[string]Segment, len(ptr.segments))
	for k, seg := range ptr.segments {
		out[k] = cloneSegment(seg)
	}
	return out
}

// IsKillSwitchActive reports whether operational kill switch key is active for tenantID.
// Static config locks always take precedence over persisted overrides and tenant exemptions.
func (s *Store) IsKillSwitchActive(ctx context.Context, key string, tenantID uuid.UUID) bool {
	evalCtx := resolveEvalContext(ctx, tenantID)
	res := s.evalKillSwitch(key, evalCtx.TenantID)
	recordEvalTelemetry(ctx, flagKindKillSwitch, key, res)
	return res
}

// IsKillSwitchEffectivelyActive reports the global effective state of kill switch key (ignoring per-tenant exemptions),
// aligned with OTel operational gauges and admin status displays.
func (s *Store) IsKillSwitchEffectivelyActive(key string) bool {
	return s.evalKillSwitch(key, uuid.Nil())
}

// IsReleaseEnabled evaluates gradual release flag key for tenantID with fallback defaultVal.
func (s *Store) IsReleaseEnabled(ctx context.Context, key string, tenantID uuid.UUID, defaultVal bool) bool {
	evalCtx := resolveEvalContext(ctx, tenantID)
	return s.EvalRelease(ctx, key, evalCtx, defaultVal)
}

// EvalRelease evaluates gradual release flag key deterministically against the 4-tier rule hierarchy.
func (s *Store) EvalRelease(ctx context.Context, key string, evalCtx EvalContext, defaultVal bool) bool {
	res := s.evalRelease(key, evalCtx, defaultVal)
	recordEvalTelemetry(ctx, flagKindRelease, key, res)
	return res
}

// EvaluateClientFlags returns orthogonal client-visible evaluations exclusively for registered definitions
// with ClientVisible=true (separating kill switches from non-expired release flags).
func (s *Store) EvaluateClientFlags(ctx context.Context) ClientFlagsSnapshot {
	out := ClientFlagsSnapshot{
		KillSwitches: make(map[string]bool),
		ReleaseFlags: make(map[string]bool),
	}
	if s == nil || s.registry == nil {
		return out
	}
	evalCtx := resolveEvalContext(ctx, uuid.Nil())
	out.EvaluatedTenantID = evalCtx.TenantID
	now := s.now()
	snap := s.snapshot.Load()

	for _, def := range s.registry.KillSwitchDefinitions() {
		if !def.ClientVisible {
			continue
		}
		out.KillSwitches[def.Key] = s.evalKillSwitchWithSnapshot(snap, def, evalCtx.TenantID)
	}
	for _, def := range s.registry.ReleaseDefinitions() {
		if !def.ClientVisible {
			continue
		}
		rule, hasRule := lookupReleaseInSnapshot(snap, def.Key)
		if hasRule {
			if isReleaseExpired(rule, now) {
				continue
			}
			out.ReleaseFlags[def.Key] = evalReleaseRule(snap, def.Key, rule, evalCtx, now)
			continue
		}
		out.ReleaseFlags[def.Key] = evalReleaseRule(snap, def.Key, releaseRuleFromDefinition(def), evalCtx, now)
	}
	return out
}

func (s *Store) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (s *Store) evalKillSwitch(key string, tenantID uuid.UUID) bool {
	if s == nil {
		return false
	}
	if s.registry != nil && s.registry.IsKillSwitchForcedByConfig(key) {
		return true
	}
	snap := s.snapshot.Load()
	if s.registry != nil {
		if def, ok := s.registry.LookupKillSwitch(key); ok {
			return s.evalKillSwitchWithSnapshot(snap, def, tenantID)
		}
	}
	rule, ok := lookupKillSwitchInSnapshot(snap, key)
	if !ok {
		return false
	}
	return evalKillSwitchRule(rule, true, tenantID)
}

func (s *Store) evalKillSwitchWithSnapshot(snap *snapshotData, def KillSwitchDefinition, tenantID uuid.UUID) bool {
	if s.registry != nil && s.registry.IsKillSwitchForcedByConfig(def.Key) {
		return true
	}
	if rule, ok := lookupKillSwitchInSnapshot(snap, def.Key); ok {
		return evalKillSwitchRule(rule, def.AllowExemptions, tenantID)
	}
	return def.DefaultActive
}

func lookupKillSwitchInSnapshot(snap *snapshotData, key string) (KillSwitchRule, bool) {
	if snap == nil {
		return KillSwitchRule{}, false
	}
	r, ok := snap.killSwitches[key]
	return r, ok
}

func evalKillSwitchRule(rule KillSwitchRule, allowExemptions bool, tenantID uuid.UUID) bool {
	if !rule.Active {
		return false
	}
	if allowExemptions && tenantID != uuid.Nil() && slices.Contains(rule.ExemptTenantIDs, tenantID) {
		return false
	}
	return true
}

func (s *Store) evalRelease(key string, evalCtx EvalContext, defaultVal bool) bool {
	if s == nil {
		return defaultVal
	}
	now := s.now()
	snap := s.snapshot.Load()
	if rule, ok := lookupReleaseInSnapshot(snap, key); ok {
		return evalReleaseRule(snap, key, rule, evalCtx, now)
	}
	return defaultVal
}

func lookupReleaseInSnapshot(snap *snapshotData, key string) (ReleaseRule, bool) {
	if snap == nil {
		return ReleaseRule{}, false
	}
	r, ok := snap.releases[key]
	return r, ok
}

func recordEvalTelemetry(ctx context.Context, kind, key string, res bool) {
	if we := telemetry.WideEventFromContext(ctx); we != nil {
		if kind == flagKindKillSwitch {
			we.RecordKillSwitch(key, res)
		} else {
			we.RecordFlag(key, res)
		}
	}
	if span := trace.SpanFromContext(ctx); span.IsRecording() {
		span.AddEvent(eventFeatureFlagEvaluation, trace.WithAttributes(
			semconv.FeatureFlagKey(key),
			semconv.FeatureFlagResultValueKey.Bool(res),
			attribute.String(attrFlagKind, kind),
		))
	}
}

func releaseRuleFromDefinition(def ReleaseDefinition) ReleaseRule {
	return ReleaseRule{
		Key:            def.Key,
		Scope:          def.Scope,
		Enabled:        def.DefaultEnabled,
		RolloutBasisPt: def.DefaultRolloutPt,
		Description:    def.Description,
	}
}

func isReleaseExpired(rule ReleaseRule, now time.Time) bool {
	return rule.ExpiresAt != nil && !now.Before(*rule.ExpiresAt)
}

func evalReleaseRule(snap *snapshotData, key string, rule ReleaseRule, evalCtx EvalContext, now time.Time) bool {
	if isReleaseExpired(rule, now) || !rule.Enabled {
		return false
	}
	if isBlockedByTier2(rule, evalCtx) {
		return false
	}
	if isAllowedByTier3(snap, rule, evalCtx) {
		return true
	}
	return evalRolloutTier4(key, rule, evalCtx)
}

func isBlockedByTier2(rule ReleaseRule, evalCtx EvalContext) bool {
	if evalCtx.UserID != uuid.Nil() && slices.Contains(rule.BlockUserIDs, evalCtx.UserID) {
		return true
	}
	return evalCtx.TenantID != uuid.Nil() && slices.Contains(rule.BlockTenantIDs, evalCtx.TenantID)
}

func isAllowedByTier3(snap *snapshotData, rule ReleaseRule, evalCtx EvalContext) bool {
	if evalCtx.UserID != uuid.Nil() && slices.Contains(rule.AllowUserIDs, evalCtx.UserID) {
		return true
	}
	if evalCtx.TenantID != uuid.Nil() && slices.Contains(rule.AllowTenantIDs, evalCtx.TenantID) {
		return true
	}
	if snap == nil || len(rule.Segments) == 0 {
		return false
	}
	for _, segKey := range rule.Segments {
		seg, ok := snap.segments[segKey]
		if !ok {
			continue
		}
		if evalCtx.UserID != uuid.Nil() && slices.Contains(seg.UserIDs, evalCtx.UserID) {
			return true
		}
		if evalCtx.TenantID != uuid.Nil() && slices.Contains(seg.TenantIDs, evalCtx.TenantID) {
			return true
		}
	}
	return false
}

func evalRolloutTier4(key string, rule ReleaseRule, evalCtx EvalContext) bool {
	if rule.RolloutBasisPt >= MaxRolloutBasisPoints {
		return true
	}
	if rule.RolloutBasisPt == 0 {
		return false
	}
	subjectID := evalCtx.TenantID
	if rule.Scope == ScopeUser {
		subjectID = evalCtx.UserID
	}
	if subjectID == uuid.Nil() {
		return false
	}
	return bucketBasisPoints(key, subjectID) < rule.RolloutBasisPt
}

func resolveEvalContext(ctx context.Context, explicitTenantID uuid.UUID) EvalContext {
	evalCtx := EvalContext{TenantID: explicitTenantID}
	if ctx == nil {
		return evalCtx
	}
	if ac, ok := authctx.FromContext(ctx); ok {
		if evalCtx.TenantID == uuid.Nil() {
			evalCtx.TenantID = ac.TenantID
		}
		if ac.CredentialKind != authctx.CredentialTenantAPIKey && ac.CredentialKind != authctx.CredentialWorkspace &&
			(ac.Plane == authctx.PlaneCustomer || ac.Plane == authctx.PlaneMachine) {
			evalCtx.UserID = ac.ActorID
		}
	}
	return evalCtx
}

func bucketBasisPoints(flagKey string, subjectID uuid.UUID) uint16 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(flagKey))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write(subjectID[:])
	return uint16(h.Sum64() % uint64(MaxRolloutBasisPoints))
}

func cloneKillSwitchRule(r KillSwitchRule) KillSwitchRule {
	cp := r
	cp.ExemptTenantIDs = slices.Clone(r.ExemptTenantIDs)
	if r.UpdatedByStaffID != nil {
		cp.UpdatedByStaffID = new(*r.UpdatedByStaffID)
	}
	return cp
}

func cloneReleaseRule(r ReleaseRule) ReleaseRule {
	cp := r
	cp.Segments = slices.Clone(r.Segments)
	cp.AllowTenantIDs = slices.Clone(r.AllowTenantIDs)
	cp.BlockTenantIDs = slices.Clone(r.BlockTenantIDs)
	cp.AllowUserIDs = slices.Clone(r.AllowUserIDs)
	cp.BlockUserIDs = slices.Clone(r.BlockUserIDs)
	if r.ExpiresAt != nil {
		cp.ExpiresAt = new(*r.ExpiresAt)
	}
	if r.UpdatedByStaffID != nil {
		cp.UpdatedByStaffID = new(*r.UpdatedByStaffID)
	}
	return cp
}

func cloneSegment(seg Segment) Segment {
	cp := seg
	cp.TenantIDs = slices.Clone(seg.TenantIDs)
	cp.UserIDs = slices.Clone(seg.UserIDs)
	if seg.UpdatedByStaffID != nil {
		cp.UpdatedByStaffID = new(*seg.UpdatedByStaffID)
	}
	return cp
}
