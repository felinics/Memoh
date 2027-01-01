package workspace

import (
	"net/http"
	"slices"
	"testing"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestWorkspaceHostSurfaces(t *testing.T) {
	t.Parallel()
	business := []string{
		workspacev1connect.ExecutionServiceName,
		workspacev1connect.WorkspaceNativeBindingServiceName, workspacev1connect.WorkspacePairingServiceName,
		workspacev1connect.WorkspaceServiceName,
	}
	streams := []string{linkv1connect.LinkServiceName, workspacev1connect.ProcessControlServiceName, workspacev1connect.ToolServiceName}
	for _, tc := range []struct {
		name     string
		deps     Dependencies
		business []string
		streams  []string
	}{
		{"combined", Dependencies{}, business, streams},
		{"business", Dependencies{Role: app.RoleBusinessAPI}, business, nil},
		{"connector", Dependencies{Role: app.RoleClientConnector}, nil, streams},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps := tc.deps
			deps.Pool, deps.Events = new(db.Pool), &eventstest.FakePublisher{}
			m, err := New(Config{}, deps)
			if err != nil {
				t.Fatal(err)
			}
			checkWorkspaceMounts(t, m.RegisterPublic, slices.Concat(tc.business, tc.streams))
			checkWorkspaceMounts(t, m.RegisterBusiness, tc.business)
			checkWorkspaceMounts(t, m.RegisterStreams, tc.streams)
			if (m.link != nil) != (tc.streams != nil) || (m.NativeLinkCredentialAuthenticator() != nil) != (tc.streams != nil) {
				t.Fatal("daemon links and authentication belong only to stream hosts")
			}
			if m.ToolCredentialAuthenticator() != nil {
				t.Fatal("tool authentication must stay disabled without Redis")
			}
			if method, path := (toolAuthenticator{}).AllowedRoute(); method != http.MethodPost || path != workspacev1connect.ToolServiceRunProcedure {
				t.Fatalf("toolAuthenticator.AllowedRoute() = (%q, %q), want (%q, %q)", method, path, http.MethodPost, workspacev1connect.ToolServiceRunProcedure)
			}
			authority := struct{ sessionpub.ClientAuthority }{}
			if m.WorkspaceOperations(nil) != nil || (m.WorkspaceOperations(authority) != nil) != (tc.streams != nil) || m.WorkspaceOperations(authority) != nil {
				t.Fatal("only a connection host can bind a single client authority")
			}
			if err = m.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func checkWorkspaceMounts(t *testing.T, mount func(*rpckit.ServiceRegistrar, *httpkit.Router), want []string) {
	t.Helper()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	router := httpkit.NewRouter()
	mount(reg, router)
	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for _, method := range reg.Procedures() {
		if seen[method.Procedure] {
			t.Fatalf("duplicate procedure %s", method.Procedure)
		}
		seen[method.Procedure] = true
		switch method.Procedure {
		case workspacev1connect.WorkspacePairingServiceRedeemWorkspaceEnrollmentProcedure,
			workspacev1connect.WorkspacePairingServiceRedeemPortalEnrollmentProcedure,
			workspacev1connect.WorkspacePairingServiceGetPortalEnrollmentProgressProcedure,
			workspacev1connect.WorkspacePairingServiceCancelPortalEnrollmentByProofProcedure:
			if method.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_PUBLIC ||
				method.Scope != commonv1.AuthScope_AUTH_SCOPE_UNSPECIFIED ||
				method.Permission != "" || method.AllowMachine || method.SkipSessionRenewal {
				t.Errorf("unexpected public guard: %+v", method)
			}
			continue
		}
		permission, machine := public.PermUse, true
		switch method.Procedure {
		case linkv1connect.LinkServiceGetIdentityProcedure, linkv1connect.LinkServiceConnectProcedure:
			permission = public.PermConnect
		case workspacev1connect.ToolServiceRunProcedure:
			permission = public.PermTool
		case workspacev1connect.WorkspaceServiceRenameWorkspaceProcedure,
			workspacev1connect.WorkspaceServiceDisableWorkspaceProcedure,
			workspacev1connect.WorkspaceServiceEnableWorkspaceProcedure,
			workspacev1connect.WorkspaceServiceDeleteWorkspaceProcedure,
			workspacev1connect.WorkspaceServiceBrowseDirectoryProcedure,
			workspacev1connect.WorkspacePairingServiceGetWorkspaceEnrollmentReceiptProcedure,
			workspacev1connect.WorkspacePairingServiceCreatePortalEnrollmentProcedure,
			workspacev1connect.WorkspacePairingServiceGetPortalEnrollmentProcedure,
			workspacev1connect.WorkspacePairingServiceDecidePortalEnrollmentProcedure,
			workspacev1connect.WorkspacePairingServiceCancelPortalEnrollmentProcedure,
			workspacev1connect.WorkspaceNativeBindingServiceBindWorkspaceNativeSessionProcedure,
			workspacev1connect.WorkspaceNativeBindingServiceGetWorkspaceNativeBindingProcedure,
			workspacev1connect.WorkspaceNativeBindingServiceRevokeWorkspaceNativeBindingProcedure:
			machine = false
		}
		if method.Auth != commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED || method.Scope != commonv1.AuthScope_AUTH_SCOPE_TENANT ||
			method.Permission != permission || method.AllowMachine != machine {
			t.Errorf("unexpected tenant guard: %+v", method)
		}
	}
	if seen[workspacev1connect.ToolServiceRunProcedure] != slices.Contains(want, workspacev1connect.ToolServiceName) {
		t.Fatal("ToolService.Run must be mounted with stream services")
	}
	slices.Sort(want)
	if got := reg.RegisteredServices(); !slices.Equal(got, want) {
		t.Fatalf("services = %v, want %v", got, want)
	}
	prefixes := router.ConnectPrefixes()
	if len(prefixes) != len(want) {
		t.Fatalf("mounts = %v, want %v", prefixes, want)
	}
	for _, name := range want {
		if !slices.Contains(prefixes, "/"+name+"/") {
			t.Errorf("missing service %s on router", name)
		}
	}
}

func TestWorkspaceRejectsInvalidHostConfiguration(t *testing.T) {
	t.Parallel()
	for name, deps := range map[string]Dependencies{
		"invalid role":          {Role: app.Role(255)},
		"incomplete forwarding": {Role: app.RoleBusinessAPI, Forwarding: &spi.Forwarding{}},
	} {
		if m, err := New(DefaultConfig(), deps); err == nil || m != nil {
			t.Errorf("accepted %s", name)
		}
	}
}
