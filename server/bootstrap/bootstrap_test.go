package bootstrap_test

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/grpcreflect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	eventsingressv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/events/ingress/v1/eventsingressv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/authz/v1/iamauthzv1connect"
	iamv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/iam/v1/iamv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/notifications/v1/notificationsv1connect"
	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/bootstrap"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	notifpub "github.com/felinics/memoh/v2/server/domains/notifications/public"
	notifspi "github.com/felinics/memoh/v2/server/domains/notifications/spi"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/circuitbreaker"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/jobs/jobstest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
	"github.com/felinics/memoh/v2/server/kernel/telemetry/telemetrytest"
)

// reValidOperationID matches stable lowerCamelCase ("streamLLMRelay") or kebab-case ("webhook-provider") IDs.
var (
	reValidOperationID  = regexp.MustCompile(`^[a-z][a-zA-Z0-9]*(-[a-z0-9]+)*$`)
	ossBootstrapCluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{})
)

type credentialResolverFunc func(context.Context, iampub.CredentialRequest) (authctx.AuthContext, error)

type stubWorkerCloser struct {
	closed atomic.Int32
}

type overlayModule struct {
	registerPublic           func(*rpckit.ServiceRegistrar, *httpkit.Router)
	registerFlags            func(*flags.Registry) error
	registerCircuitBreakers  func(*circuitbreaker.Registry) error
	registerEventSubscribers func(*events.SubscriberRegistry)
	registerWorkers          func(*jobs.Registry)
}

func (m overlayModule) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if m.registerPublic != nil {
		m.registerPublic(reg, router)
	}
}

func (m overlayModule) RegisterFlags(reg *flags.Registry) error {
	if m.registerFlags != nil {
		return m.registerFlags(reg)
	}
	return nil
}

func (m overlayModule) RegisterCircuitBreakers(reg *circuitbreaker.Registry) error {
	if m.registerCircuitBreakers != nil {
		return m.registerCircuitBreakers(reg)
	}
	return nil
}

func (m overlayModule) RegisterEventSubscribers(reg *events.SubscriberRegistry) {
	if m.registerEventSubscribers != nil {
		m.registerEventSubscribers(reg)
	}
}

func (m overlayModule) RegisterWorkers(reg *jobs.Registry) {
	if m.registerWorkers != nil {
		m.registerWorkers(reg)
	}
}

func TestOfflineRouterRegistrarAndWorkerContracts(t *testing.T) {
	t.Parallel()

	// 1. Default OSS APIConfig keeps internal_rpc disabled (nil router/registrar/server).
	defaultCfg := bootstrap.DefaultAPIConfig()
	defaultAsm, err := bootstrap.BuildOfflineRoutersAndWorkers(defaultCfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers(default): %v", err)
	}
	t.Cleanup(func() { _ = defaultAsm.Close() })
	checkWorkspaceCustomerRPCPermissions(t, defaultAsm.PublicRegistrar)
	if defaultAsm.InternalRouter != nil || defaultAsm.InternalRegistrar != nil {
		t.Fatal("expected nil InternalRouter and InternalRegistrar when internal_rpc.enabled=false")
	}
	defaultServers := bootstrap.NewHTTPServers(defaultCfg, defaultAsm, nil)
	if defaultServers.Public == nil || defaultServers.InternalRPC != nil {
		t.Fatalf("unexpected default HTTPServers: public=%v internal=%v",
			defaultServers.Public != nil, defaultServers.InternalRPC != nil)
	}

	// 2. Opt-in internal_rpc APIConfig mounts public and internal planes cleanly.
	allPlanesCfg := bootstrap.DefaultAPIConfig()
	allPlanesCfg.InternalRPC.Enabled = true
	asm, err := bootstrap.BuildOfflineRoutersAndWorkers(allPlanesCfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers(allPlanes): %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	if valErr := asm.PublicRegistrar.ValidateAllAnnotated(); valErr != nil {
		t.Fatalf("PublicRegistrar.ValidateAllAnnotated() failed: %v", valErr)
	}
	if valErr := asm.InternalRegistrar.ValidateAllAnnotated(); valErr != nil {
		t.Fatalf("InternalRegistrar.ValidateAllAnnotated() failed: %v", valErr)
	}

	pubProcs := asm.PublicRegistrar.Procedures()
	if len(pubProcs) == 0 {
		t.Fatal("expected non-empty PublicRegistrar procedures")
	}
	validateRegistrarProcedures(t, "public", pubProcs)
	if asm.Workspace == nil {
		t.Fatal("Workspace module was not assembled")
	}
	checkWorkspaceCustomerRPCPermissions(t, asm.PublicRegistrar)
	if definition, ok := asm.FlagRegistry.LookupRelease("workspace.enabled"); !ok || definition.DefaultEnabled {
		t.Fatalf("workspace.enabled registration = (%+v, %v), want registered and disabled", definition, ok)
	}

	validateUniqueStrings(t, "public_connect_prefixes", asm.PublicRouter.ConnectPrefixes())
	if len(asm.PublicRouter.ConnectPrefixes()) == 0 {
		t.Fatal("expected mounted ConnectRPC service prefixes on PublicRouter")
	}

	seenOps := make(map[string]string)
	validateRouterRoutes(t, "public", asm.PublicRouter.Routes(), seenOps)

	// Verify /healthz and /readyz probes respond cleanly on public and internal routers offline.
	for name, rt := range map[string]*httpkit.Router{
		"public":   asm.PublicRouter,
		"internal": asm.InternalRouter,
	} {
		for _, probePath := range []string{"/healthz", "/readyz"} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, probePath, nil)
			rec := httptest.NewRecorder()
			rt.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s returned %d, want 200", name, probePath, rec.Code)
			}
		}
	}

	// Verify River queue and consumer registration on worker assembly (zero orphan queues; API assembly does not register workers).
	workerAsm, err := bootstrap.AssembleWorkers(bootstrap.InfraDeps{})
	if err != nil {
		t.Fatalf("AssembleWorkers: %v", err)
	}
	t.Cleanup(func() { _ = workerAsm.Close() })
	queues := workerAsm.Registry.Queues()
	if maxW, ok := queues[bootstrap.EventRelayQueue]; !ok || maxW != events.DefaultRelayQueueWorkers {
		t.Fatalf("expected queue %q=%d registered on WorkerAssembly, got %v", bootstrap.EventRelayQueue, events.DefaultRelayQueueWorkers, queues)
	}
	if maxW, ok := queues[bootstrap.DomainEventsQueue]; !ok || maxW != events.DefaultDeliverQueueWorkers {
		t.Fatalf("expected queue %q=%d registered on WorkerAssembly, got %v", bootstrap.DomainEventsQueue, events.DefaultDeliverQueueWorkers, queues)
	}
	for _, wantKind := range []string{
		(events.OutboxEventJobArgs{}).Kind(),
		(events.DeliverEventJobArgs{}).Kind(),
		(events.PeerDeliverJobArgs{}).Kind(),
	} {
		if !slices.Contains(workerAsm.Registry.Kinds(), wantKind) {
			t.Fatalf("expected worker kind %q registered on WorkerAssembly, got %v", wantKind, workerAsm.Registry.Kinds())
		}
	}
	if slices.Contains(workerAsm.Registry.Kinds(), "kernel.domain_event_fanout") {
		t.Fatalf("did not expect obsolete kernel.domain_event_fanout worker on WorkerAssembly, got %v", workerAsm.Registry.Kinds())
	}
	if workerAsm.EventSubscribers == nil {
		t.Fatal("expected non-nil EventSubscribers on WorkerAssembly")
	}
	if got := workerAsm.EventSubscribers.SubscribersFor(workspacepub.EventProcessResultAvailableV1); len(got) != 1 || got[0].Name != "agentsession.execution.result" {
		t.Fatalf("unexpected execution result subscribers: %v", got)
	}
	if _, ok := queues[sessionpub.WakeupQueueName]; ok || slices.Contains(workerAsm.Registry.Kinds(), sessionpub.WakeupJobKind) {
		t.Fatal("the shared event worker must not run session wakeups")
	}
	if asm.Notifications == nil || asm.Notifications.InAppWriter() == nil || asm.Notifications.PreferenceReader() == nil {
		t.Fatal("expected non-nil Notifications module, InAppWriter, and PreferenceReader on Assembly")
	}

	if slices.Contains(workerAsm.Registry.Kinds(), "workspace.execution.spawn") {
		t.Fatal("a separate worker assembly registered a spawn task")
	}

	// Verify custom event subscribers declared via Overlay.Modules register cleanly on WorkerAssembly.
	customWA, err := bootstrap.AssembleWorkersWithExtension(
		bootstrap.InfraDeps{},
		bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{overlayModule{
						registerEventSubscribers: func(reg *events.SubscriberRegistry) {
							reg.Register(events.Subscriber{
								Name:       "ext.webhook_notifier",
								EventTypes: []string{iampub.EventTenantCreatedV1},
								Handler:    events.EffectHandler(func(_ context.Context, _ events.StoredEvent) error { return nil }),
							})
						},
					}},
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("AssembleWorkersWithExtension(custom subscriber): %v", err)
	}
	t.Cleanup(func() { _ = customWA.Close() })
	if _, ok := customWA.EventSubscribers.Lookup("ext.webhook_notifier", iampub.EventTenantCreatedV1); !ok {
		t.Fatal("expected custom subscriber ext.webhook_notifier registered on WorkerAssembly")
	}

	if asm.IAM == nil || asm.Container == nil {
		t.Fatal("expected non-nil IAM and Container on OSS Assembly")
	}

	pubSrv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(
		defaultAsm.PublicRouter,
		defaultCfg.Edge,
		bootstrap.NewPublicAuthenticator(defaultCfg, nil),
		nil,
	))
	pubSrv.Start()

	siteClient := sitev1connect.NewSiteServiceClient(rpckit.NewClient(pubSrv.Client(), pubSrv.URL))
	metaResp, err := siteClient.GetSiteMeta(t.Context(), &sitev1.GetSiteMetaRequest{})
	if err != nil {
		t.Fatalf("SiteService.GetSiteMeta failed on OSS public router: %v", err)
	}
	caps := metaResp.GetCapabilities()
	if metaResp.GetEdition() != "oss" ||
		caps.GetOpenSignup() ||
		caps.GetWaitlistEnabled() ||
		!caps.GetAllowTenantInviteSignup() ||
		caps.GetTenancyMode() != sitev1.TenancyMode_TENANCY_MODE_SINGLE ||
		!slices.Equal(caps.GetAuthMethods(), []string{"password"}) ||
		!slices.Equal(caps.GetFeatures(), []string{"iam.invite_link", "notifications.in_app", "workspace"}) ||
		metaResp.GetDefaultLocale() != "en-US" ||
		!slices.Equal(metaResp.GetSupportedLocales(), []string{"en-US", "zh-CN", "zh-HK", "ja-JP"}) {
		t.Fatalf("unexpected OSS SiteMeta: %+v", metaResp)
	}
}

func checkWorkspaceCustomerRPCPermissions(t *testing.T, registrar *rpckit.ServiceRegistrar) {
	t.Helper()
	for procedure, allowMachine := range map[string]bool{
		workspacev1connect.WorkspaceServiceRenameWorkspaceProcedure:                   false,
		workspacev1connect.WorkspaceServiceDisableWorkspaceProcedure:                  false,
		workspacev1connect.WorkspaceServiceEnableWorkspaceProcedure:                   false,
		workspacev1connect.WorkspaceServiceDeleteWorkspaceProcedure:                   false,
		workspacev1connect.WorkspaceServiceGetWorkspaceProcedure:                      true,
		workspacev1connect.WorkspaceServiceListWorkspacesProcedure:                    true,
		workspacev1connect.WorkspaceServiceRegisterMachineProcedure:                   true,
		workspacev1connect.WorkspaceServiceListWorkspaceScriptsProcedure:              true,
		workspacev1connect.WorkspaceServiceUpsertWorkspaceScriptProcedure:             true,
		workspacev1connect.WorkspaceServiceDeleteWorkspaceScriptProcedure:             true,
		workspacev1connect.WorkspaceServiceRefreshWorkspaceExecutorsProcedure:         true,
		workspacev1connect.MachineCredentialServiceIssueWorkspaceCredentialProcedure:  false,
		workspacev1connect.MachineCredentialServiceGetWorkspaceCredentialProcedure:    false,
		workspacev1connect.MachineCredentialServiceRevokeWorkspaceCredentialProcedure: false,
		workspacev1connect.WorkspacePairingServiceInspectPairingProcedure:             false,
		workspacev1connect.WorkspacePairingServiceApprovePairingProcedure:             false,
		workspacev1connect.WorkspacePairingServiceDenyPairingProcedure:                false,
		workspacev1connect.WorkspacePairingServiceCreateConnectTokenProcedure:         true,
		workspacev1connect.WorkspacePairingServiceGetConnectStatusProcedure:           true,
		workspacev1connect.ExecutionServiceListExecutionsProcedure:                    true,
		workspacev1connect.ExecutionServiceGetExecutionProcedure:                      true,
		workspacev1connect.ProcessControlServiceSpawnProcessProcedure:                 true,
		workspacev1connect.ProcessControlServiceGetProcessProcedure:                   true,
		workspacev1connect.ProcessControlServiceKillProcessProcedure:                  true,
		workspacev1connect.ProcessControlServiceSendInputProcedure:                    true,
		workspacev1connect.ProcessControlServiceReadOutputProcedure:                   true,
	} {
		rule, ok := registrar.RuleForProcedure(procedure)
		if !ok || rule.Plane != commonv1.Plane_PLANE_CUSTOMER || rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED ||
			rule.Scope != commonv1.AuthScope_AUTH_SCOPE_TENANT || rule.Permission != workspacepub.PermUse || rule.AllowMachine != allowMachine {
			t.Errorf("%s: got public rule %+v (mounted=%t), want tenant permission %s, allow_machine=%t", procedure, rule, ok, workspacepub.PermUse, allowMachine)
		}
	}
	for _, procedure := range []string{
		workspacev1connect.WorkspacePairingServiceStartPairingProcedure,
		workspacev1connect.WorkspacePairingServicePollPairingProcedure,
		workspacev1connect.WorkspacePairingServiceCancelPairingProcedure,
		workspacev1connect.WorkspacePairingServiceRedeemConnectTokenProcedure,
	} {
		rule, ok := registrar.RuleForProcedure(procedure)
		if !ok || rule.Plane != commonv1.Plane_PLANE_CUSTOMER || rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC ||
			rule.Scope != commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED || rule.Permission != "" ||
			rule.AllowMachine || rule.SkipSessionRenewal {
			t.Errorf("%s: got public rule %+v (mounted=%t), want customer-plane AUTH_REQUIREMENT_PUBLIC with no scope, permission, allow_machine, or skip_session_renewal", procedure, rule, ok)
		}
	}
}

func validateRegistrarProcedures(
	t *testing.T,
	regName string,
	procs []rpckit.ProcedureMeta,
) {
	t.Helper()

	seenProc := make(map[string]bool, len(procs))
	for _, p := range procs {
		if !p.Annotated {
			t.Errorf("[%s] procedure %s is missing valid (memoh.common.v1.method_auth) annotation", regName, p.Procedure)
		}
		if seenProc[p.Procedure] {
			t.Errorf("[%s] duplicate procedure %q", regName, p.Procedure)
		}
		seenProc[p.Procedure] = true

		if p.Plane != commonv1.Plane_PLANE_CUSTOMER {
			t.Errorf("[%s] public registrar procedure %s must declare PLANE_CUSTOMER, got %v", regName, p.Procedure, p.Plane)
		}
		if p.Auth == commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED && p.Scope == commonv1.AuthScope_AUTH_SCOPE_TENANT && strings.TrimSpace(string(p.Permission)) == "" {
			t.Errorf("[%s] tenant-scoped procedure %s must declare an explicit permission", regName, p.Procedure)
		}
	}
}

func validateUniqueStrings(t *testing.T, label string, items []string) {
	t.Helper()
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if seen[item] {
			t.Errorf("[%s] duplicate entry %q", label, item)
		}
		seen[item] = true
	}
}

func validateRouterRoutes(
	t *testing.T,
	routerName string,
	routes []httpkit.RouteMeta,
	seenOps map[string]string,
) {
	t.Helper()

	seenMethodPath := make(map[string]string, len(routes))
	for _, rt := range routes {
		if rt.Method == "" || rt.Path == "" {
			t.Errorf("[%s] route has empty method or path: %+v", routerName, rt)
		}
		key := rt.Method + " " + rt.Path
		if prevOp, dup := seenMethodPath[key]; dup {
			t.Errorf("[%s] duplicate (Method, Path) %q between %q and %q", routerName, key, prevOp, rt.OperationID)
		}
		seenMethodPath[key] = rt.OperationID

		if !reValidOperationID.MatchString(rt.OperationID) {
			t.Errorf("[%s] invalid OperationID %q on %s", routerName, rt.OperationID, key)
		}
		if prevRoute, dup := seenOps[rt.OperationID]; dup {
			t.Errorf("[%s] duplicate OperationID %q across %s and %s", routerName, rt.OperationID, prevRoute, key)
		}
		seenOps[rt.OperationID] = routerName + ":" + key

		if strings.TrimSpace(string(rt.Permission)) == "" {
			t.Errorf("[%s] route %s (%s) has empty Permission", routerName, key, rt.OperationID)
		}
	}
}

func TestGlobalDomainErrorCodeUniqueness(t *testing.T) {
	t.Parallel()

	explicitCodes := []string{
		iampub.CodeInvalidInput,
		iampub.CodeEmailTaken,
		iampub.CodeTenantSlugTaken,
		iampub.CodeTenantNotFound,
		iampub.CodeUserNotFound,
		iampub.CodeMemberAlreadyExists,
		iampub.CodeTenantForbidden,
		iampub.CodeRegistrationDisabled,
		iampub.CodeEmailDeliveryUnavailable,
		iampub.CodeStoreFailed,
		notifpub.CodeInvalidInput,
		notifpub.CodeInboxItemNotFound,
		notifpub.CodeMandatoryCategory,
		notifpub.CodePreconditionFailed,
		notifpub.CodeStoreFailed,
	}
	seenExplicit := make(map[string]bool, len(explicitCodes))
	for _, code := range explicitCodes {
		if strings.TrimSpace(code) == "" {
			t.Fatal("domain error code must not be empty")
		}
		if seenExplicit[code] {
			t.Fatalf("duplicate domain error code %q", code)
		}
		seenExplicit[code] = true
	}

	domainsDir := filepath.Join("..", "domains")
	entries, err := os.ReadDir(domainsDir)
	if err != nil {
		t.Fatalf("read domains dir: %v", err)
	}

	seenAST := make(map[string]string)
	for _, entry := range entries {
		if !entry.IsDir() || entry.Name() == "_template" || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		publicDir := filepath.Join(domainsDir, entry.Name(), "public")
		pubFiles, globErr := filepath.Glob(filepath.Join(publicDir, "*.go"))
		if globErr != nil {
			t.Fatalf("glob %s: %v", publicDir, globErr)
		}
		for _, pubFile := range pubFiles {
			if strings.HasSuffix(pubFile, "_test.go") {
				continue
			}
			fset := token.NewFileSet()
			parsed, parseErr := parser.ParseFile(fset, pubFile, nil, 0)
			if parseErr != nil {
				t.Fatalf("parse %s: %v", pubFile, parseErr)
			}
			for _, decl := range parsed.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.CONST {
					continue
				}
				for _, spec := range gd.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, name := range vs.Names {
						if !strings.HasPrefix(name.Name, "Code") || i >= len(vs.Values) {
							continue
						}
						lit, ok := vs.Values[i].(*ast.BasicLit)
						if !ok || lit.Kind != token.STRING {
							continue
						}
						val, unqErr := strconv.Unquote(lit.Value)
						if unqErr != nil {
							t.Fatalf("unquote %s in %s: %v", name.Name, pubFile, unqErr)
						}
						if prevDomain, dup := seenAST[val]; dup {
							t.Errorf("duplicate error code %q declared in both %s and %s", val, prevDomain, entry.Name())
						}
						seenAST[val] = entry.Name()
					}
				}
			}
		}
	}
	if len(seenAST) < len(explicitCodes) {
		t.Fatalf("AST scan found %d error codes, expected at least %d", len(seenAST), len(explicitCodes))
	}
}

func TestAllDevConfigsLoadAndValidateCleanly(t *testing.T) {
	t.Parallel()

	configsDir := filepath.Join("..", "..", "deploy", "configs")
	entries, err := os.ReadDir(configsDir)
	if err != nil {
		t.Fatalf("read %s: %v", configsDir, err)
	}

	loaders := map[string]func(path string) error{
		"oss.yaml": func(p string) error {
			cfg, loadErr := config.Load(bootstrap.DefaultAllInOneConfig(), []string{p}, "")
			if loadErr != nil {
				return loadErr
			}
			if cfg.DB.DSN.IsEmpty() || cfg.Migrator.DSN.IsEmpty() {
				t.Fatal("expected non-empty db.dsn and migrator.dsn in oss.yaml")
			}
			if cfg.InternalRPC.Enabled {
				t.Fatal("expected internal_rpc disabled by default in oss.yaml")
			}
			if cfg.Redis.Enabled() {
				t.Fatalf("expected zero-Redis default in oss.yaml, got addrs=%v", cfg.Redis.Addrs)
			}
			if !cfg.Security.IsPrivateNetwork() {
				t.Fatalf("expected security.transport_mode=private_network in oss.yaml, got %q", cfg.Security.TransportMode)
			}
			if cfg.PublicHTTP.Addr != ":18080" || cfg.InternalRPC.HTTP.Addr != ":19090" {
				t.Fatalf("unexpected listener addrs in oss.yaml: %+v", cfg)
			}
			if !cfg.IAM.WebAuthn.Enabled() || cfg.IAM.WebAuthn.RPID != "localhost" || !slices.Contains(cfg.IAM.WebAuthn.RPOrigins, "http://localhost:3000") {
				t.Fatalf("expected localhost WebAuthn config in oss.yaml, got %+v", cfg.IAM.WebAuthn)
			}
			return nil
		},
		"oss.selfhost.example.yaml": func(p string) error {
			_, loadErr := config.Load(bootstrap.DefaultAllInOneConfig(), []string{p}, "")
			if loadErr == nil {
				t.Fatal("expected oss.selfhost.example.yaml without env secrets to fail Validate()")
			}
			if strings.Contains(loadErr.Error(), "config: decode:") {
				return loadErr
			}
			return nil
		},
	}

	seenYAML := make(map[string]bool)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		seenYAML[entry.Name()] = true
		loader, ok := loaders[entry.Name()]
		if !ok {
			t.Fatalf("untested YAML config file %q in %s: register a contract loader in TestAllDevConfigsLoadAndValidateCleanly", entry.Name(), configsDir)
		}
		fullPath := filepath.Join(configsDir, entry.Name())
		if loadErr := loader(fullPath); loadErr != nil {
			t.Fatalf("config %s failed to load or validate: %v", fullPath, loadErr)
		}
	}

	for wantFile := range loaders {
		if !seenYAML[wantFile] {
			t.Fatalf("expected %s to exist in %s", wantFile, configsDir)
		}
	}

	ossPath := filepath.Join(configsDir, "oss.yaml")
	if _, err := config.Load(bootstrap.DefaultAPIConfig(), []string{ossPath}, ""); err == nil {
		t.Fatal("expected APIConfig to reject migrator/worker keys in oss.yaml via ErrorUnused")
	}
	if _, err := config.Load(bootstrap.DefaultWorkerProcessConfig(), []string{ossPath}, ""); err == nil {
		t.Fatal("expected WorkerProcessConfig to reject API/migrator keys in oss.yaml via ErrorUnused")
	}
}

func TestSelfHostExampleConfigValidatesWithTwoEnvVars(t *testing.T) {
	t.Setenv("SELFHOST_TEST_SECURITY__SECRET_KEY", "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08")
	t.Setenv("SELFHOST_TEST_DB__DSN", "postgres://memoh:StrongSelfHostPass#2026@postgres:5432/memoh?sslmode=disable")

	examplePath := filepath.Join("..", "..", "deploy", "configs", "oss.selfhost.example.yaml")
	cfg, err := config.Load(bootstrap.DefaultAllInOneConfig(), []string{examplePath}, "SELFHOST_TEST_")
	if err != nil {
		t.Fatalf("load oss.selfhost.example.yaml with 2 env vars failed: %v", err)
	}
	if cfg.Env != "production" || !cfg.Security.IsPrivateNetwork() || cfg.InternalRPC.Enabled || cfg.Redis.Enabled() {
		t.Fatalf("unexpected selfhost example config: env=%q transport=%q internal=%v redis=%v",
			cfg.Env, cfg.Security.TransportMode, cfg.InternalRPC.Enabled, cfg.Redis.Enabled())
	}
	if !cfg.Migrator.DSN.IsEmpty() || cfg.EffectiveMigratorConfig().DSN.ExposeSecret() != cfg.DB.DSN.ExposeSecret() {
		t.Fatal("expected oss.selfhost.example.yaml to rely on single-DSN migrator fallback")
	}
}

func TestPublicAuthenticatorRejectsSyntheticDevTokensEvenInLocalEnv(t *testing.T) {
	t.Parallel()

	devCfg := bootstrap.DefaultAPIConfig()
	devCfg.Env = "local"
	pubAuth := bootstrap.NewPublicAuthenticator(devCfg, nil)

	const (
		actorUUID  = "01950000-0000-7000-8000-000000000001"
		tenantUUID = "01950000-0000-7000-8000-000000000010"
	)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	req.Header.Set("Authorization", "Bearer dev:"+actorUUID+":"+tenantUUID+":OWNER")
	if _, err := pubAuth.Authenticate(req); err == nil {
		t.Fatal("expected synthetic Bearer dev:... customer token to be rejected even in env=local")
	}

	staffReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	staffReq.Header.Set("Authorization", "Bearer dev-staff:"+actorUUID+":SUPERADMIN")
	if _, err := pubAuth.Authenticate(staffReq); err == nil {
		t.Fatal("expected synthetic Bearer dev-staff:... token to be rejected on public plane")
	}
}

func TestPublicAuthenticatorHonorsConfiguredTenantHeader(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "prod"
	cfg.Edge.TenantHeader = "X-Custom-Tenant-Id"

	pat, _, _, err := crypto.GenerateStructuredToken("mc_pat_live", 0)
	if err != nil {
		t.Fatal(err)
	}
	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()

	authn := bootstrap.NewPublicAuthenticator(cfg, credentialResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
		if !in.TenantSupplied || in.TenantID != tenantID {
			t.Errorf("expected custom tenant header %s to resolve tenant %s, got supplied=%v id=%s", cfg.Edge.TenantHeader, tenantID, in.TenantSupplied, in.TenantID)
		}
		return authctx.AuthContext{
			Plane:          authctx.PlaneMachine,
			ActorID:        actorID,
			TenantID:       tenantID,
			CredentialKind: authctx.CredentialPAT,
			Permissions:    []authctx.Permission{iampub.PermTenantRead},
		}, nil
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	req.Header.Set("Authorization", "Bearer "+pat)
	req.Header.Set("X-Custom-Tenant-Id", iampub.TenantIDFromUUID(tenantID).String())
	authRes, err := authn.Authenticate(req)
	if err != nil {
		t.Fatalf("Authenticate with custom TenantHeader failed: %v", err)
	}
	if authRes.Context.TenantID != tenantID {
		t.Fatalf("resolved TenantID = %s, want %s", authRes.Context.TenantID, tenantID)
	}
}

func (f credentialResolverFunc) ResolveCredential(ctx context.Context, in iampub.CredentialRequest) (authctx.AuthContext, iampub.SessionActivityRecorder, error) {
	ac, err := f(ctx, in)
	return ac, nil, err
}

func TestPublicAuthCredentialSourcesAndTenantBinding(t *testing.T) {
	t.Parallel()
	key, _, _, err := crypto.GenerateStructuredToken("mc_tk_live", 0)
	if err != nil {
		t.Fatal(err)
	}
	pat, _, _, err := crypto.GenerateStructuredToken("mc_pat_test", 0)
	if err != nil {
		t.Fatal(err)
	}
	invite, _, _, err := crypto.GenerateStructuredToken(iampub.TenantInvitationTokenPrefix, 0)
	if err != nil {
		t.Fatal(err)
	}
	tampered := "xc" + key[2:]
	const secure = "__Host-memoh_sid"
	const local = "memoh_sid"
	session := strings.Repeat("A", iampub.SessionTokenLength)
	localSession := strings.Repeat("b", iampub.SessionTokenLength)
	tenant := uuid.NewV4()
	mismatch := uuid.NewV4()
	actor := uuid.NewV4()

	for _, tc := range []struct {
		name, auth, cookie, header       string
		local, supplied, reject          bool
		kind                             authctx.CredentialKind
		token                            string
		requestedTenant, effectiveTenant uuid.UUID
	}{
		{name: "none"},
		{name: "secure cookie", cookie: secure + "=" + session, kind: authctx.CredentialSession, token: session},
		{name: "local cookie", cookie: local + "=" + localSession, local: true, kind: authctx.CredentialSession, token: localSession},
		{name: "prefer secure cookie locally", cookie: local + "=" + localSession + "; " + secure + "=" + session, local: true, kind: authctx.CredentialSession, token: session},
		{name: "ignore local cookie on HTTPS", cookie: local + "=" + localSession},
		{name: "opaque bearer", auth: "Bearer " + session, cookie: secure + "=" + session, reject: true},
		{name: "machine cookie", cookie: secure + "=" + key, reject: true},
		{name: "explicit empty bearer", auth: "Bearer", cookie: secure + "=" + session, reject: true},
		{name: "malformed bearer", auth: "Bearer " + tampered, cookie: secure + "=" + session, reject: true},
		{name: "invalid tenant key CRC skips resolver", auth: "Bearer " + corruptCredentialCRC(key), reject: true},
		{name: "invalid PAT CRC skips resolver", auth: "Bearer " + corruptCredentialCRC(pat), reject: true},
		{name: "unrecognized structured token", auth: "Bearer " + invite, reject: true},
		{name: "key bearer overrides cookie", auth: "bEaReR " + key, cookie: secure + "=" + session, kind: authctx.CredentialTenantAPIKey, token: key, effectiveTenant: tenant},
		{name: "key mismatched tenant", auth: "Bearer " + key, header: iampub.FormatTenantID(mismatch), supplied: true, requestedTenant: mismatch, kind: authctx.CredentialTenantAPIKey, token: key},
		{name: "key bare UUID tenant rejected", auth: "Bearer " + key, header: tenant.String(), supplied: true, reject: true},
		{name: "key wrong prefix tenant rejected", auth: "Bearer " + key, header: iampub.FormatUserID(tenant), supplied: true, reject: true},
		{name: "key malformed tenant rejected", auth: "Bearer " + key, header: "bad", supplied: true, reject: true},
		{name: "key explicit empty tenant rejected", auth: "Bearer " + key, header: " ", supplied: true, reject: true},
		{name: "PAT matching tenant", auth: "Bearer " + pat, header: iampub.FormatTenantID(tenant), supplied: true, requestedTenant: tenant, effectiveTenant: tenant, kind: authctx.CredentialPAT, token: pat},
		{name: "PAT bare UUID tenant rejected", auth: "Bearer " + pat, header: tenant.String(), supplied: true, reject: true},
		{name: "PAT no implicit tenant", auth: "Bearer " + pat, kind: authctx.CredentialPAT, token: pat},
		{name: "tenant ID returned by RPC", auth: "Bearer " + pat, header: iampub.TenantIDFromUUID(tenant).String(), supplied: true, requestedTenant: tenant, effectiveTenant: tenant, kind: authctx.CredentialPAT, token: pat},
		{name: "session explicit tenant", cookie: secure + "=" + session, header: iampub.FormatTenantID(tenant), supplied: true, requestedTenant: tenant, effectiveTenant: tenant, kind: authctx.CredentialSession, token: session},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls int
			cfg := bootstrap.DefaultAPIConfig()
			cfg.Env = "prod"
			authn := bootstrap.NewPublicAuthenticator(cfg, credentialResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
				calls++
				if in.Kind != tc.kind || in.Token != tc.token || in.TenantSupplied != tc.supplied || in.TenantID != tc.requestedTenant {
					t.Error("resolver received incorrect credential source, kind, or requested tenant")
				}
				plane := authctx.PlaneMachine
				if in.Kind == authctx.CredentialSession {
					plane = authctx.PlaneCustomer
				}
				return authctx.AuthContext{Plane: plane, ActorID: actor, TenantID: tenant, CredentialKind: in.Kind, Permissions: []authctx.Permission{iampub.PermTenantRead}}, nil
			}))
			ctx := httpkit.WithRequestMeta(t.Context(), httpkit.RequestMeta{LocalPlainHTTP: tc.local})
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil)
			if tc.cookie != "" {
				req.Header.Set("Cookie", tc.cookie)
			}
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			if tc.supplied {
				req.Header.Set("X-Memoh-Tenant-Id", tc.header)
			}
			authRes, err := authn.Authenticate(req)
			if tc.reject {
				if err == nil || calls != 0 {
					t.Fatalf("precheck error = %v, resolver calls = %d", err, calls)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			ac := authRes.Context
			if tc.kind == "" {
				if ac.Plane != authctx.PlaneAnonymous || calls != 0 {
					t.Fatal("no credential should resolve anonymously without I/O")
				}
				return
			}
			if calls != 1 || ac.CredentialKind != tc.kind || ac.TenantID != tc.effectiveTenant || (ac.TenantID == uuid.Nil() && len(ac.Permissions) != 0) {
				t.Fatalf("unexpected resolved context: %+v, calls=%d", ac, calls)
			}
		})
	}
}

func corruptCredentialCRC(token string) string {
	last := "0"
	if token[len(token)-1] == '0' {
		last = "1"
	}
	return token[:len(token)-1] + last
}

func TestPublicAuthProtectedConnectPrecheck(t *testing.T) {
	t.Parallel()
	cfg := bootstrap.DefaultAPIConfig()
	cfg.InternalRPC.Enabled = true
	asm, err := bootstrap.BuildOfflineRoutersAndWorkers(cfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers: %v", err)
	}
	var calls atomic.Int32
	authn := bootstrap.NewPublicAuthenticator(cfg, credentialResolverFunc(func(context.Context, iampub.CredentialRequest) (authctx.AuthContext, error) {
		calls.Add(1)
		return authctx.AuthContext{}, nil
	}))
	srv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(asm.PublicRouter, cfg.Edge, authn, nil))
	srv.Start()
	client := iamv1connect.NewTenantServiceClient(rpckit.NewClient(srv.Client(), srv.URL))
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set("Authorization", "Bearer mc_tk_live_bad_checksum")
	if _, err := client.GetCurrentTenant(ctx, &iamv1.GetCurrentTenantRequest{}); connect.CodeOf(err) != connect.CodeUnauthenticated || calls.Load() != 0 {
		t.Fatalf("invalid key: calls=%d err=%v", calls.Load(), err)
	}
}

func TestOverlayModulesExternalFlagsRegistryAndPublicEdgeProxy(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "local"
	cfg.Edge.TrustedProxyCIDRs = []string{"127.0.0.1/32"}
	cfg.Edge.AllowLocalPlainHTTP = true

	extFlagReg := flags.NewRegistry()
	extFlagStore := flags.NewStoreWithRegistry(extFlagReg, nil, nil, nil)

	var hookOrder []string
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{
		FlagStore:    extFlagStore,
		FlagRegistry: extFlagReg,
	}, bootstrap.Extension{
		Notifications: notifspi.Extension{
			ExtraCategories: []notifspi.CategorySpec{
				{
					Category:        "TEST_BASE",
					OptOutPolicy:    notifpub.OptOutConfigurable,
					DefaultChannels: map[notifpub.Channel]bool{notifpub.ChannelInApp: true},
				},
			},
		},
		BuildOverlay: func(rt bootstrap.CoreRuntime) bootstrap.Overlay {
			if rt.FlagRegistry != extFlagReg || rt.FlagStore != extFlagStore {
				t.Error("expected CoreRuntime to expose caller-provided FlagRegistry and FlagStore")
			}
			return bootstrap.Overlay{
				Modules: []any{
					overlayModule{
						registerFlags: func(*flags.Registry) error {
							hookOrder = append(hookOrder, "overlay.flags")
							return nil
						},
						registerEventSubscribers: func(*events.SubscriberRegistry) {
							hookOrder = append(hookOrder, "overlay.events")
						},
						registerWorkers: func(*jobs.Registry) {
							hookOrder = append(hookOrder, "overlay.workers")
						},
						registerPublic: func(_ *rpckit.ServiceRegistrar, router *httpkit.Router) {
							hookOrder = append(hookOrder, "overlay.public")
							router.RegisterRawHTTP(httpkit.RawRouteSpec{
								Method:      http.MethodGet,
								Path:        "/v1/echo-ip",
								OperationID: "testEchoPublicClientIP",
							}, authctx.Public, func(w http.ResponseWriter, r *http.Request) {
								meta := httpkit.RequestMetaFromContext(r.Context())
								w.Header().Set("X-Observed-Client-Ip", meta.ClientIP)
								w.Header().Set("X-Observed-Local-Http", strconv.FormatBool(meta.LocalPlainHTTP))
								w.WriteHeader(http.StatusOK)
							})
						},
					},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}

	if _, ok := extFlagReg.LookupKillSwitch(iampub.FlagTenantCreationPaused); !ok {
		t.Fatal("expected external FlagRegistry to receive FlagTenantCreationPaused")
	}
	if _, ok := extFlagReg.LookupKillSwitch("iam.registration.mode"); ok {
		t.Fatal("iam.registration.mode must not be registered in global FlagRegistry")
	}
	if got := asm.IAM.ResolveAdmissionPolicy(t.Context()); got.OpenSignup || got.WaitlistEnabled || !got.AllowTenantInviteSignup {
		t.Fatalf("asm.IAM.ResolveAdmissionPolicy() = %+v, want {OpenSignup:false WaitlistEnabled:false AllowTenantInviteSignup:true}", got)
	}

	for _, want := range []string{"overlay.flags", "overlay.public"} {
		if !slices.Contains(hookOrder, want) {
			t.Errorf("expected overlay module hook %q to run on API assembly, got %v", want, hookOrder)
		}
	}
	for _, forbidden := range []string{"overlay.events", "overlay.workers"} {
		if slices.Contains(hookOrder, forbidden) {
			t.Errorf("API assembly must not invoke worker-only hook %q, got %v", forbidden, hookOrder)
		}
	}

	var workerHooks []string
	wa, err := bootstrap.AssembleWorkersWithExtension(bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				Modules: []any{
					overlayModule{
						registerEventSubscribers: func(*events.SubscriberRegistry) {
							workerHooks = append(workerHooks, "overlay.events")
						},
						registerWorkers: func(*jobs.Registry) {
							workerHooks = append(workerHooks, "overlay.workers")
						},
					},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWorkersWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = wa.Close() })
	for _, want := range []string{"overlay.events", "overlay.workers"} {
		if !slices.Contains(workerHooks, want) {
			t.Errorf("expected overlay module hook %q to run on WorkerAssembly, got %v", want, workerHooks)
		}
	}

	servers := bootstrap.NewHTTPServers(cfg, asm, nil)
	pubSrv := httptest.NewTestServer(t, servers.Public.Handler)
	pubSrv.Start()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, pubSrv.URL+"/v1/echo-ip", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-For", "198.51.100.42")
	resp, err := pubSrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if gotIP := resp.Header.Get("X-Observed-Client-Ip"); gotIP != "198.51.100.42" {
		t.Fatalf("publicEdge did not honor TrustedProxyCIDRs: got client IP %q, want 198.51.100.42", gotIP)
	}
	if gotLocal := resp.Header.Get("X-Observed-Local-Http"); gotLocal != "false" {
		t.Fatalf("forwarded external client through loopback proxy must not set LocalPlainHTTP=true, got %q", gotLocal)
	}
}

func TestPublicAuthExplicitInvalidBearerDoesNotInvokePublicRPC(t *testing.T) {
	t.Parallel()

	var streamHandlerCalls atomic.Int32
	const streamPrefix = "/testpublic.v1.StreamService/"
	const streamProc = streamPrefix + "WatchPublicFeed"

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "prod"
	cfg.InternalRPC.SharedSecret = config.NewSecret("prod-internal-rpc-secret-32-chars-minimum")
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				Modules: []any{overlayModule{
					registerPublic: func(reg *rpckit.ServiceRegistrar, rt *httpkit.Router) {
						sd := rpckittest.BuildServiceDescriptor(t, rpckittest.ServiceSpec{
							Package: "testpublic.v1",
							Name:    "StreamService",
							Auth:    &commonv1.ServiceAuthRule{Plane: commonv1.Plane_PLANE_CUSTOMER},
							Methods: []rpckittest.MethodSpec{
								{
									Name:            "WatchPublicFeed",
									Auth:            &commonv1.MethodAuthRule{Auth: commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC},
									ServerStreaming: true,
								},
							},
						})
						reg.MountRouter(rt, sd, func(srv *connect.Server) {
							srv.Register(connect.Method{
								Spec: connect.Spec{
									StreamType: connect.StreamTypeServer,
									Procedure:  streamProc,
								},
								Handler: func(_ context.Context, _ connect.Spec, stream connect.ServerStream) error {
									var req wrapperspb.StringValue
									if err := stream.Receive(&req); err != nil {
										return err
									}
									streamHandlerCalls.Add(1)
									return stream.Send(wrapperspb.String("feed:" + req.GetValue()))
								},
							})
						})
					},
				}},
			}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	servers := bootstrap.NewHTTPServers(cfg, asm, nil)
	srv := httptest.NewTestServer(t, servers.Public.Handler)
	srv.Start()

	cli := rpckit.NewClient(srv.Client(), srv.URL)

	client := sitev1connect.NewSiteServiceClient(cli)
	badCtx, badInfo := connect.NewClientContext(t.Context())
	badInfo.RequestHeader().Set("Authorization", "Bearer mc_tk_live_bogus")
	if _, callErr := client.GetSiteMeta(badCtx, &sitev1.GetSiteMetaRequest{}); connect.CodeOf(callErr) != connect.CodeUnauthenticated {
		t.Fatalf("invalid bearer reached an anonymous unary RPC: %v", callErr)
	}
	staleCtx, staleInfo := connect.NewClientContext(t.Context())
	staleInfo.RequestHeader().Set("Cookie", "__Host-memoh_sid=stale")
	if _, callErr := client.GetSiteMeta(staleCtx, &sitev1.GetSiteMetaRequest{}); callErr != nil {
		t.Fatalf("stale browser cookie blocked anonymous unary RPC: %v", callErr)
	}

	streamSpec := connect.Spec{StreamType: connect.StreamTypeServer, Procedure: streamProc}
	badStreamCtx, badStreamInfo := connect.NewClientContext(t.Context())
	badStreamInfo.RequestHeader().Set("Authorization", "Bearer mc_tk_live_bogus")
	badStream, err := cli.CallServerStream(badStreamCtx, streamSpec, wrapperspb.String("hello"))
	if err == nil {
		var msg wrapperspb.StringValue
		err = badStream.Receive(&msg)
		_ = badStream.Close()
	}
	if connect.CodeOf(err) != connect.CodeUnauthenticated || streamHandlerCalls.Load() != 0 {
		t.Fatalf("invalid bearer reached a public streaming RPC: calls=%d err=%v", streamHandlerCalls.Load(), err)
	}

	cookieStreamCtx, cookieStreamInfo := connect.NewClientContext(t.Context())
	cookieStreamInfo.RequestHeader().Set("Cookie", "__Host-memoh_sid=stale")
	okStream, err := cli.CallServerStream(cookieStreamCtx, streamSpec, wrapperspb.String("hello"))
	if err != nil {
		t.Fatalf("stale cookie blocked public streaming RPC open: %v", err)
	}
	defer func() { _ = okStream.Close() }()
	var got wrapperspb.StringValue
	if recvErr := okStream.Receive(&got); recvErr != nil || got.GetValue() != "feed:hello" {
		t.Fatalf("unexpected public stream message: msg=%v err=%v", got.GetValue(), recvErr)
	}
	var eofMsg wrapperspb.StringValue
	if eofErr := okStream.Receive(&eofMsg); !errors.Is(eofErr, io.EOF) {
		t.Fatalf("expected clean stream EOF, got err=%v", eofErr)
	}
}

func TestOfflineHTTPServersWithMissingAssembly(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.InternalRPC.Enabled = true
	servers := bootstrap.NewHTTPServers(cfg, nil, nil)
	for _, srv := range []*http.Server{servers.Public, servers.InternalRPC} {
		for _, path := range []string{"/healthz", "/readyz"} {
			recorder := httptest.NewRecorder()
			srv.Handler.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
			if recorder.Code != http.StatusOK {
				t.Errorf("%s%s without assembly: status = %d", srv.Addr, path, recorder.Code)
			}
		}
	}
}

func TestNonDevConfigValidationFailClosed(t *testing.T) {
	t.Parallel()

	prodBase := func() bootstrap.APIConfig {
		cfg := bootstrap.DefaultAPIConfig()
		cfg.Env = "production"
		cfg.InternalRPC.Enabled = true
		cfg.DB.DSN = config.NewSecret("postgres://role_app_tenant:prod-tenant-secret@db.memoh.example:5432/memoh?sslmode=require")
		cfg.Redis.Addrs = []string{"redis.memoh.example:6379"}
		cfg.Redis.TLSEnabled = true
		cfg.InternalRPC.SharedSecret = config.NewSecret("prod-internal-rpc-secret-minimum-length")
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		cfg.IAM.Admission = iam.AdmissionConfig{OpenSignup: true, AllowTenantInviteSignup: true}
		cfg.IAM.PublicBaseURL = "https://api.memoh.example"
		cfg.IAM.FrontendBaseURL = "https://app.memoh.example"
		cfg.IAM.WebAuthn.RPID = "app.memoh.example"
		cfg.IAM.WebAuthn.RPDisplayName = "Memoh"
		cfg.IAM.WebAuthn.RPOrigins = []string{"https://app.memoh.example"}
		cfg.IAM.OTPPepper = config.NewSecret("prod-otp-pepper-minimum-16-chars")
		cfg.IAM.TOTPEncryptionKey = config.NewSecret("prod-totp-encryption-key-32-chars")
		cfg.Security.PaginationCursor.EncryptionKey = config.NewSecret("prod-pagination-cursor-key-32-chars")
		return cfg
	}

	if err := prodBase().ValidateWithOptions(bootstrap.ValidateOptions{EmailOTPEnabled: true}); err != nil {
		t.Fatalf("expected valid prod APIConfig to pass, got: %v", err)
	}

	for name, mutate := range map[string]func(*bootstrap.APIConfig){
		"empty_env":        func(c *bootstrap.APIConfig) { c.Env = "" },
		"invalid_env_caps": func(c *bootstrap.APIConfig) { c.Env = "PRODUCTION" },
		"dev_otp_pepper":   func(c *bootstrap.APIConfig) { c.IAM.OTPPepper = config.NewSecret("dev-otp-pepper-minimum-16-chars") },
		"empty_otp_pepper": func(c *bootstrap.APIConfig) { c.IAM.OTPPepper = config.Secret{} },
		"dev_totp_key": func(c *bootstrap.APIConfig) {
			c.IAM.TOTPEncryptionKey = config.NewSecret("dev-totp-encryption-key-32-chars")
		},
		"empty_totp_key": func(c *bootstrap.APIConfig) { c.IAM.TOTPEncryptionKey = config.Secret{} },
		"dev_pagination_cursor_key": func(c *bootstrap.APIConfig) {
			c.Security.PaginationCursor.EncryptionKey = config.NewSecret("dev-pagination-cursor-key-32-chars")
		},
		"empty_pagination_cursor_key": func(c *bootstrap.APIConfig) { c.Security.PaginationCursor.EncryptionKey = config.Secret{} },
		"localhost_rpid":              func(c *bootstrap.APIConfig) { c.IAM.WebAuthn.RPID = "localhost" },
		"localhost_rp_origin":         func(c *bootstrap.APIConfig) { c.IAM.WebAuthn.RPOrigins = []string{"https://localhost:3000"} },
		"http_rp_origin":              func(c *bootstrap.APIConfig) { c.IAM.WebAuthn.RPOrigins = []string{"http://app.memoh.example"} },
		"localhost_frontend_url":      func(c *bootstrap.APIConfig) { c.IAM.FrontendBaseURL = "http://localhost:3000" },
		"http_public_base_url":        func(c *bootstrap.APIConfig) { c.IAM.PublicBaseURL = "http://api.memoh.example" },
		"http_frontend_url":           func(c *bootstrap.APIConfig) { c.IAM.FrontendBaseURL = "http://app.memoh.example" },
		"edge_allow_local_http":       func(c *bootstrap.APIConfig) { c.Edge.AllowLocalPlainHTTP = true },
		"redis_tls_disabled":          func(c *bootstrap.APIConfig) { c.Redis.TLSEnabled = false },
		"redis_loopback_addr":         func(c *bootstrap.APIConfig) { c.Redis.Addrs = []string{"127.0.0.1:6379"} },
		"db_dsn_sslmode_disable": func(c *bootstrap.APIConfig) {
			c.DB.DSN = config.NewSecret("postgres://role_app_tenant:prod-secret@db.memoh.example:5432/memoh?sslmode=disable")
		},
		"db_dsn_sslmode_prefer": func(c *bootstrap.APIConfig) {
			c.DB.DSN = config.NewSecret("postgres://role_app_tenant:prod-secret@db.memoh.example:5432/memoh?sslmode=prefer")
		},
		"db_dsn_sslmode_omitted": func(c *bootstrap.APIConfig) {
			c.DB.DSN = config.NewSecret("postgres://role_app_tenant:prod-secret@db.memoh.example:5432/memoh")
		},
		"db_dsn_dev_password": func(c *bootstrap.APIConfig) {
			c.DB.DSN = config.NewSecret("postgres://role_app_tenant:app_tenant_dev@db.memoh.example:5432/memoh?sslmode=require")
		},
		"db_dsn_kv_sslmode_disable": func(c *bootstrap.APIConfig) {
			c.DB.DSN = config.NewSecret("host=db.memoh.example user=role_app_tenant password=prod-secret dbname=memoh sslmode=disable")
		},
		"db_dsn_kv_dev_password": func(c *bootstrap.APIConfig) {
			c.DB.DSN = config.NewSecret("host=db.memoh.example user=role_app_tenant password=app_tenant_dev dbname=memoh sslmode=require")
		},
		"bad_notif_app_name":  func(c *bootstrap.APIConfig) { c.Notifications.AppName = "Bad\r\nName" },
		"bad_notif_page_size": func(c *bootstrap.APIConfig) { c.Notifications.DefaultPageSize = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg := prodBase()
			mutate(&cfg)
			if err := cfg.ValidateWithOptions(bootstrap.ValidateOptions{EmailOTPEnabled: true}); err == nil {
				t.Fatalf("expected prod validation error for %s", name)
			}
		})
	}

	w := bootstrap.DefaultWorkerProcessConfig()
	w.Env = "prod"
	if err := w.Validate(); err == nil {
		t.Fatal("expected prod WorkerProcessConfig with dev defaults to fail validation")
	}
	w.DB.DSN = config.NewSecret("postgres://role_worker:worker_dev@db.memoh.example:5432/memoh?sslmode=require")
	w.Redis = prodBase().Redis
	w.IAM = prodBase().IAM
	w.Notifications = prodBase().Notifications
	if err := w.Validate(); err == nil {
		t.Fatal("expected prod WorkerProcessConfig with worker_dev password to fail validation")
	}
	w.DB.DSN = config.NewSecret("postgres://role_worker:prod-worker-secret@db.memoh.example:5432/memoh?sslmode=require")
	if err := w.Validate(); err != nil {
		t.Fatalf("expected valid prod WorkerProcessConfig to pass, got: %v", err)
	}

	allCfg := bootstrap.DefaultAllInOneConfig()
	base := prodBase()
	allCfg.Env = base.Env
	allCfg.Security = base.Security
	allCfg.InternalRPC = base.InternalRPC
	allCfg.DB = base.DB
	allCfg.WorkerDB.DSN = config.NewSecret("postgres://role_worker:worker_dev@db.memoh.example:5432/memoh?sslmode=require")
	allCfg.Redis = base.Redis
	allCfg.IAM = base.IAM
	allCfg.Notifications = base.Notifications
	allCfg.Migrator.DSN = config.NewSecret("postgres://role_migrator:prod-migrator-secret@db.memoh.example:5432/memoh?sslmode=require")
	if err := allCfg.Validate(); err == nil {
		t.Fatal("expected prod AllInOneConfig with worker_dev password to fail validation")
	}
	allCfg.WorkerDB.DSN = config.NewSecret("postgres://role_worker:prod-worker-secret@db.memoh.example:5432/memoh?sslmode=require")
	allCfg.Migrator.DSN = config.NewSecret("postgres://role_migrator:migrator_dev@db.memoh.example:5432/memoh?sslmode=require")
	if err := allCfg.Validate(); err == nil {
		t.Fatal("expected prod AllInOneConfig with migrator_dev password to fail validation")
	}
	allCfg.Migrator.DSN = config.NewSecret("postgres://role_migrator:prod-migrator-secret@db.memoh.example:5432/memoh?sslmode=disable")
	if err := allCfg.Validate(); err == nil {
		t.Fatal("expected prod AllInOneConfig with migrator sslmode=disable to fail validation")
	}
	allCfg.Migrator.DSN = config.NewSecret("postgres://role_migrator:prod-migrator-secret@db.memoh.example:5432/memoh?sslmode=require")
	if err := allCfg.Validate(); err != nil {
		t.Fatalf("expected valid prod AllInOneConfig to pass, got: %v", err)
	}
}

func TestDuplicateAndMalformedTenantHeaderReturns400(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "local"
	authn := bootstrap.NewPublicAuthenticator(cfg, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	req.Header.Add("X-Memoh-Tenant-Id", iampub.NewTenantID().String())
	req.Header.Add("X-Memoh-Tenant-Id", iampub.NewTenantID().String())
	_, err := authn.Authenticate(req)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, "auth.invalid_tenant_header")
	apperrtest.RequireViolation(t, err, "x_memoh_tenant_id", apperr.ViolationDuplicate)

	emptyReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	emptyReq.Header.Set("X-Memoh-Tenant-Id", "   ")
	_, err = authn.Authenticate(emptyReq)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, "auth.invalid_tenant_header")
	apperrtest.RequireViolation(t, err, "x_memoh_tenant_id", apperr.ViolationRequired)

	for _, bad := range []string{
		"not-a-tenant-id",
		uuid.NewV4().String(),
		iampub.NewUserID().String(),
		"tnt_00000000000000000000000000",
	} {
		badReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
		badReq.Header.Set("X-Memoh-Tenant-Id", bad)
		_, err = authn.Authenticate(badReq)
		_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, "auth.invalid_tenant_header")
		apperrtest.RequireViolation(t, err, "x_memoh_tenant_id", apperr.ViolationInvalidFormat)
	}
}

func TestBootstrapInternalSiteAndNotificationRoutes(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.InternalRPC.Enabled = true
	asm, err := bootstrap.BuildOfflineRoutersAndWorkers(cfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers: %v", err)
	}

	rule, ok := asm.PublicRegistrar.RuleForProcedure(sitev1connect.SiteServiceGetSiteMetaProcedure)
	if !ok || rule.Plane != commonv1.Plane_PLANE_CUSTOMER || rule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC || rule.Permission != "" {
		t.Errorf("public rule GetSiteMeta = (%+v, ok=%v), want PLANE_CUSTOMER AUTH_REQUIREMENT_PUBLIC", rule, ok)
	}

	intRule, ok := asm.InternalRegistrar.RuleForProcedure(iamauthzv1connect.AuthzServiceResolveAccessProcedure)
	if !ok || intRule.Plane != commonv1.Plane_PLANE_INTERNAL || intRule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED {
		t.Errorf("internal rule ResolveAccess = (%+v, ok=%v), want PLANE_INTERNAL AUTH_REQUIREMENT_REQUIRED", intRule, ok)
	}

	ingressRule, ok := asm.InternalRegistrar.RuleForProcedure(eventsingressv1connect.EventIngressServiceDeliverProcedure)
	if !ok || ingressRule.Plane != commonv1.Plane_PLANE_INTERNAL || ingressRule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED {
		t.Errorf("internal rule EventIngressService.Deliver = (%+v, ok=%v), want PLANE_INTERNAL AUTH_REQUIREMENT_REQUIRED", ingressRule, ok)
	}

	notifRule, ok := asm.PublicRegistrar.RuleForProcedure(notificationsv1connect.NotificationServiceGetPreferencesProcedure)
	if !ok || notifRule.Plane != commonv1.Plane_PLANE_CUSTOMER || notifRule.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED {
		t.Errorf("public rule GetPreferences = (%+v, ok=%v), want PLANE_CUSTOMER AUTH_REQUIREMENT_REQUIRED", notifRule, ok)
	}
}

func TestNewHTTPServersReflectionAndPprofConfigDriven(t *testing.T) {
	t.Parallel()

	offCfg := bootstrap.DefaultAPIConfig()
	offCfg.Env = "local"
	offCfg.InternalRPC.Enabled = true
	offAsm, err := bootstrap.BuildOfflineRoutersAndWorkers(offCfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers(off): %v", err)
	}
	t.Cleanup(func() { _ = offAsm.Close() })
	offServers := bootstrap.NewHTTPServers(offCfg, offAsm, nil)
	if offServers.Pprof != nil {
		t.Fatal("expected Pprof server to be nil when Diagnostics.PprofEnabled=false")
	}
	for name, rt := range map[string]*httpkit.Router{
		"public":   offAsm.PublicRouter,
		"internal": offAsm.InternalRouter,
	} {
		srv := httptest.NewTestServer(t, rt)
		srv.EnableHTTP2 = true
		req, reqErr := http.NewRequestWithContext(
			t.Context(),
			http.MethodPost,
			"https://example.com/"+grpcreflect.ReflectV1ServiceName+"/ServerReflectionInfo",
			nil,
		)
		if reqErr != nil {
			t.Fatalf("%s reflection request: %v", name, reqErr)
		}
		req.Header.Set(httpkit.HeaderContentType, "application/grpc")
		resp, doErr := srv.Client().Do(req)
		if doErr != nil {
			t.Fatalf("%s reflection POST: %v", name, doErr)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s reflection disabled status = %d, want 404", name, resp.StatusCode)
		}
	}

	onCfg := bootstrap.DefaultAPIConfig()
	onCfg.Env = "local"
	onCfg.InternalRPC.Enabled = true
	onCfg.PublicHTTP.GRPCReflectionEnabled = true
	onCfg.InternalRPC.HTTP.GRPCReflectionEnabled = true
	onCfg.Diagnostics.PprofEnabled = true
	onCfg.Diagnostics.PprofAddr = "127.0.0.1:6060"
	onAsm, err := bootstrap.BuildOfflineRoutersAndWorkers(onCfg)
	if err != nil {
		t.Fatalf("BuildOfflineRoutersAndWorkers(on): %v", err)
	}
	t.Cleanup(func() { _ = onAsm.Close() })

	onServers := bootstrap.NewHTTPServers(onCfg, onAsm, nil)
	if onServers.Pprof == nil {
		t.Fatal("expected Pprof server to be constructed when Diagnostics.PprofEnabled=true")
	}
	pprofSrv := httptest.NewTestServer(t, onServers.Pprof.Handler)
	pprofSrv.Start()
	pprofReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, pprofSrv.URL+"/debug/pprof/", nil)
	if err != nil {
		t.Fatalf("pprof request: %v", err)
	}
	pprofResp, err := pprofSrv.Client().Do(pprofReq)
	if err != nil {
		t.Fatalf("pprof GET: %v", err)
	}
	_ = pprofResp.Body.Close()
	if pprofResp.StatusCode != http.StatusOK {
		t.Fatalf("pprof GET status = %d, want 200", pprofResp.StatusCode)
	}

	checks := []struct {
		name        string
		router      *httpkit.Router
		wantService protoreflect.FullName
	}{
		{name: "public", router: onAsm.PublicRouter, wantService: "memoh.site.v1.SiteService"},
		{name: "internal_authz", router: onAsm.InternalRouter, wantService: "memoh.iam.authz.v1.AuthzService"},
		{name: "internal_events_ingress", router: onAsm.InternalRouter, wantService: "memoh.events.ingress.v1.EventIngressService"},
	}
	for _, tc := range checks {
		srv := httptest.NewTestServer(t, tc.router)
		srv.EnableHTTP2 = true
		client := grpcreflect.NewClient(rpckit.NewClient(srv.Client(), "https://example.com", connecthttp.WithGRPC()))
		stream := client.NewStream(t.Context())
		names, listErr := stream.ListServices()
		if listErr != nil {
			t.Fatalf("%s reflection ListServices failed: %v", tc.name, listErr)
		}
		if closeErr := stream.Close(); closeErr != nil {
			t.Fatalf("%s reflection stream.Close failed: %v", tc.name, closeErr)
		}
		if !slices.Contains(names, tc.wantService) {
			t.Fatalf("%s reflection ListServices = %v, want to contain %s", tc.name, names, tc.wantService)
		}
	}
}

func (s *stubWorkerCloser) Close() error {
	s.closed.Add(1)
	return nil
}

func TestAssembleWorkersReturnsClosableAssemblyAndReusesSharedBreakerRegistry(t *testing.T) {
	t.Parallel()

	var nilWA *bootstrap.WorkerAssembly
	if err := nilWA.Close(); err != nil {
		t.Fatalf("nil WorkerAssembly.Close failed: %v", err)
	}

	prov := telemetrytest.NewProviders(t)
	sharedDef := circuitbreaker.Definition{
		Key:           "dep.shared.upstream",
		DefaultPolicy: circuitbreaker.DefaultPolicy(),
	}
	workerOnlyDef := circuitbreaker.Definition{
		Key:           "dep.worker.only",
		DefaultPolicy: circuitbreaker.DefaultPolicy(),
	}

	asm, err := bootstrap.AssembleWithExtension(
		bootstrap.DefaultAPIConfig(),
		bootstrap.InfraDeps{MeterProvider: prov.MeterProvider},
		bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{overlayModule{
						registerCircuitBreakers: func(reg *circuitbreaker.Registry) error {
							return reg.Register(sharedDef)
						},
					}},
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}

	closer := &stubWorkerCloser{}
	wa, err := bootstrap.AssembleWorkersWithExtension(
		bootstrap.InfraDeps{
			MeterProvider:   prov.MeterProvider,
			BreakerRegistry: asm.BreakerRegistry,
		},
		bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{
						closer,
						overlayModule{
							registerCircuitBreakers: func(reg *circuitbreaker.Registry) error {
								return reg.Register(sharedDef, workerOnlyDef)
							},
						},
					},
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("AssembleWorkersWithExtension with shared BreakerRegistry: %v", err)
	}
	if wa == nil || wa.Registry == nil {
		t.Fatal("expected non-nil WorkerAssembly and Registry")
	}
	if wa.Registry.Queues()[bootstrap.DomainEventsQueue] <= 0 {
		t.Fatalf("expected queue %q registered on WorkerAssembly.Registry, got %v", bootstrap.DomainEventsQueue, wa.Registry.Queues())
	}
	if _, ok := asm.BreakerRegistry.Lookup(workerOnlyDef.Key); !ok {
		t.Fatalf("expected worker-only breaker %q merged into shared BreakerRegistry", workerOnlyDef.Key)
	}
	if !prov.HasMetric(t, circuitbreaker.MetricState) {
		t.Fatalf("expected %s gauge active while API assembly owns shared BreakerRegistry", circuitbreaker.MetricState)
	}

	// Closing the API assembly while WorkerAssembly is still open must unregister the sole circuit_breaker.state
	// callback (proving WorkerAssembly reused asm.BreakerRegistry without creating a second gauge callback)
	// and must leave zero legacy DB-polled IAM state gauges.
	if err := asm.Close(); err != nil {
		t.Fatalf("asm.Close: %v", err)
	}
	for _, gaugeName := range []string{
		circuitbreaker.MetricState,
		"iam.tenants.count",
	} {
		if prov.HasMetric(t, gaugeName) {
			t.Fatalf("unexpected state gauge %s remaining after closing API assembly", gaugeName)
		}
	}

	if err := wa.Close(); err != nil {
		t.Fatalf("wa.Close: %v", err)
	}
	if got := closer.closed.Load(); got != 1 {
		t.Fatalf("extension module Close calls = %d, want 1", got)
	}
}

func TestBuildOverlayCanInspectNotificationsChannelsAndGlobalReader(t *testing.T) {
	t.Parallel()

	const customChannel notifpub.Channel = "push"
	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "local"
	cfg.Edge.AllowLocalPlainHTTP = true

	globalReader := &db.Pool{}
	var channelVisibleInOverlay bool
	var observedGlobalReader db.GlobalReader
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{GlobalReader: globalReader}, bootstrap.Extension{
		Notifications: notifspi.Extension{
			ExtraChannels: []notifspi.PreferenceChannel{{
				Channel:        customChannel,
				DefaultEnabled: true,
			}},
		},
		BuildOverlay: func(rt bootstrap.CoreRuntime) bootstrap.Overlay {
			if rt.Notifications == nil {
				t.Error("expected CoreRuntime.Notifications to be non-nil")
				return bootstrap.Overlay{}
			}
			observedGlobalReader = rt.GlobalReader
			_, channelVisibleInOverlay = rt.Notifications.ChannelRegistry().Lookup(customChannel)
			return bootstrap.Overlay{}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	if !channelVisibleInOverlay {
		t.Fatalf("expected custom channel %q visible on CoreRuntime.Notifications during BuildOverlay", customChannel)
	}
	if observedGlobalReader != globalReader {
		t.Fatalf("CoreRuntime.GlobalReader = %v, want %p", observedGlobalReader, globalReader)
	}
	if _, ok := asm.Notifications.ChannelRegistry().Lookup(customChannel); !ok {
		t.Fatalf("expected custom channel %q registered on assembly Notifications module", customChannel)
	}
}

func TestNewHTTPServersPropagatesAssemblyTelemetryProviders(t *testing.T) {
	t.Parallel()

	prov := telemetrytest.NewProviders(t)
	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "test"
	cfg.Edge.AllowLocalPlainHTTP = true

	asm, err := bootstrap.Assemble(cfg, bootstrap.InfraDeps{
		MeterProvider:  prov.MeterProvider,
		TracerProvider: prov.TracerProvider,
	})
	if err != nil {
		t.Fatalf("Assemble failed: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	servers := bootstrap.NewHTTPServers(cfg, asm, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/memoh.site.v1.SiteService/GetSiteMeta", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	servers.Public.Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GetSiteMeta status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if len(prov.Spans()) == 0 {
		t.Fatal("expected NewHTTPServers Public EdgeMiddleware to emit server span to Assembly TracerProvider")
	}
	if !prov.HasMetric(t, "http.server.request.duration") {
		t.Fatal("expected NewHTTPServers Public EdgeMiddleware to emit http.server.request.duration to Assembly MeterProvider")
	}
}

func TestPublicAuthenticatorSingleTenantImplicitAndForeignTenantGuard(t *testing.T) {
	t.Parallel()

	defaultTenant := uuid.NewV7()
	foreignTenant := uuid.NewV7()
	actorID := uuid.NewV7()
	validSession := strings.Repeat("S", iampub.SessionTokenLength)

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "production"
	cfg.IAM.Tenancy.Mode = iampub.TenancyModeSingle

	initialized := true
	var observedReq iampub.CredentialRequest
	resolver := credentialResolverFunc(func(_ context.Context, in iampub.CredentialRequest) (authctx.AuthContext, error) {
		observedReq = in
		if in.Token != validSession {
			return authctx.AuthContext{}, apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid session")
		}
		ac := authctx.AuthContext{
			Plane:          authctx.PlaneCustomer,
			ActorID:        actorID,
			CredentialKind: authctx.CredentialSession,
			Permissions:    []authctx.Permission{authctx.SelfRead},
		}
		if in.TenantSupplied && in.TenantID == defaultTenant {
			ac.TenantID = defaultTenant
			ac.Permissions = append(ac.Permissions, iampub.PermTenantRead)
		}
		return ac, nil
	})
	authn := bootstrap.NewPublicAuthenticator(cfg, resolver, bootstrap.WithDefaultTenantResolver(func(context.Context) (uuid.UUID, bool, error) {
		return defaultTenant, initialized, nil
	}))

	reqOmitted := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	reqOmitted.Header.Set("Cookie", "__Host-memoh_sid="+validSession)
	resOmitted, err := authn.Authenticate(reqOmitted)
	if err != nil {
		t.Fatalf("Authenticate(omitted tenant header) failed: %v", err)
	}
	ac := resOmitted.Context
	if !observedReq.TenantSupplied || observedReq.TenantID != defaultTenant || ac.TenantID != defaultTenant {
		t.Fatalf("expected implicit defaultTenant=%s, observed=%+v ac=%+v", defaultTenant, observedReq, ac)
	}

	reqMatching := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	reqMatching.Header.Set("Cookie", "__Host-memoh_sid="+validSession)
	reqMatching.Header.Set(httpkit.DefaultTenantHeader, iampub.TenantIDFromUUID(defaultTenant).String())
	resMatch, err := authn.Authenticate(reqMatching)
	if err != nil || resMatch.Context.TenantID != defaultTenant {
		t.Fatalf("Authenticate(matching tenant header) = (%+v, %v), want TenantID=%s", resMatch.Context, err, defaultTenant)
	}

	reqForeign := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	reqForeign.Header.Set("Cookie", "__Host-memoh_sid="+validSession)
	reqForeign.Header.Set(httpkit.DefaultTenantHeader, iampub.TenantIDFromUUID(foreignTenant).String())
	_, err = authn.Authenticate(reqForeign)
	ae, ok := errors.AsType[*apperr.Error](err)
	if !ok || ae.Kind != apperr.KindPermissionDenied {
		t.Fatalf("expected PermissionDenied for foreign tenant header in single_tenant, got %v", err)
	}

	reqStaleForeign := httptest.NewRequestWithContext(t.Context(), http.MethodPost, iamv1connect.TenantServiceGetCurrentTenantProcedure, nil)
	reqStaleForeign.Header.Set("Cookie", "__Host-memoh_sid="+strings.Repeat("Z", iampub.SessionTokenLength))
	reqStaleForeign.Header.Set(httpkit.DefaultTenantHeader, iampub.TenantIDFromUUID(foreignTenant).String())
	_, err = authn.Authenticate(reqStaleForeign)
	aeStale, ok := errors.AsType[*apperr.Error](err)
	if !ok || aeStale.Kind != apperr.KindUnauthenticated {
		t.Fatalf("expected Unauthenticated for invalid cookie + foreign tenant header, got %v", err)
	}

	initialized = false
	resPreInit, err := authn.Authenticate(reqOmitted)
	if err != nil || resPreInit.Context.TenantID != uuid.Nil() {
		t.Fatalf("pre-init omitted header = (%+v, %v), want nil TenantID", resPreInit.Context, err)
	}
	_, err = authn.Authenticate(reqMatching)
	aePreInit, ok := errors.AsType[*apperr.Error](err)
	if !ok || aePreInit.Kind != apperr.KindPermissionDenied {
		t.Fatalf("expected PermissionDenied for explicit tenant header before single-tenant init, got %v", err)
	}
}

func TestAssembleFailsFastWhenZeroPrimaryAuthMethodsEnabled(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.IAM.LocalPassword.Enabled = false
	cfg.IAM.WebAuthn = iam.WebAuthnConfig{
		RPID:          "localhost",
		RPDisplayName: "Memoh",
		RPOrigins:     []string{"http://localhost:3000"},
	}
	if _, err := bootstrap.Assemble(cfg, bootstrap.InfraDeps{}); err == nil {
		t.Fatal("expected Assemble to fail fast when zero primary auth methods are enabled")
	}
}

func TestAssembleValidatesBidirectionalResilienceLinks(t *testing.T) {
	t.Parallel()

	t.Run("kill_switch_links_missing_breaker", func(t *testing.T) {
		t.Parallel()
		_, err := bootstrap.AssembleWithExtension(bootstrap.DefaultAPIConfig(), bootstrap.InfraDeps{}, bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{overlayModule{
						registerFlags: func(reg *flags.Registry) error {
							return reg.RegisterKillSwitches(flags.KillSwitchDefinition{
								Key:              "dep.alpha.disabled",
								LinkedBreakerKey: "dep.alpha.missing",
							})
						},
					}},
				}
			},
		})
		if err == nil || !strings.Contains(err.Error(), "unregistered circuit breaker") {
			t.Fatalf("expected unregistered circuit breaker error, got %v", err)
		}
	})

	t.Run("breaker_links_missing_kill_switch", func(t *testing.T) {
		t.Parallel()
		_, err := bootstrap.AssembleWithExtension(bootstrap.DefaultAPIConfig(), bootstrap.InfraDeps{}, bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{overlayModule{
						registerCircuitBreakers: func(reg *circuitbreaker.Registry) error {
							return reg.Register(circuitbreaker.Definition{
								Key:                 "dep.beta.breaker",
								DefaultPolicy:       circuitbreaker.DefaultPolicy(),
								LinkedKillSwitchKey: "dep.beta.missing",
							})
						},
					}},
				}
			},
		})
		if err == nil || !strings.Contains(err.Error(), "unregistered kill switch") {
			t.Fatalf("expected unregistered kill switch error, got %v", err)
		}
	})

	t.Run("asymmetric_link_fails_fast", func(t *testing.T) {
		t.Parallel()
		_, err := bootstrap.AssembleWithExtension(bootstrap.DefaultAPIConfig(), bootstrap.InfraDeps{}, bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{overlayModule{
						registerFlags: func(reg *flags.Registry) error {
							return reg.RegisterKillSwitches(flags.KillSwitchDefinition{
								Key:              "dep.gamma.disabled",
								LinkedBreakerKey: "dep.gamma.breaker",
							})
						},
						registerCircuitBreakers: func(reg *circuitbreaker.Registry) error {
							return reg.Register(circuitbreaker.Definition{
								Key:           "dep.gamma.breaker",
								DefaultPolicy: circuitbreaker.DefaultPolicy(),
							})
						},
					}},
				}
			},
		})
		if err == nil || !strings.Contains(err.Error(), "but breaker links") {
			t.Fatalf("expected asymmetric link error, got %v", err)
		}
	})

	t.Run("symmetric_link_succeeds", func(t *testing.T) {
		t.Parallel()
		asm, err := bootstrap.AssembleWithExtension(bootstrap.DefaultAPIConfig(), bootstrap.InfraDeps{}, bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{overlayModule{
						registerFlags: func(reg *flags.Registry) error {
							return reg.RegisterKillSwitches(flags.KillSwitchDefinition{
								Key:              "dep.delta.disabled",
								LinkedBreakerKey: "dep.delta.breaker",
							})
						},
						registerCircuitBreakers: func(reg *circuitbreaker.Registry) error {
							return reg.Register(circuitbreaker.Definition{
								Key:                 "dep.delta.breaker",
								DefaultPolicy:       circuitbreaker.DefaultPolicy(),
								LinkedKillSwitchKey: "dep.delta.disabled",
							})
						},
					}},
				}
			},
		})
		if err != nil {
			t.Fatalf("expected symmetric link assembly to succeed, got %v", err)
		}
		t.Cleanup(func() { _ = asm.Close() })
	})
}

func TestAssembleWorkersMergesSharedFlagRegistryAndConfigLocks(t *testing.T) {
	t.Parallel()

	sharedKS := flags.KillSwitchDefinition{
		Key:              "dep.shared.disabled",
		LinkedBreakerKey: "dep.shared.breaker",
	}
	sharedCB := circuitbreaker.Definition{
		Key:                 "dep.shared.breaker",
		DefaultPolicy:       circuitbreaker.DefaultPolicy(),
		LinkedKillSwitchKey: "dep.shared.disabled",
	}
	workerOnlyKS := flags.KillSwitchDefinition{
		Key:              "dep.worker_only.disabled",
		LinkedBreakerKey: "dep.worker_only.breaker",
	}
	workerOnlyCB := circuitbreaker.Definition{
		Key:                 "dep.worker_only.breaker",
		DefaultPolicy:       circuitbreaker.DefaultPolicy(),
		LinkedKillSwitchKey: "dep.worker_only.disabled",
	}
	workerOnlyRel := flags.ReleaseDefinition{
		Key:                 "dep.worker_only.beta",
		Scope:               flags.ScopeTenant,
		DefaultExpiresAfter: 24 * time.Hour,
	}

	asm, err := bootstrap.AssembleWithExtension(
		bootstrap.DefaultAPIConfig(),
		bootstrap.InfraDeps{},
		bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{overlayModule{
						registerFlags: func(reg *flags.Registry) error {
							return reg.RegisterKillSwitches(sharedKS)
						},
						registerCircuitBreakers: func(reg *circuitbreaker.Registry) error {
							return reg.Register(sharedCB)
						},
					}},
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	wa, err := bootstrap.AssembleWorkersWithExtension(
		bootstrap.InfraDeps{
			FlagStore:       asm.FlagStore,
			BreakerRegistry: asm.BreakerRegistry,
		},
		bootstrap.Extension{
			BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
				return bootstrap.Overlay{
					Modules: []any{overlayModule{
						registerFlags: func(reg *flags.Registry) error {
							if regErr := reg.RegisterKillSwitches(sharedKS, workerOnlyKS); regErr != nil {
								return regErr
							}
							if lockErr := reg.SetKillSwitchForcedByConfig(workerOnlyKS.Key, true); lockErr != nil {
								return lockErr
							}
							return reg.RegisterReleases(workerOnlyRel)
						},
						registerCircuitBreakers: func(reg *circuitbreaker.Registry) error {
							return reg.Register(sharedCB, workerOnlyCB)
						},
					}},
				}
			},
		},
	)
	if err != nil {
		t.Fatalf("AssembleWorkersWithExtension with shared FlagStore: %v", err)
	}
	t.Cleanup(func() { _ = wa.Close() })

	if _, ok := asm.FlagRegistry.LookupKillSwitch(workerOnlyKS.Key); !ok {
		t.Fatalf("expected worker-only kill switch %q merged into shared FlagRegistry", workerOnlyKS.Key)
	}
	if !asm.FlagRegistry.IsKillSwitchForcedByConfig(workerOnlyKS.Key) {
		t.Fatalf("expected static config lock on %q merged into shared FlagRegistry", workerOnlyKS.Key)
	}
	if !asm.FlagStore.IsKillSwitchActive(t.Context(), workerOnlyKS.Key, uuid.Nil()) {
		t.Fatalf("expected shared FlagStore to evaluate merged config-locked kill switch %q as active", workerOnlyKS.Key)
	}
	if _, ok := asm.FlagRegistry.LookupRelease(workerOnlyRel.Key); !ok {
		t.Fatalf("expected worker-only release flag %q merged into shared FlagRegistry", workerOnlyRel.Key)
	}
	if _, ok := asm.BreakerRegistry.Lookup(workerOnlyCB.Key); !ok {
		t.Fatalf("expected worker-only circuit breaker %q merged into shared BreakerRegistry", workerOnlyCB.Key)
	}
}

func TestInternalEventIngressMountFailClosedAndEnqueuesLocalOnly(t *testing.T) {
	t.Parallel()

	const sharedSecret = "test-internal-event-ingress-secret-32chars"
	fakeEnq := jobstest.NewFakeEnqueuer(jobs.NewRegistry())

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "local"
	cfg.InternalRPC.Enabled = true
	cfg.InternalRPC.SharedSecret = config.NewSecret(sharedSecret)
	cfg.Events.IngressPeers = []events.IngressPeerPolicy{
		{
			Name:                "runtime-peer",
			AllowedSources:      []string{"runtime-control"},
			AllowedTypePrefixes: []string{"runtime."},
		},
	}

	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{
		Enqueuer: fakeEnq,
	}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				Modules: []any{overlayModule{
					registerEventSubscribers: func(reg *events.SubscriberRegistry) {
						reg.Register(events.Subscriber{
							Name:       "ext.runtime.zeta",
							EventTypes: []string{"runtime.started.v1"},
							Handler:    events.EffectHandler(func(context.Context, events.StoredEvent) error { return nil }),
						})
						reg.Register(events.Subscriber{
							Name:       "ext.runtime.alpha",
							EventTypes: []string{"runtime.started.v1"},
							Handler:    events.EffectHandler(func(context.Context, events.StoredEvent) error { return nil }),
						})
					},
				}},
			}
		},
	})
	if err != nil {
		t.Fatalf("Assemble(internal ingress): %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	srv := httptest.NewTestServer(t, asm.InternalRouter)
	srv.Start()
	cli := eventsingressv1connect.NewEventIngressServiceClient(
		rpckit.NewClient(srv.Client(), srv.URL),
	)

	intCtx, cancelInt := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelInt()

	// Unlisted peer fails closed with PermissionDenied without enqueueing.
	badCtx, badInfo := connect.NewClientContext(intCtx)
	badInfo.RequestHeader().Set("X-Memoh-Internal-Token", sharedSecret)
	badInfo.RequestHeader().Set(events.HeaderEventPeer, "rogue-peer")
	if _, err := cli.Deliver(badCtx, &eventsingressv1.DeliverRequest{
		SpecVersion: "1.0",
		EventId:     uuid.NewV7().String(),
		Source:      "runtime-control",
		EventType:   "runtime.started.v1",
		Scope:       eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL,
		OccurredAt:  timestamppb.Now(),
		PayloadJson: []byte(`{}`),
	}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("unlisted peer error = %v, want PermissionDenied", err)
	}
	if len(fakeEnq.Items) != 0 {
		t.Fatalf("unlisted peer enqueued %d jobs, want 0", len(fakeEnq.Items))
	}

	// Authorized peer enqueues exactly 1 LocalOnly OutboxEventJobArgs into the outbox.
	okCtx, okInfo := connect.NewClientContext(intCtx)
	okInfo.RequestHeader().Set("X-Memoh-Internal-Token", sharedSecret)
	okInfo.RequestHeader().Set(events.HeaderEventPeer, "runtime-peer")
	evID := uuid.NewV7().String()
	if _, err := cli.Deliver(okCtx, &eventsingressv1.DeliverRequest{
		SpecVersion:     "1.0",
		EventId:         evID,
		Source:          "runtime-control",
		EventType:       "runtime.started.v1",
		Scope:           eventsingressv1.EventScope_EVENT_SCOPE_GLOBAL,
		OccurredAt:      timestamppb.Now(),
		DataContentType: "application/json",
		PayloadJson:     []byte(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("authorized peer Deliver failed: %v", err)
	}

	if len(fakeEnq.Items) != 1 {
		t.Fatalf("enqueued job count = %d, want 1", len(fakeEnq.Items))
	}
	args, ok := fakeEnq.Items[0].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("enqueued args type = %T, want OutboxEventJobArgs", fakeEnq.Items[0].Args)
	}
	if !args.LocalOnly || args.EventID.String() != evID || args.Scope != events.ScopeGlobal {
		t.Fatalf("unexpected enqueued OutboxEventJobArgs: %+v", args)
	}
	if !slices.Equal(args.ExpectedConsumers, []string{"ext.runtime.alpha", "ext.runtime.zeta"}) {
		t.Fatalf("ingress ExpectedConsumers = %v, want sorted [ext.runtime.alpha ext.runtime.zeta]", args.ExpectedConsumers)
	}
}

func TestAPIPublisherTopologyIncludesExtensionSubscribersAndConfigPeers(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "local"
	cfg.Events.Peers = []events.OutboundPeerConfig{
		{
			Name:              "cfg-peer",
			Client:            rpckit.ClientConfig{BaseURL: "http://127.0.0.1:19090"},
			EventTypePrefixes: []string{"iam.tenant."},
		},
	}

	fakeEnq := &jobstest.FakeEnqueuer{}
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{
		Enqueuer: fakeEnq,
	}, bootstrap.Extension{
		BuildOverlay: func(bootstrap.CoreRuntime) bootstrap.Overlay {
			return bootstrap.Overlay{
				Modules: []any{
					overlayModule{
						registerEventSubscribers: func(reg *events.SubscriberRegistry) {
							reg.Register(events.Subscriber{
								Name:       "ext.base.tenant_sub",
								EventTypes: []string{"iam.tenant.created.v1"},
								Handler:    events.EffectHandler(func(context.Context, events.StoredEvent) error { return nil }),
							})
						},
					},
					overlayModule{
						registerEventSubscribers: func(reg *events.SubscriberRegistry) {
							reg.Register(events.Subscriber{
								Name:       "ext.overlay.tenant_sub",
								EventTypes: []string{"iam.tenant.created.v1"},
								Handler:    events.EffectHandler(func(context.Context, events.StoredEvent) error { return nil }),
							})
						},
					},
				},
			}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	tenantID := uuid.NewV7()
	if pubErr := dbtest.NewFakeTransactor().WithinTenantTx(t.Context(), tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		return asm.Publisher.PublishTx(txCtx, tx, events.Envelope{
			Source:   "memoh.iam",
			Type:     "iam.tenant.created.v1",
			Scope:    events.ScopeTenant,
			TenantID: tenantID,
			Data:     map[string]string{"tenant_id": tenantID.String()},
		})
	}); pubErr != nil {
		t.Fatalf("PublishTx(cfg.Events): %v", pubErr)
	}
	if len(fakeEnq.Items) != 1 {
		t.Fatalf("enqueued count = %d, want 1", len(fakeEnq.Items))
	}
	args, ok := fakeEnq.Items[0].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("enqueued args type = %T, want OutboxEventJobArgs", fakeEnq.Items[0].Args)
	}
	if !slices.Contains(args.ExpectedConsumers, "ext.base.tenant_sub") || !slices.Contains(args.ExpectedConsumers, "ext.overlay.tenant_sub") {
		t.Fatalf("ExpectedConsumers = %v, want ext.base.tenant_sub and ext.overlay.tenant_sub included", args.ExpectedConsumers)
	}
	if !slices.Equal(args.ExpectedPeers, []string{"cfg-peer"}) {
		t.Fatalf("ExpectedPeers = %v, want [cfg-peer]", args.ExpectedPeers)
	}

	// Explicit deps.Events overrides APIConfig.Events when provided.
	overrideEnq := &jobstest.FakeEnqueuer{}
	overrideEvents := events.Config{
		Peers: []events.OutboundPeerConfig{
			{
				Name:              "deps-peer",
				Client:            rpckit.ClientConfig{BaseURL: "http://127.0.0.1:19091"},
				EventTypePrefixes: []string{"iam.tenant."},
			},
		},
	}
	asmOverride, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{
		Enqueuer: overrideEnq,
		Events:   &overrideEvents,
	}, bootstrap.Extension{})
	if err != nil {
		t.Fatalf("AssembleWithExtension(override): %v", err)
	}
	t.Cleanup(func() { _ = asmOverride.Close() })

	if pubErr := dbtest.NewFakeTransactor().WithinTenantTx(t.Context(), tenantID, nil, func(txCtx context.Context, tx db.Tx) error {
		return asmOverride.Publisher.PublishTx(txCtx, tx, events.Envelope{
			Source:   "memoh.iam",
			Type:     "iam.tenant.created.v1",
			Scope:    events.ScopeTenant,
			TenantID: tenantID,
			Data:     map[string]string{"tenant_id": tenantID.String()},
		})
	}); pubErr != nil {
		t.Fatalf("PublishTx(deps.Events): %v", pubErr)
	}
	overrideArgs, ok := overrideEnq.Items[0].Args.(events.OutboxEventJobArgs)
	if !ok {
		t.Fatalf("override args type = %T, want OutboxEventJobArgs", overrideEnq.Items[0].Args)
	}
	if !slices.Equal(overrideArgs.ExpectedPeers, []string{"deps-peer"}) {
		t.Fatalf("override ExpectedPeers = %v, want [deps-peer]", overrideArgs.ExpectedPeers)
	}
}

func TestBuildOverlayLiveIAMPortExposesListTenantsBySlugsGlobal(t *testing.T) {
	t.Parallel()

	cfg := bootstrap.DefaultAPIConfig()
	cfg.Env = "local"
	cfg.Edge.AllowLocalPlainHTTP = true

	var (
		capturedPort iampub.TenantReader
		earlyErr     error
	)
	asm, err := bootstrap.AssembleWithExtension(cfg, bootstrap.InfraDeps{}, bootstrap.Extension{
		BuildOverlay: func(rt bootstrap.CoreRuntime) bootstrap.Overlay {
			capturedPort = rt.IAM
			_, earlyErr = capturedPort.ListTenantsBySlugsGlobal(t.Context(), []string{"acme"})
			return bootstrap.Overlay{}
		},
	})
	if err != nil {
		t.Fatalf("AssembleWithExtension: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	if earlyErr == nil || !strings.Contains(earlyErr.Error(), "before bootstrap completed") {
		t.Fatalf("ListTenantsBySlugsGlobal during BuildOverlay err = %v, want before-bootstrap error", earlyErr)
	}
	// After bootstrap completes, liveIAMPort delegates directly to iam.Module.ListTenantsBySlugsGlobal.
	emptyHits, emptyErr := capturedPort.ListTenantsBySlugsGlobal(t.Context(), []string{"  ", ""})
	if emptyErr != nil || len(emptyHits) != 0 {
		t.Fatalf("ListTenantsBySlugsGlobal(blank slugs) = (%+v, %v), want (nil, nil)", emptyHits, emptyErr)
	}
	if _, err := capturedPort.ListTenantsBySlugsGlobal(t.Context(), []string{"acme"}); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("ListTenantsBySlugsGlobal after bootstrap without SystemReader err = %v, want not-configured error from iam.Module", err)
	}
}

func TestMain(m *testing.M) {
	os.Exit(dbtest.RunMain(m, ossBootstrapCluster, ossBootstrapEventsCluster))
}

func TestOSSAssembleHardensExtraResetGUCsAndEnforcesNonSuperuserInNonDevMultiTenantPostgres18(t *testing.T) {
	t.Parallel()
	dbtest.RequirePostgres(t)

	testDB := ossBootstrapCluster.NewDatabase(t)
	ctx := t.Context()

	suCfg := db.DefaultPoolConfig()
	suCfg.DSN = config.NewSecret(testDB.Superuser)
	suCfg.MinConns = 0
	suCfg.MaxConns = 2
	suCfg.DisablePoolStats = true
	suPool, err := db.Open(ctx, suCfg)
	if err != nil {
		t.Fatalf("db.Open(superuser): %v", err)
	}
	t.Cleanup(suPool.Close)

	appPool := testDB.OpenRolePool(t, dbtest.RoleAppTenant, 2)

	newProdMultiCfg := func() bootstrap.APIConfig {
		cfg := bootstrap.DefaultAPIConfig()
		cfg.Env = "production"
		cfg.Security.SecretKey = config.NewSecret("oss-bootstrap-rls-guard-test-key-32b!")
		cfg.Security.TransportMode = bootstrap.TransportModePrivateNetwork
		cfg.IAM.Tenancy.Mode = iampub.TenancyModeMulti
		return cfg
	}

	// 1. Non-dev multi_tenant rejects a SUPERUSER/BYPASSRLS pool fail-closed at startup.
	if asm, asmErr := bootstrap.Assemble(newProdMultiCfg(), bootstrap.InfraDeps{Pool: suPool}); !errors.Is(asmErr, db.ErrRLSBypassRole) {
		if asm != nil {
			_ = asm.Close()
		}
		t.Fatalf("Assemble(production, multi_tenant, superuser) err = %v, want ErrRLSBypassRole", asmErr)
	}

	// 2. Non-dev multi_tenant succeeds with role_app_tenant and wires all 3 OSS ExtraResetGUCs onto the pool.
	asm, err := bootstrap.Assemble(newProdMultiCfg(), bootstrap.InfraDeps{Pool: appPool})
	if err != nil {
		t.Fatalf("Assemble(production, multi_tenant, role_app_tenant) failed: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })
	wantGUCs := bootstrap.DefaultExtraResetGUCs()
	if got := appPool.ExtraResetGUCs(); !slices.Equal(got, wantGUCs) {
		t.Fatalf("appPool.ExtraResetGUCs() = %v, want %v", got, wantGUCs)
	}

	// 3. Dev multi_tenant and production single_tenant do not reject the superuser pool.
	devCfg := newProdMultiCfg()
	devCfg.Env = "dev"
	devAsm, err := bootstrap.Assemble(devCfg, bootstrap.InfraDeps{Pool: suPool})
	if err != nil {
		t.Fatalf("Assemble(dev, multi_tenant, superuser) failed: %v", err)
	}
	t.Cleanup(func() { _ = devAsm.Close() })

	singleCfg := newProdMultiCfg()
	singleCfg.IAM.Tenancy.Mode = iampub.TenancyModeSingle
	singleAsm, err := bootstrap.Assemble(singleCfg, bootstrap.InfraDeps{Pool: suPool})
	if err != nil {
		t.Fatalf("Assemble(production, single_tenant, superuser) failed: %v", err)
	}
	t.Cleanup(func() { _ = singleAsm.Close() })
}

func TestAssembleStandaloneAppliesWorkspaceOptInTenants(t *testing.T) {
	t.Parallel()

	enabledTenant := uuid.NewV7()
	otherTenant := uuid.NewV7()

	cfg := bootstrap.DefaultStandaloneConfig()
	cfg.Workspace.EnabledTenantIDs = []string{iampub.FormatTenantID(enabledTenant)}

	offlineAsm, err := bootstrap.AssembleStandalone(cfg, bootstrap.InfraDeps{})
	if err != nil {
		t.Fatalf("AssembleStandalone(offline): %v", err)
	}
	t.Cleanup(func() { _ = offlineAsm.Close() })
	if offlineAsm.Workspace == nil || offlineAsm.WorkspaceOperations == nil {
		t.Fatal("expected offline standalone assembly to expose local workspace operations")
	}

	asm, err := bootstrap.AssembleStandalone(cfg, bootstrap.InfraDeps{Enqueuer: &jobstest.FakeEnqueuer{}})
	if err != nil {
		t.Fatalf("AssembleStandalone: %v", err)
	}
	t.Cleanup(func() { _ = asm.Close() })

	if !asm.FlagStore.IsReleaseEnabled(t.Context(), "workspace.enabled", enabledTenant, false) {
		t.Fatal("expected workspace.enabled to be active for configured standalone tenant")
	}
	if asm.FlagStore.IsReleaseEnabled(t.Context(), "workspace.enabled", otherTenant, false) {
		t.Fatal("expected workspace.enabled to remain disabled for unconfigured tenant")
	}
	if asm.Workspace == nil || asm.WorkspaceOperations == nil {
		t.Fatal("expected standalone assembly to expose local workspace operations")
	}

	workerAsm, err := bootstrap.AssembleWorkers(bootstrap.InfraDeps{Enqueuer: &jobstest.FakeEnqueuer{}})
	if err != nil {
		t.Fatalf("AssembleWorkers: %v", err)
	}
	t.Cleanup(func() { _ = workerAsm.Close() })
}
