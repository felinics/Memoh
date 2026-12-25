// Package app provides an explicit, reflection-free module container for assembling
// domain modules across HTTP/RPC planes, workers, domain events, feature flags,
// capability discovery, RBAC permission contributions, background loops, and LIFO shutdown.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/circuitbreaker"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/telemetry"
)

// PublicMounter is implemented by modules exposing customer-plane ConnectRPC or HTTP routes.
type PublicMounter interface {
	// RegisterPublic mounts customer-plane ConnectRPC services and edge HTTP routes.
	RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router)
}

// AdminMounter is implemented by modules exposing isolated staff-plane ConnectRPC or HTTP routes.
type AdminMounter interface {
	// RegisterAdmin mounts staff-plane ConnectRPC services and admin HTTP routes.
	RegisterAdmin(reg *rpckit.ServiceRegistrar, router *httpkit.Router)
}

// InternalMounter is implemented by modules exposing trusted workload-plane internal ConnectRPC or HTTP routes.
type InternalMounter interface {
	// RegisterInternal mounts internal workload-plane ConnectRPC services and HTTP routes.
	RegisterInternal(reg *rpckit.ServiceRegistrar, router *httpkit.Router)
}

// WorkerRegistrar is implemented by modules registering River background job workers and queues.
type WorkerRegistrar interface {
	// RegisterWorkers attaches module workers and queue capacities to reg.
	RegisterWorkers(reg *jobs.Registry)
}

// EventRegistrar is implemented by modules subscribing to transactional CloudEvents domain events.
type EventRegistrar interface {
	// RegisterEventSubscribers registers module event consumers onto reg.
	RegisterEventSubscribers(reg *events.SubscriberRegistry)
}

// FlagRegistrar is implemented by modules declaring compile-time kill-switch and release-flag definitions.
type FlagRegistrar interface {
	// RegisterFlags registers the module's kill-switch and release-flag definitions into reg.
	RegisterFlags(reg *flags.Registry) error
}

// CircuitBreakerRegistrar is implemented by modules declaring compile-time automatic circuit breakers.
type CircuitBreakerRegistrar interface {
	// RegisterCircuitBreakers registers the module's circuit breaker definitions into reg.
	RegisterCircuitBreakers(reg *circuitbreaker.Registry) error
}

// BackgroundRunner is implemented by modules running long-lived background tasks (e.g. cache refreshers).
type BackgroundRunner interface {
	// RunBackground runs the module's background loop until ctx is canceled.
	RunBackground(ctx context.Context) error
}

// DrainHook is implemented by modules that must release or stop open-ended work
// (such as long-lived stream observers) as soon as process draining begins.
type DrainHook interface {
	// OnDrain notifies the module that graceful draining has started.
	OnDrain()
}

// Closer is implemented by modules owning resources that must be released on LIFO shutdown.
type Closer interface {
	// Close releases resources owned by the module.
	Close() error
}

// FeatureProvider is implemented by modules advertising client-discoverable capability feature identifiers.
type FeatureProvider interface {
	// SiteFeatures returns the capability feature identifiers provided by this module.
	SiteFeatures() []string
}

// RolePermissionSet aggregates RBAC permissions contributed by a module across tenant, staff, account, and lifeline scopes.
type RolePermissionSet struct {
	// TenantRoles maps canonical tenant role identifiers (e.g. OWNER, ADMIN, MEMBER) to additional permissions.
	TenantRoles map[string][]authctx.Permission
	// StaffRoles maps canonical staff role identifiers (e.g. READONLY, SUPPORT, OPS, SUPERADMIN) to additional permissions.
	StaffRoles map[string][]authctx.Permission
	// AccountPerms lists account-scoped permissions granted to authenticated customer sessions.
	AccountPerms []authctx.Permission
	// SuspendedLifeline lists tenant-scoped permissions permitted while a tenant is suspended.
	SuspendedLifeline []authctx.Permission
}

// RolePermissionContributor is implemented by modules contributing RBAC permissions into the IAM policy matrix.
type RolePermissionContributor interface {
	// RolePermissions returns the module's contributed RBAC permission set.
	RolePermissions() RolePermissionSet
}

// ContainerOption customizes Container construction.
type ContainerOption func(*Container)

// Container holds an ordered slice of modules and fans out lifecycle hooks via explicit interface assertions.
type Container struct {
	modules []any
	logger  *slog.Logger
}

// WithLogger attaches an optional structured logger used when recovering panics in RunBackground.
func WithLogger(logger *slog.Logger) ContainerOption {
	return func(c *Container) {
		c.logger = logger
	}
}

// NewContainer constructs an empty explicit module Container.
func NewContainer(opts ...ContainerOption) *Container {
	c := &Container{}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c
}

// Add appends non-nil modules in registration order. Callers must not pass typed nil pointers.
func (c *Container) Add(mods ...any) {
	if c == nil {
		return
	}
	for _, mod := range mods {
		if mod != nil {
			c.modules = append(c.modules, mod)
		}
	}
}

// MountPublic invokes RegisterPublic on every registered PublicMounter in registration order.
func (c *Container) MountPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if c == nil {
		return
	}
	for _, mod := range c.modules {
		if m, ok := mod.(PublicMounter); ok {
			m.RegisterPublic(reg, router)
		}
	}
}

// MountAdmin invokes RegisterAdmin on every registered AdminMounter in registration order.
func (c *Container) MountAdmin(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if c == nil {
		return
	}
	for _, mod := range c.modules {
		if m, ok := mod.(AdminMounter); ok {
			m.RegisterAdmin(reg, router)
		}
	}
}

// MountInternal invokes RegisterInternal on every registered InternalMounter in registration order.
func (c *Container) MountInternal(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if c == nil {
		return
	}
	for _, mod := range c.modules {
		if m, ok := mod.(InternalMounter); ok {
			m.RegisterInternal(reg, router)
		}
	}
}

// RegisterWorkers invokes RegisterWorkers on every registered WorkerRegistrar in registration order.
func (c *Container) RegisterWorkers(reg *jobs.Registry) {
	if c == nil {
		return
	}
	for _, mod := range c.modules {
		if m, ok := mod.(WorkerRegistrar); ok {
			m.RegisterWorkers(reg)
		}
	}
}

// RegisterEventSubscribers invokes RegisterEventSubscribers on every registered EventRegistrar in registration order.
func (c *Container) RegisterEventSubscribers(reg *events.SubscriberRegistry) {
	if c == nil {
		return
	}
	for _, mod := range c.modules {
		if m, ok := mod.(EventRegistrar); ok {
			m.RegisterEventSubscribers(reg)
		}
	}
}

// RegisterFlags invokes RegisterFlags on every registered FlagRegistrar in registration order, joining any errors.
func (c *Container) RegisterFlags(reg *flags.Registry) error {
	if c == nil {
		return nil
	}
	var errs []error
	for _, mod := range c.modules {
		if m, ok := mod.(FlagRegistrar); ok {
			if err := m.RegisterFlags(reg); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// RegisterCircuitBreakers invokes RegisterCircuitBreakers on every registered CircuitBreakerRegistrar, joining any errors.
func (c *Container) RegisterCircuitBreakers(reg *circuitbreaker.Registry) error {
	if c == nil {
		return nil
	}
	var errs []error
	for _, mod := range c.modules {
		if m, ok := mod.(CircuitBreakerRegistrar); ok {
			if err := m.RegisterCircuitBreakers(reg); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// SiteFeatures collects, deduplicates, and sorts capability feature identifiers from all FeatureProviders.
func (c *Container) SiteFeatures() []string {
	if c == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	for _, mod := range c.modules {
		fp, ok := mod.(FeatureProvider)
		if !ok {
			continue
		}
		for _, raw := range fp.SiteFeatures() {
			feat := strings.TrimSpace(raw)
			if feat == "" {
				continue
			}
			if _, dup := seen[feat]; dup {
				continue
			}
			seen[feat] = struct{}{}
			out = append(out, feat)
		}
	}
	slices.Sort(out)
	return out
}

// RolePermissions merges and deduplicates RBAC permissions from all RolePermissionContributors.
func (c *Container) RolePermissions() RolePermissionSet {
	out := RolePermissionSet{
		TenantRoles: make(map[string][]authctx.Permission),
		StaffRoles:  make(map[string][]authctx.Permission),
	}
	if c == nil {
		return out
	}
	for _, mod := range c.modules {
		rc, ok := mod.(RolePermissionContributor)
		if !ok {
			continue
		}
		set := rc.RolePermissions()
		mergeRoleMap(out.TenantRoles, set.TenantRoles)
		mergeRoleMap(out.StaffRoles, set.StaffRoles)
		out.AccountPerms = appendUniquePermissions(out.AccountPerms, set.AccountPerms)
		out.SuspendedLifeline = appendUniquePermissions(out.SuspendedLifeline, set.SuspendedLifeline)
	}
	return out
}

// RunBackground runs all registered BackgroundRunners concurrently with panic recovery until ctx is canceled.
// If any runner terminates unexpectedly with a non-nil error (or panics) while ctx is still active,
// sibling runners are canceled immediately and the error is returned.
func (c *Container) RunBackground(ctx context.Context) error {
	if c == nil {
		return nil
	}
	var runners []func(context.Context) error
	for _, mod := range c.modules {
		if m, ok := mod.(BackgroundRunner); ok {
			runners = append(runners, m.RunBackground)
		}
	}
	return runConcurrent(ctx, c.logger, "app.run_background", runners)
}

// NotifyDrain invokes OnDrain on every registered DrainHook in registration order.
func (c *Container) NotifyDrain() {
	if c == nil {
		return
	}
	for _, mod := range c.modules {
		if hook, ok := mod.(DrainHook); ok {
			hook.OnDrain()
		}
	}
}

// Close closes all registered Closers in LIFO reverse order and joins any returned errors.
func (c *Container) Close() error {
	if c == nil {
		return nil
	}
	var errs []error
	for _, mod := range slices.Backward(c.modules) {
		if closer, ok := mod.(Closer); ok {
			if err := closer.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func runConcurrent(ctx context.Context, logger *slog.Logger, component string, runners []func(context.Context) error) error {
	if len(runners) == 0 {
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	errCh := make(chan error, len(runners))
	for _, fn := range runners {
		go func(run func(context.Context) error) {
			var (
				done bool
				err  error
			)
			defer func() {
				if !done {
					err = fmt.Errorf("%s panicked", component)
				}
				errCh <- err
			}()
			defer telemetry.RecoverGoroutine(runCtx, logger, component)
			err = run(runCtx)
			done = true
		}(fn)
	}
	errs := make([]error, 0, len(runners))
	var canceledSiblings bool
	for range runners {
		err := <-errCh
		if err == nil {
			continue
		}
		if canceledSiblings && errors.Is(err, context.Canceled) {
			continue
		}
		errs = append(errs, err)
		if ctx.Err() == nil && !canceledSiblings {
			canceledSiblings = true
			cancel()
		}
	}
	return errors.Join(errs...)
}

func mergeRoleMap(dst, src map[string][]authctx.Permission) {
	for role, perms := range src {
		trimmedRole := strings.TrimSpace(role)
		if trimmedRole == "" {
			continue
		}
		dst[trimmedRole] = appendUniquePermissions(dst[trimmedRole], perms)
	}
}

func appendUniquePermissions(dst, src []authctx.Permission) []authctx.Permission {
	for _, perm := range src {
		trimmed := authctx.Permission(strings.TrimSpace(string(perm)))
		if trimmed == "" || slices.Contains(dst, trimmed) {
			continue
		}
		dst = append(dst, trimmed)
	}
	return dst
}
