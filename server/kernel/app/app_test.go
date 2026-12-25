package app_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/circuitbreaker"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type stubModule struct {
	name        string
	features    []string
	rolePerms   app.RolePermissionSet
	flagDefs    []flags.KillSwitchDefinition
	flagErr     error
	breakerDefs []circuitbreaker.Definition
	breakerErr  error
	bgErr       error
	panicBg     bool
	closeErr    error
	logMu       *sync.Mutex
	eventsLog   *[]string
}

type funcRunner struct {
	fn func(context.Context) error
}

func (m *stubModule) RegisterPublic(*rpckit.ServiceRegistrar, *httpkit.Router) {
	m.record("public")
}

func (m *stubModule) RegisterAdmin(*rpckit.ServiceRegistrar, *httpkit.Router) {
	m.record("admin")
}

func (m *stubModule) RegisterInternal(*rpckit.ServiceRegistrar, *httpkit.Router) {
	m.record("internal")
}

func (m *stubModule) RegisterWorkers(*jobs.Registry) {
	m.record("workers")
}

func (m *stubModule) RegisterEventSubscribers(*events.SubscriberRegistry) {
	m.record("events")
}

func (m *stubModule) RegisterFlags(reg *flags.Registry) error {
	m.record("flags")
	if m.flagErr != nil {
		return m.flagErr
	}
	if len(m.flagDefs) > 0 {
		return reg.RegisterKillSwitches(m.flagDefs...)
	}
	return nil
}

func (m *stubModule) RegisterCircuitBreakers(reg *circuitbreaker.Registry) error {
	m.record("breakers")
	if m.breakerErr != nil {
		return m.breakerErr
	}
	if len(m.breakerDefs) > 0 {
		return reg.Register(m.breakerDefs...)
	}
	return nil
}

func (m *stubModule) SiteFeatures() []string {
	return m.features
}

func (m *stubModule) RolePermissions() app.RolePermissionSet {
	return m.rolePerms
}

func (m *stubModule) RunBackground(context.Context) error {
	m.record("background")
	if m.panicBg {
		panic("background boom")
	}
	return m.bgErr
}

func (m *stubModule) OnDrain() {
	m.record("drain")
}

func (m *stubModule) Close() error {
	m.record("close")
	return m.closeErr
}

func (m *stubModule) record(step string) {
	m.logMu.Lock()
	defer m.logMu.Unlock()
	*m.eventsLog = append(*m.eventsLog, m.name+":"+step)
}

func TestContainerMountFeaturesRolesLIFOCloseAndConcurrency(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var trace []string

	errCloseA := errors.New("close a failed")

	modA := &stubModule{
		name:     "a",
		features: []string{"zeta", "alpha", " ", "alpha"},
		rolePerms: app.RolePermissionSet{
			TenantRoles: map[string][]authctx.Permission{
				"OWNER":  {"res:read", "res:write"},
				"MEMBER": {"res:read"},
			},
			StaffRoles: map[string][]authctx.Permission{
				"OPS": {"staff:read", "staff:res:write"},
			},
			AccountPerms:      []authctx.Permission{"acct:read", "acct:read"},
			SuspendedLifeline: []authctx.Permission{"res:read"},
		},
		flagDefs: []flags.KillSwitchDefinition{
			{Key: "demo.alpha.enabled"},
		},
		breakerDefs: []circuitbreaker.Definition{
			{Key: "demo.alpha.breaker", DefaultPolicy: circuitbreaker.DefaultPolicy()},
		},
		closeErr:  errCloseA,
		logMu:     &mu,
		eventsLog: &trace,
	}
	modB := &stubModule{
		name:     "b",
		features: []string{"beta", "alpha"},
		rolePerms: app.RolePermissionSet{
			TenantRoles: map[string][]authctx.Permission{
				"OWNER": {"res:write", "res:delete"},
			},
			StaffRoles: map[string][]authctx.Permission{
				"OPS":        {"staff:res:write", "staff:extra:write"},
				"SUPERADMIN": {"staff:read"},
			},
			AccountPerms:      []authctx.Permission{"acct:read", "acct:extra"},
			SuspendedLifeline: []authctx.Permission{"res:read", "res:lifeline"},
		},
		panicBg:   true,
		logMu:     &mu,
		eventsLog: &trace,
	}

	c := app.NewContainer()
	c.Add(nil, modA, modB)

	pubReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	adminReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_STAFF)
	intReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	rt := httpkit.NewRouter()

	c.MountPublic(pubReg, rt)
	c.MountAdmin(adminReg, rt)
	c.MountInternal(intReg, rt)
	c.RegisterWorkers(jobs.NewRegistry())
	c.RegisterEventSubscribers(events.NewSubscriberRegistry())

	flagReg := flags.NewRegistry()
	if err := c.RegisterFlags(flagReg); err != nil {
		t.Fatalf("RegisterFlags failed: %v", err)
	}
	if _, ok := flagReg.LookupKillSwitch("demo.alpha.enabled"); !ok {
		t.Fatal("expected demo.alpha.enabled to be registered")
	}

	breakerReg := circuitbreaker.NewRegistry()
	t.Cleanup(func() { _ = breakerReg.Close() })
	if err := c.RegisterCircuitBreakers(breakerReg); err != nil {
		t.Fatalf("RegisterCircuitBreakers failed: %v", err)
	}
	if _, ok := breakerReg.Lookup("demo.alpha.breaker"); !ok {
		t.Fatal("expected demo.alpha.breaker to be registered")
	}

	// SiteFeatures deduplicated & sorted.
	wantFeatures := []string{"alpha", "beta", "zeta"}
	if got := c.SiteFeatures(); !slices.Equal(got, wantFeatures) {
		t.Fatalf("SiteFeatures() = %v, want %v", got, wantFeatures)
	}

	// RolePermissions merged & deduplicated.
	perms := c.RolePermissions()
	if !slices.Equal(perms.TenantRoles["OWNER"], []authctx.Permission{"res:read", "res:write", "res:delete"}) {
		t.Fatalf("OWNER perms = %v", perms.TenantRoles["OWNER"])
	}
	if !slices.Equal(perms.TenantRoles["MEMBER"], []authctx.Permission{"res:read"}) {
		t.Fatalf("MEMBER perms = %v", perms.TenantRoles["MEMBER"])
	}
	if !slices.Equal(perms.StaffRoles["OPS"], []authctx.Permission{"staff:read", "staff:res:write", "staff:extra:write"}) {
		t.Fatalf("OPS perms = %v", perms.StaffRoles["OPS"])
	}
	if !slices.Equal(perms.StaffRoles["SUPERADMIN"], []authctx.Permission{"staff:read"}) {
		t.Fatalf("SUPERADMIN perms = %v", perms.StaffRoles["SUPERADMIN"])
	}
	if !slices.Equal(perms.AccountPerms, []authctx.Permission{"acct:read", "acct:extra"}) {
		t.Fatalf("AccountPerms = %v", perms.AccountPerms)
	}
	if !slices.Equal(perms.SuspendedLifeline, []authctx.Permission{"res:read", "res:lifeline"}) {
		t.Fatalf("SuspendedLifeline = %v", perms.SuspendedLifeline)
	}

	// RunBackground recovers goroutine panics and surfaces an error.
	if err := c.RunBackground(t.Context()); err == nil {
		t.Fatal("expected RunBackground to surface recovered panic error")
	}

	// NotifyDrain executes in registration order and skips non-DrainHook modules.
	c.Add(funcRunner{fn: func(context.Context) error { return nil }})
	trace = nil
	c.NotifyDrain()
	wantDrainOrder := []string{"a:drain", "b:drain"}
	if !slices.Equal(trace, wantDrainOrder) {
		t.Fatalf("NotifyDrain order = %v, want %v", trace, wantDrainOrder)
	}

	// Close executes in LIFO reverse order and joins errors.
	trace = nil
	closeErr := c.Close()
	if !errors.Is(closeErr, errCloseA) {
		t.Fatalf("Close err = %v, want errCloseA", closeErr)
	}
	wantCloseOrder := []string{"b:close", "a:close"}
	if !slices.Equal(trace, wantCloseOrder) {
		t.Fatalf("Close order = %v, want %v", trace, wantCloseOrder)
	}

	// Empty container and nil container are safe no-ops.
	app.NewContainer().NotifyDrain()
	var nilC *app.Container
	nilC.NotifyDrain()
	if err := nilC.RunBackground(t.Context()); err != nil {
		t.Fatalf("nil Container.RunBackground = %v", err)
	}
	if err := nilC.Close(); err != nil {
		t.Fatalf("nil Container.Close = %v", err)
	}
}

func (r funcRunner) RunBackground(ctx context.Context) error {
	return r.fn(ctx)
}

func TestRunBackgroundCancelsSiblingsOnUnexpectedErrorOrPanic(t *testing.T) {
	t.Parallel()

	t.Run("error_cancels_sibling_without_masking_as_canceled", func(t *testing.T) {
		t.Parallel()

		siblingStarted := make(chan struct{})
		siblingCanceled := make(chan struct{})
		boom := errors.New("sync loop died")

		c := app.NewContainer()
		c.Add(
			funcRunner{fn: func(ctx context.Context) error {
				close(siblingStarted)
				<-ctx.Done()
				close(siblingCanceled)
				return ctx.Err()
			}},
			funcRunner{fn: func(context.Context) error {
				<-siblingStarted
				return boom
			}},
		)

		err := c.RunBackground(t.Context())
		if !errors.Is(err, boom) {
			t.Fatalf("RunBackground err = %v, want %v", err, boom)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("RunBackground err must not be masked with context.Canceled: %v", err)
		}
		<-siblingCanceled
	})

	t.Run("panic_cancels_sibling_without_masking_as_canceled", func(t *testing.T) {
		t.Parallel()

		siblingStarted := make(chan struct{})
		siblingCanceled := make(chan struct{})

		c := app.NewContainer()
		c.Add(
			funcRunner{fn: func(ctx context.Context) error {
				close(siblingStarted)
				<-ctx.Done()
				close(siblingCanceled)
				return ctx.Err()
			}},
			funcRunner{fn: func(context.Context) error {
				<-siblingStarted
				panic("runner crashed")
			}},
		)

		err := c.RunBackground(t.Context())
		if err == nil {
			t.Fatal("expected recovered panic error")
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("RunBackground panic err must not be masked with context.Canceled: %v", err)
		}
		<-siblingCanceled
	})

	t.Run("clean_nil_exit_does_not_cancel_sibling", func(t *testing.T) {
		t.Parallel()

		oneShotDone := make(chan struct{})
		siblingExited := make(chan struct{})
		parentCtx, cancel := context.WithCancel(t.Context())
		defer cancel()

		c := app.NewContainer()
		c.Add(
			funcRunner{fn: func(context.Context) error {
				close(oneShotDone)
				return nil
			}},
			funcRunner{fn: func(ctx context.Context) error {
				<-ctx.Done()
				close(siblingExited)
				return nil
			}},
		)

		doneCh := make(chan error, 1)
		go func() {
			doneCh <- c.RunBackground(parentCtx)
		}()

		<-oneShotDone
		select {
		case <-siblingExited:
			t.Fatal("clean nil exit from one runner must not cancel sibling runner")
		default:
		}

		cancel()
		if err := <-doneCh; err != nil {
			t.Fatalf("RunBackground err = %v, want nil", err)
		}
		<-siblingExited
	})
}
