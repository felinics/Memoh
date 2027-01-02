package rpckit

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	reservedAuthenticatedPermission authctx.Permission = "authenticated"
	// defaultCompressMinBytes avoids spending gzip CPU on tiny RPC payloads (< 1 KiB).
	defaultCompressMinBytes = 1024
)

var captchaActionPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,63}$`)

// MethodRule holds the validated 4-axis authorization policy and optional captcha action extracted from
// memoh.common.v1.service_auth, memoh.common.v1.method_auth, and memoh.common.v1.captcha.
type MethodRule struct {
	// Plane specifies the physical authentication plane declared on the enclosing service.
	Plane commonv1.Plane
	// Auth specifies whether the procedure is public or requires authentication.
	Auth commonv1.AuthRequirement
	// Scope specifies the customer-plane authorization scope (account or tenant).
	Scope commonv1.AuthScope
	// AllowMachine reports whether non-interactive machine credentials may invoke the procedure.
	AllowMachine bool
	// Permission specifies the capability permission enforced before procedure execution, if any.
	Permission authctx.Permission
	// SkipSessionRenewal reports whether an authenticated non-internal RPC opts out of sliding browser-session renewal.
	SkipSessionRenewal bool
	// CaptchaAction specifies the optional human-verification action declared by memoh.common.v1.captcha.
	CaptchaAction string
}

// ProcedureMeta records a mounted ConnectRPC procedure and its declared authorization and captcha metadata for offline contract tests.
type ProcedureMeta struct {
	// Procedure is the full ConnectRPC procedure path (e.g. "/pkg.v1.Service/Method").
	Procedure string
	// Plane is the declared physical service plane from memoh.common.v1.service_auth.
	Plane commonv1.Plane
	// Auth is the declared authentication requirement from memoh.common.v1.method_auth.
	Auth commonv1.AuthRequirement
	// Scope is the declared customer-plane authorization scope from memoh.common.v1.method_auth.
	Scope commonv1.AuthScope
	// AllowMachine reports whether machine credentials are permitted by memoh.common.v1.method_auth.
	AllowMachine bool
	// Permission is the declared permission string from memoh.common.v1.method_auth.
	Permission authctx.Permission
	// SkipSessionRenewal reports whether memoh.common.v1.method_auth opts this procedure out of sliding browser-session renewal.
	SkipSessionRenewal bool
	// CaptchaAction is the declared captcha action from memoh.common.v1.captcha, if any.
	CaptchaAction string
	// Annotated reports whether service_auth, method_auth, and any optional captcha extension were valid for the registrar plane.
	Annotated bool
}

// ServiceRegistrar mounts ConnectRPC service handlers bound to a single physical plane while
// extracting and enforcing memoh.common.v1.service_auth, memoh.common.v1.method_auth, and
// optional memoh.common.v1.captcha rules in a fixed security-stage order:
// OTel -> panic recovery -> pre-auth interceptors -> complete-mediation auth -> optional captcha -> post-auth interceptors.
type ServiceRegistrar struct {
	plane                commonv1.Plane
	mu                   sync.RWMutex
	otelInterceptor      connect.ServerInterceptor
	preAuthInterceptors  []connect.ServerInterceptor
	captchaVerifier      CaptchaVerifier
	postAuthInterceptors []connect.ServerInterceptor
	httpOpts             []connecthttp.Option
	procedures           []ProcedureMeta
	services             map[string]struct{}
	validationErrors     []error
	rules                atomic.Pointer[map[string]MethodRule]
}

type procedureAnnotationError struct {
	Procedure string
	cause     error
}

// NewRegistrar constructs a ServiceRegistrar bound strictly to plane with built-in panic recovery
// and complete-mediation authorization. It panics if plane is unspecified or unsupported.
func NewRegistrar(plane commonv1.Plane) *ServiceRegistrar {
	if !isValidServicePlane(plane) {
		panic(fmt.Sprintf("rpckit: NewRegistrar requires PLANE_CUSTOMER, PLANE_STAFF, or PLANE_INTERNAL, got %v", plane))
	}
	reg := &ServiceRegistrar{
		plane:    plane,
		services: make(map[string]struct{}),
	}
	empty := make(map[string]MethodRule)
	reg.rules.Store(&empty)
	return reg
}

// Plane returns the physical listener plane enforced by this registrar.
func (r *ServiceRegistrar) Plane() commonv1.Plane {
	if r == nil {
		return commonv1.Plane_PLANE_UNSPECIFIED
	}
	return r.plane
}

// SetOTelInterceptor configures the outermost OpenTelemetry server interceptor applied ahead of panic recovery
// on subsequent Mount/MountRouter calls. Passing nil clears the slot.
func (r *ServiceRegistrar) SetOTelInterceptor(ic connect.ServerInterceptor) {
	r.mu.Lock()
	r.otelInterceptor = ic
	r.mu.Unlock()
}

// UseBeforeAuth appends ConnectRPC server interceptors executed after panic recovery and before complete-mediation
// authorization on subsequent Mount/MountRouter calls (for example explicit-bearer or internal-token verification).
func (r *ServiceRegistrar) UseBeforeAuth(interceptors ...connect.ServerInterceptor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ic := range interceptors {
		if ic != nil {
			r.preAuthInterceptors = append(r.preAuthInterceptors, ic)
		}
	}
}

// SetCaptchaVerifier configures the human-verification verifier enforced immediately after complete-mediation
// authorization on annotated PLANE_CUSTOMER unary procedures.
// It panics if r or verifier is nil, or if r is not bound to PLANE_CUSTOMER.
func (r *ServiceRegistrar) SetCaptchaVerifier(verifier CaptchaVerifier) {
	if r == nil {
		panic("rpckit: SetCaptchaVerifier requires non-nil ServiceRegistrar")
	}
	if verifier == nil {
		panic("rpckit: SetCaptchaVerifier requires non-nil CaptchaVerifier")
	}
	if r.plane != commonv1.Plane_PLANE_CUSTOMER {
		panic(fmt.Sprintf("rpckit: SetCaptchaVerifier requires PLANE_CUSTOMER, got %v", r.plane))
	}
	r.mu.Lock()
	r.captchaVerifier = verifier
	r.mu.Unlock()
}

// Use appends ConnectRPC server interceptors executed after complete-mediation authorization (and optional captcha
// verification) on subsequent Mount/MountRouter calls.
func (r *ServiceRegistrar) Use(interceptors ...connect.ServerInterceptor) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ic := range interceptors {
		if ic != nil {
			r.postAuthInterceptors = append(r.postAuthInterceptors, ic)
		}
	}
}

// UseHTTPOptions appends default connecthttp.Options applied to every subsequent Mount/MountRouter
// call on r (for example, aligning connecthttp.WithReadMaxBytes with ServerConfig.MaxBodyBytes).
// Per-mount httpOpts passed directly to Mount/MountRouter are appended after these defaults and win.
func (r *ServiceRegistrar) UseHTTPOptions(opts ...connecthttp.Option) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, opt := range opts {
		if opt != nil {
			r.httpOpts = append(r.httpOpts, opt)
		}
	}
}

// ServerInterceptors returns the ordered Connect ServerInterceptors configured for this registrar:
// optional OTel -> panic recovery -> pre-auth interceptors -> complete-mediation auth -> optional captcha -> post-auth interceptors.
func (r *ServiceRegistrar) ServerInterceptors() []connect.ServerInterceptor {
	r.mu.RLock()
	otelIC := r.otelInterceptor
	preAuth := slices.Clone(r.preAuthInterceptors)
	capVerifier := r.captchaVerifier
	postAuth := slices.Clone(r.postAuthInterceptors)
	r.mu.RUnlock()

	extra := 2 // recovery + complete-mediation auth
	if otelIC != nil {
		extra++
	}
	if capVerifier != nil {
		extra++
	}
	chain := make([]connect.ServerInterceptor, 0, extra+len(preAuth)+len(postAuth))
	if otelIC != nil {
		chain = append(chain, otelIC)
	}
	chain = append(chain, NewRecoveryInterceptor())
	chain = append(chain, preAuth...)
	chain = append(chain, (&authInterceptor{reg: r}).intercept)
	if capVerifier != nil {
		chain = append(chain, (&captchaInterceptor{reg: r, verifier: capVerifier}).intercept)
	}
	chain = append(chain, postAuth...)
	return chain
}

// Mount extracts memoh.common.v1.service_auth and memoh.common.v1.method_auth extensions from sd, records procedure metadata,
// builds a Connect v2 server with this registrar's interceptors, invokes register, and mounts the handler onto mux.
func (r *ServiceRegistrar) Mount(
	mux *http.ServeMux,
	sd protoreflect.ServiceDescriptor,
	register func(*connect.Server),
	httpOpts ...connecthttp.Option,
) {
	r.recordDescriptor(sd)
	if mux == nil || register == nil {
		return
	}
	prefix, _, handler, ok := r.buildMountedHandler(sd, register, httpOpts...)
	if !ok {
		return
	}
	mux.Handle(prefix, handler)
}

// MountRouter extracts memoh.common.v1.service_auth and memoh.common.v1.method_auth extensions from sd, builds a Connect v2
// server with this registrar's interceptors, invokes register, and mounts the handler onto an *httpkit.Router.
func (r *ServiceRegistrar) MountRouter(
	rt *httpkit.Router,
	sd protoreflect.ServiceDescriptor,
	register func(*connect.Server),
	httpOpts ...connecthttp.Option,
) {
	r.recordDescriptor(sd)
	if rt == nil || register == nil {
		return
	}
	prefix, procs, handler, ok := r.buildMountedHandler(sd, register, httpOpts...)
	if !ok {
		return
	}
	rt.MountConnectProcedures(prefix, procs, handler)
}

// Procedures returns a snapshot of all mounted procedures and their authorization metadata.
func (r *ServiceRegistrar) Procedures() []ProcedureMeta {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.procedures)
}

// RegisteredServices returns a deterministic, sorted, deduplicated snapshot of fully-qualified
// ConnectRPC service names registered on r.
func (r *ServiceRegistrar) RegisteredServices() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.services) == 0 {
		return nil
	}
	out := make([]string, 0, len(r.services))
	for svc := range r.services {
		out = append(out, svc)
	}
	slices.Sort(out)
	return out
}

// RuleForProcedure performs a lock-free lookup in the registrar's immutable procedure rule table.
func (r *ServiceRegistrar) RuleForProcedure(procedure string) (MethodRule, bool) {
	if r == nil {
		return MethodRule{}, false
	}
	tbl := r.rules.Load()
	if tbl == nil {
		return MethodRule{}, false
	}
	rule, ok := (*tbl)[procedure]
	return rule, ok
}

// ExtractServiceRules validates and extracts the declared MethodRules for sd on plane without
// mounting any HTTP routes or mutating a ServiceRegistrar, enforcing the same plane, method_auth,
// duplicate-procedure, and cross-service captcha-action uniqueness invariants as ServiceRegistrar.
// Callers use this when a split API host projects authorization metadata for procedures served by
// a trusted peer host.
func ExtractServiceRules(plane commonv1.Plane, descriptors ...protoreflect.ServiceDescriptor) (map[string]MethodRule, error) {
	if !isValidServicePlane(plane) {
		return nil, fmt.Errorf("rpckit: ExtractServiceRules requires PLANE_CUSTOMER, PLANE_STAFF, or PLANE_INTERNAL, got %v", plane)
	}
	if len(descriptors) == 0 {
		return nil, errors.New("rpckit: ExtractServiceRules requires at least one ServiceDescriptor")
	}
	rules := make(map[string]MethodRule)
	for _, sd := range descriptors {
		if sd == nil {
			return nil, errors.New("rpckit: nil ServiceDescriptor passed to ExtractServiceRules")
		}
		servicePlane, err := extractServicePlane(sd, plane)
		if err != nil {
			return nil, err
		}
		methods := sd.Methods()
		for i := range methods.Len() {
			md := methods.Get(i)
			proc := "/" + string(sd.FullName()) + "/" + string(md.Name())
			rule, ruleErr := extractMethodRule(servicePlane, proc, md)
			if ruleErr != nil {
				return nil, &procedureAnnotationError{Procedure: proc, cause: ruleErr}
			}
			if _, exists := rules[proc]; exists {
				return nil, fmt.Errorf("rpckit: duplicate procedure registration %s", proc)
			}
			if rule.CaptchaAction != "" {
				if otherProc, dup := findDuplicateCaptchaAction(rules, proc, rule.CaptchaAction); dup {
					return nil, &procedureAnnotationError{
						Procedure: proc,
						cause:     fmt.Errorf("rpckit: procedure %s reuses (memoh.common.v1.captcha) action %q already registered on %s", proc, rule.CaptchaAction, otherProc),
					}
				}
			}
			rules[proc] = rule
		}
	}
	return rules, nil
}

// ValidateAllAnnotated returns a descriptive joined error if any mounted service or procedure lacked a valid
// memoh.common.v1.service_auth, memoh.common.v1.method_auth, or optional memoh.common.v1.captcha rule matching
// this registrar's physical plane.
func (r *ServiceRegistrar) ValidateAllAnnotated() error {
	r.mu.RLock()
	errs := slices.Clone(r.validationErrors)
	r.mu.RUnlock()
	return errors.Join(errs...)
}

func (r *ServiceRegistrar) buildMountedHandler(
	sd protoreflect.ServiceDescriptor,
	register func(*connect.Server),
	httpOpts ...connecthttp.Option,
) (string, []string, http.Handler, bool) {
	srv := connect.NewServer(r.ServerInterceptors()...)
	register(srv)
	prefix := servicePrefixFromDescriptorOrServer(sd, srv)
	if prefix == "" {
		return "", nil, nil, false
	}
	procs := proceduresFromDescriptorOrServer(sd, srv)
	r.mu.RLock()
	mountOpts := make([]connecthttp.Option, 0, len(r.httpOpts)+len(httpOpts)+1)
	mountOpts = append(mountOpts, connecthttp.WithCompressMinBytes(defaultCompressMinBytes))
	mountOpts = append(mountOpts, r.httpOpts...)
	r.mu.RUnlock()
	mountOpts = append(mountOpts, httpOpts...)
	subMux := http.NewServeMux()
	connecthttp.Mount(subMux, srv, mountOpts...)
	r.recordServicePath(prefix)
	return prefix, procs, r.authorizeWebSocketUpgrade(wrapConnectHandler(subMux)), true
}

func (r *ServiceRegistrar) recordDescriptor(sd protoreflect.ServiceDescriptor) {
	if sd == nil {
		r.mu.Lock()
		r.validationErrors = append(r.validationErrors, errors.New("rpckit: nil ServiceDescriptor passed to Mount"))
		r.mu.Unlock()
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	nextRules := maps.Clone(*r.rules.Load())
	servicePlane, svcErr := extractServicePlane(sd, r.plane)
	if svcErr != nil {
		r.recordInvalidServiceLocked(sd, servicePlane, svcErr, nextRules)
		r.rules.Store(&nextRules)
		return
	}
	r.recordServiceNameLocked(string(sd.FullName()))

	methods := sd.Methods()
	for i := range methods.Len() {
		md := methods.Get(i)
		proc := "/" + string(sd.FullName()) + "/" + string(md.Name())
		r.recordMethodRuleLocked(servicePlane, proc, md, nextRules)
	}
	r.rules.Store(&nextRules)
}

func (r *ServiceRegistrar) recordMethodRuleLocked(
	servicePlane commonv1.Plane,
	proc string,
	md protoreflect.MethodDescriptor,
	nextRules map[string]MethodRule,
) {
	rule, err := extractMethodRule(servicePlane, proc, md)
	if err != nil {
		r.validationErrors = append(r.validationErrors, &procedureAnnotationError{Procedure: proc, cause: err})
		r.procedures = append(r.procedures, procedureMetaFromRule(proc, rule, false))
		delete(nextRules, proc)
		return
	}

	if _, exists := nextRules[proc]; exists {
		r.validationErrors = append(r.validationErrors, fmt.Errorf("rpckit: duplicate procedure registration %s", proc))
	}
	if rule.CaptchaAction != "" {
		if otherProc, dup := findDuplicateCaptchaAction(nextRules, proc, rule.CaptchaAction); dup {
			r.validationErrors = append(r.validationErrors, &procedureAnnotationError{
				Procedure: proc,
				cause:     fmt.Errorf("rpckit: procedure %s reuses (memoh.common.v1.captcha) action %q already registered on %s", proc, rule.CaptchaAction, otherProc),
			})
			r.procedures = append(r.procedures, procedureMetaFromRule(proc, rule, false))
			delete(nextRules, proc)
			return
		}
	}
	nextRules[proc] = rule
	r.procedures = append(r.procedures, procedureMetaFromRule(proc, rule, true))
}

func (r *ServiceRegistrar) recordServicePath(path string) {
	name := normalizeServiceName(path)
	if name == "" {
		return
	}
	r.mu.Lock()
	r.recordServiceNameLocked(name)
	r.mu.Unlock()
}

func (r *ServiceRegistrar) recordServiceNameLocked(raw string) {
	name := normalizeServiceName(raw)
	if name == "" {
		return
	}
	if r.services == nil {
		r.services = make(map[string]struct{})
	}
	r.services[name] = struct{}{}
}

func (r *ServiceRegistrar) recordInvalidServiceLocked(
	sd protoreflect.ServiceDescriptor,
	servicePlane commonv1.Plane,
	svcErr error,
	nextRules map[string]MethodRule,
) {
	svcPath := "/" + string(sd.FullName()) + "/"
	r.validationErrors = append(r.validationErrors, &procedureAnnotationError{Procedure: svcPath, cause: svcErr})
	methods := sd.Methods()
	for i := range methods.Len() {
		proc := svcPath + string(methods.Get(i).Name())
		delete(nextRules, proc)
		r.procedures = append(r.procedures, ProcedureMeta{
			Procedure: proc,
			Plane:     servicePlane,
			Annotated: false,
		})
	}
}

func (e *procedureAnnotationError) Error() string { return e.cause.Error() }
func (e *procedureAnnotationError) Unwrap() error { return e.cause }

func procedureMetaFromRule(proc string, rule MethodRule, annotated bool) ProcedureMeta {
	return ProcedureMeta{
		Procedure:          proc,
		Plane:              rule.Plane,
		Auth:               rule.Auth,
		Scope:              rule.Scope,
		AllowMachine:       rule.AllowMachine,
		Permission:         rule.Permission,
		SkipSessionRenewal: rule.SkipSessionRenewal,
		CaptchaAction:      rule.CaptchaAction,
		Annotated:          annotated,
	}
}

func isValidServicePlane(plane commonv1.Plane) bool {
	switch plane {
	case commonv1.Plane_PLANE_CUSTOMER,
		commonv1.Plane_PLANE_STAFF,
		commonv1.Plane_PLANE_INTERNAL:
		return true
	case commonv1.Plane_PLANE_UNSPECIFIED:
		return false
	default:
		return false
	}
}

func servicePrefixFromDescriptorOrServer(sd protoreflect.ServiceDescriptor, srv *connect.Server) string {
	if sd != nil {
		return "/" + string(sd.FullName()) + "/"
	}
	for spec := range srv.Specs() {
		if idx := strings.LastIndexByte(spec.Procedure, '/'); idx > 0 {
			return spec.Procedure[:idx+1]
		}
	}
	return ""
}

func proceduresFromDescriptorOrServer(sd protoreflect.ServiceDescriptor, srv *connect.Server) []string {
	if sd != nil {
		methods := sd.Methods()
		procs := make([]string, 0, methods.Len())
		for i := range methods.Len() {
			procs = append(procs, "/"+string(sd.FullName())+"/"+string(methods.Get(i).Name()))
		}
		return procs
	}
	var procs []string
	for spec := range srv.Specs() {
		procs = append(procs, spec.Procedure)
	}
	return procs
}

func extractServicePlane(sd protoreflect.ServiceDescriptor, expected commonv1.Plane) (commonv1.Plane, error) {
	opts := sd.Options()
	if opts == nil || !proto.HasExtension(opts, commonv1.E_ServiceAuth) {
		return commonv1.Plane_PLANE_UNSPECIFIED, fmt.Errorf("rpckit: service %s is missing mandatory (memoh.common.v1.service_auth) option", sd.FullName())
	}
	ext, ok := proto.GetExtension(opts, commonv1.E_ServiceAuth).(*commonv1.ServiceAuthRule)
	if !ok || ext == nil {
		return commonv1.Plane_PLANE_UNSPECIFIED, fmt.Errorf("rpckit: service %s has invalid (memoh.common.v1.service_auth) extension", sd.FullName())
	}
	plane := ext.GetPlane()
	if !isValidServicePlane(plane) {
		return plane, fmt.Errorf("rpckit: service %s has invalid plane %v in (memoh.common.v1.service_auth)", sd.FullName(), plane)
	}
	if plane != expected {
		return plane, fmt.Errorf("rpckit: service %s declares plane %s, cannot mount on %s registrar", sd.FullName(), plane, expected)
	}
	return plane, nil
}

func extractMethodRule(servicePlane commonv1.Plane, proc string, md protoreflect.MethodDescriptor) (MethodRule, error) {
	opts := md.Options()
	if opts == nil || !proto.HasExtension(opts, commonv1.E_MethodAuth) {
		return MethodRule{Plane: servicePlane}, fmt.Errorf("rpckit: procedure %s is missing mandatory (memoh.common.v1.method_auth) option", proc)
	}
	ext, ok := proto.GetExtension(opts, commonv1.E_MethodAuth).(*commonv1.MethodAuthRule)
	if !ok || ext == nil {
		return MethodRule{Plane: servicePlane}, fmt.Errorf("rpckit: procedure %s has invalid (memoh.common.v1.method_auth) extension", proc)
	}
	rule, err := validateMethodAuthRule(servicePlane, proc, ext)
	if err != nil {
		return rule, err
	}
	captchaAction, captchaErr := extractCaptchaAction(servicePlane, rule, proc, md)
	if captchaErr != nil {
		return rule, captchaErr
	}
	rule.CaptchaAction = captchaAction
	return rule, nil
}

func extractCaptchaAction(
	servicePlane commonv1.Plane,
	rule MethodRule,
	proc string,
	md protoreflect.MethodDescriptor,
) (string, error) {
	opts := md.Options()
	if opts == nil || !proto.HasExtension(opts, commonv1.E_Captcha) {
		return "", nil
	}
	ext, ok := proto.GetExtension(opts, commonv1.E_Captcha).(*commonv1.CaptchaRule)
	if !ok || ext == nil {
		return "", fmt.Errorf("rpckit: procedure %s has invalid (memoh.common.v1.captcha) extension", proc)
	}
	if servicePlane != commonv1.Plane_PLANE_CUSTOMER {
		return "", fmt.Errorf("rpckit: procedure %s declares (memoh.common.v1.captcha), which is only allowed on PLANE_CUSTOMER procedures", proc)
	}
	if md.IsStreamingClient() || md.IsStreamingServer() {
		return "", fmt.Errorf("rpckit: procedure %s declares (memoh.common.v1.captcha), which is not allowed on streaming RPCs", proc)
	}
	if rule.AllowMachine {
		return "", fmt.Errorf("rpckit: procedure %s declares (memoh.common.v1.captcha), which is not allowed when allow_machine=true", proc)
	}
	if rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC &&
		rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED {
		return "", fmt.Errorf("rpckit: procedure %s declares (memoh.common.v1.captcha) with unsupported auth requirement %v", proc, rule.Auth)
	}
	rawAction := ext.GetAction()
	if rawAction != strings.TrimSpace(rawAction) {
		return "", fmt.Errorf("rpckit: procedure %s captcha action %q must not have leading or trailing whitespace", proc, rawAction)
	}
	if !captchaActionPattern.MatchString(rawAction) {
		return "", fmt.Errorf("rpckit: procedure %s captcha action %q must match ^[a-z][a-z0-9_]{1,63}$", proc, rawAction)
	}
	return rawAction, nil
}

func findDuplicateCaptchaAction(rules map[string]MethodRule, proc, action string) (string, bool) {
	for existingProc, existingRule := range rules {
		if existingProc != proc && existingRule.CaptchaAction == action {
			return existingProc, true
		}
	}
	return "", false
}

func validateMethodAuthRule(servicePlane commonv1.Plane, proc string, ext *commonv1.MethodAuthRule) (MethodRule, error) {
	rawPerm := ext.GetPermission()
	trimmedPerm := strings.TrimSpace(rawPerm)
	candidate := MethodRule{
		Plane:              servicePlane,
		Auth:               ext.GetAuth(),
		Scope:              ext.GetScope(),
		AllowMachine:       ext.GetAllowMachine(),
		Permission:         authctx.Permission(trimmedPerm),
		SkipSessionRenewal: ext.GetSkipSessionRenewal(),
	}
	if rawPerm != trimmedPerm {
		return candidate, fmt.Errorf("rpckit: procedure %s permission %q must not have leading or trailing whitespace", proc, rawPerm)
	}

	switch candidate.Auth {
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC:
		if err := validatePublicMethodRule(proc, candidate); err != nil {
			return candidate, err
		}
		return candidate, nil
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED:
		if err := validateRequiredMethodRule(proc, candidate); err != nil {
			return candidate, err
		}
		return candidate, nil
	case commonv1.AuthRequirement_AUTH_REQUIREMENT_UNSPECIFIED:
		return candidate, fmt.Errorf("rpckit: procedure %s has AUTH_REQUIREMENT_UNSPECIFIED in (memoh.common.v1.method_auth)", proc)
	default:
		return candidate, fmt.Errorf("rpckit: procedure %s has unknown auth requirement %v in (memoh.common.v1.method_auth)", proc, candidate.Auth)
	}
}

func validatePublicMethodRule(proc string, rule MethodRule) error {
	if rule.Plane == commonv1.Plane_PLANE_INTERNAL {
		return fmt.Errorf("rpckit: PLANE_INTERNAL procedure %s must not use AUTH_REQUIREMENT_PUBLIC", proc)
	}
	if rule.Scope != commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED {
		return fmt.Errorf("rpckit: AUTH_REQUIREMENT_PUBLIC procedure %s must not set scope (%s)", proc, rule.Scope)
	}
	if rule.AllowMachine {
		return fmt.Errorf("rpckit: AUTH_REQUIREMENT_PUBLIC procedure %s must not set allow_machine=true", proc)
	}
	if rule.Permission != "" {
		return fmt.Errorf("rpckit: AUTH_REQUIREMENT_PUBLIC procedure %s must not set permission %q", proc, rule.Permission)
	}
	if rule.SkipSessionRenewal {
		return fmt.Errorf("rpckit: AUTH_REQUIREMENT_PUBLIC procedure %s must not set skip_session_renewal=true", proc)
	}
	return nil
}

func validateRequiredMethodRule(proc string, rule MethodRule) error {
	switch rule.Plane {
	case commonv1.Plane_PLANE_INTERNAL:
		return validateInternalMethodRule(proc, rule)
	case commonv1.Plane_PLANE_STAFF:
		return validateStaffMethodRule(proc, rule)
	case commonv1.Plane_PLANE_CUSTOMER:
		return validateCustomerMethodRule(proc, rule)
	case commonv1.Plane_PLANE_UNSPECIFIED:
		return fmt.Errorf("rpckit: procedure %s has PLANE_UNSPECIFIED", proc)
	default:
		return fmt.Errorf("rpckit: procedure %s has unsupported plane %v", proc, rule.Plane)
	}
}

func validateInternalMethodRule(proc string, rule MethodRule) error {
	if rule.Scope != commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED {
		return fmt.Errorf("rpckit: PLANE_INTERNAL procedure %s must not set scope (%s)", proc, rule.Scope)
	}
	if rule.AllowMachine {
		return fmt.Errorf("rpckit: PLANE_INTERNAL procedure %s must not set allow_machine=true", proc)
	}
	if rule.Permission != "" {
		return fmt.Errorf("rpckit: PLANE_INTERNAL procedure %s must not set permission %q", proc, rule.Permission)
	}
	if rule.SkipSessionRenewal {
		return fmt.Errorf("rpckit: PLANE_INTERNAL procedure %s must not set skip_session_renewal=true", proc)
	}
	return nil
}

func validateStaffMethodRule(proc string, rule MethodRule) error {
	if rule.Scope != commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED {
		return fmt.Errorf("rpckit: PLANE_STAFF procedure %s must not set scope (%s)", proc, rule.Scope)
	}
	if rule.AllowMachine {
		return fmt.Errorf("rpckit: PLANE_STAFF procedure %s must not set allow_machine=true", proc)
	}
	if rule.Permission != "" && (!strings.HasPrefix(string(rule.Permission), authctx.StaffPermissionPrefix) || len(rule.Permission) <= len(authctx.StaffPermissionPrefix)) {
		return fmt.Errorf("rpckit: PLANE_STAFF procedure %s permission must start with %q, got %q", proc, authctx.StaffPermissionPrefix, rule.Permission)
	}
	return nil
}

func validateCustomerMethodRule(proc string, rule MethodRule) error {
	switch rule.Scope {
	case commonv1.AuthScope_AUTH_SCOPE_ACCOUNT:
		if !rule.AllowMachine {
			if rule.Permission != "" {
				return fmt.Errorf("rpckit: AUTH_SCOPE_ACCOUNT procedure %s with allow_machine=false must omit permission, got %q", proc, rule.Permission)
			}
			return nil
		}
		return validateCustomerPermission(proc, rule.Permission)
	case commonv1.AuthScope_AUTH_SCOPE_TENANT:
		return validateCustomerPermission(proc, rule.Permission)
	case commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED:
		return fmt.Errorf("rpckit: PLANE_CUSTOMER procedure %s requires AUTH_SCOPE_ACCOUNT or AUTH_SCOPE_TENANT", proc)
	default:
		return fmt.Errorf("rpckit: PLANE_CUSTOMER procedure %s has unsupported scope %v", proc, rule.Scope)
	}
}

func validateCustomerPermission(proc string, perm authctx.Permission) error {
	if perm == "" {
		return fmt.Errorf("rpckit: PLANE_CUSTOMER procedure %s requires a non-empty permission", proc)
	}
	if perm == authctx.Public || perm == reservedAuthenticatedPermission || strings.HasPrefix(string(perm), authctx.StaffPermissionPrefix) {
		return fmt.Errorf("rpckit: PLANE_CUSTOMER procedure %s must not use reserved or staff permission %q", proc, perm)
	}
	return nil
}
