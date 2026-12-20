package template_test

import (
	"slices"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	templatev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/template/v1/templatev1connect"
	template "github.com/felinics/memoh/v2/server/domains/_template"
	"github.com/felinics/memoh/v2/server/domains/_template/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestModuleContractPlanesAuthAndLifecycle(t *testing.T) {
	t.Parallel()

	cfg := template.DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() failed: %v", err)
	}

	mod := template.New(cfg, template.Dependencies{})
	if mod.API() == nil {
		t.Fatal("expected non-nil API")
	}

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	staffID := uuid.NewV7()
	principals := map[string]authctx.AuthContext{
		"Bearer valid-owner": authctxtest.Customer(actorID, tenantID, public.DefaultOwnerPermissions()...),
		"Bearer valid-staff": authctxtest.Staff(staffID, string(authctx.StaffReadOnly), authctx.StaffReadOnly),
	}

	pubSrv := rpckittest.NewEdgeServer(
		t,
		mod.RegisterPublic,
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth(httpkit.HeaderAuthorization, principals),
	)

	workerReg := jobs.NewRegistry()
	subReg := events.NewSubscriberRegistry()
	mod.RegisterWorkers(workerReg)
	mod.RegisterEventSubscribers(subReg)

	procs := pubSrv.Registrar.Procedures()
	if len(procs) != 1 {
		t.Fatalf("got %d public procedures, want 1", len(procs))
	}
	if procs[0].Procedure != templatev1connect.TemplateServiceGetStatusProcedure ||
		procs[0].Plane != commonv1.Plane_PLANE_CUSTOMER ||
		procs[0].Scope != commonv1.AuthScope_AUTH_SCOPE_TENANT ||
		!procs[0].AllowMachine ||
		procs[0].Permission != public.PermRead {
		t.Fatalf("unexpected public procedure metadata: %+v", procs[0])
	}

	// Cross-plane mount must be caught by ValidateAllAnnotated.
	wrongPlaneReg := rpckit.NewRegistrar(commonv1.Plane_PLANE_INTERNAL)
	mod.RegisterPublic(wrongPlaneReg, httpkit.NewRouter())
	if err := wrongPlaneReg.ValidateAllAnnotated(); err == nil {
		t.Fatal("expected ValidateAllAnnotated to reject customer service mounted on internal registrar")
	}

	if err := workerReg.Validate(10 * time.Minute); err != nil {
		t.Fatalf("workerReg.Validate() failed: %v", err)
	}

	subs := subReg.SubscribersFor(public.EventItemCreatedV1)
	if len(subs) != 1 || subs[0].Mode() != events.HandlerModeTx {
		t.Fatalf("expected 1 TxHandler subscriber for %s, got %+v", public.EventItemCreatedV1, subs)
	}

	if features := mod.SiteFeatures(); len(features) != 1 || features[0] == "" {
		t.Fatalf("unexpected SiteFeatures: %v", features)
	}
	rolePerms := mod.RolePermissions()
	if !slices.Contains(rolePerms.TenantRoles["OWNER"], public.PermWrite) ||
		!slices.Contains(rolePerms.TenantRoles["MEMBER"], public.PermRead) {
		t.Fatalf("unexpected RolePermissions: %+v", rolePerms)
	}

	client := templatev1connect.NewTemplateServiceClient(pubSrv.ConnectClient())

	// Unauthenticated call fails closed with CodeUnauthenticated.
	_, err := client.GetStatus(t.Context(), &templatev1.GetStatusRequest{})
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, "")

	// Staff principal is rejected on customer plane with CodePermissionDenied.
	staffOnPubCtx, staffOnPubInfo := connect.NewClientContext(t.Context())
	staffOnPubInfo.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer valid-staff")
	_, err = client.GetStatus(staffOnPubCtx, &templatev1.GetStatusRequest{})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")

	// Authorized customer call succeeds and returns active tenant scope.
	ownerCtx, ownerInfo := connect.NewClientContext(t.Context())
	ownerInfo.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer valid-owner")
	rawResp, err := client.GetStatus(ownerCtx, &templatev1.GetStatusRequest{})
	resp := rpckittest.Must(t, rawResp, err)
	if resp.GetStatus() != "ok" || resp.GetTenantId() != iampub.FormatTenantID(tenantID) {
		t.Fatalf("unexpected GetStatus response: %+v", resp)
	}
}
