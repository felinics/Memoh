package rpckit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"uuid"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func buildUpgradeTestService(
	t *testing.T,
	fileName string,
	svcName string,
	plane commonv1.Plane,
	methodRule *commonv1.MethodAuthRule,
) protoreflect.ServiceDescriptor {
	t.Helper()

	const (
		pkgName    = "memoh.demo.v1"
		methodName = "Connect"
	)

	optsFile, err := protoregistry.GlobalFiles.FindFileByPath("memoh/common/v1/options.proto")
	if err != nil {
		t.Fatalf("find options.proto: %v", err)
	}
	deps := new(protoregistry.Files)
	if regErr := deps.RegisterFile(optsFile); regErr != nil {
		t.Fatalf("register options.proto: %v", regErr)
	}

	svcOpts := &descriptorpb.ServiceOptions{}
	proto.SetExtension(svcOpts, commonv1.E_ServiceAuth, &commonv1.ServiceAuthRule{Plane: plane})

	methodOpts := &descriptorpb.MethodOptions{}
	proto.SetExtension(methodOpts, commonv1.E_MethodAuth, methodRule)

	fd, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name:       new(fileName),
		Package:    new(pkgName),
		Syntax:     new("proto3"),
		Dependency: []string{"memoh/common/v1/options.proto"},
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: new("ConnectRequest")},
			{Name: new("ConnectResponse")},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name:    new(svcName),
			Options: svcOpts,
			Method: []*descriptorpb.MethodDescriptorProto{{
				Name:            new(methodName),
				InputType:       new("." + pkgName + ".ConnectRequest"),
				OutputType:      new("." + pkgName + ".ConnectResponse"),
				ClientStreaming: new(true),
				ServerStreaming: new(true),
				Options:         methodOpts,
			}},
		}},
	}, deps)
	if err != nil {
		t.Fatalf("build descriptor %s: %v", fileName, err)
	}
	return fd.Services().Get(0)
}

func newWebSocketUpgradeRequest(t *testing.T, proc string, ac *authctx.AuthContext) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, proc, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set(httpkit.HeaderUpgrade, "websocket")
	if ac != nil {
		req = req.WithContext(authctx.WithContext(req.Context(), *ac))
	}
	return req
}

func TestAuthorizeWebSocketUpgradeCustomerPlane(t *testing.T) {
	t.Parallel()

	const (
		connectPerm authctx.Permission = "demo:connect"
		otherPerm   authctx.Permission = "demo:read"
		procPath                       = "/memoh.demo.v1.StreamService/Connect"
	)

	sd := buildUpgradeTestService(
		t,
		"memoh/demo/v1/stream.proto",
		"StreamService",
		commonv1.Plane_PLANE_CUSTOMER,
		&commonv1.MethodAuthRule{
			Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
			Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
			AllowMachine: true,
			Permission:   string(connectPerm),
		},
	)
	reg := NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	reg.recordDescriptor(sd)
	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("ValidateAllAnnotated() = %v", err)
	}

	tenantID := uuid.NewV7()
	actorID := uuid.NewV7()
	machineID := uuid.NewV7()

	sessionWithoutPerm := authctxtest.Customer(actorID, tenantID, otherPerm)
	patWithoutPerm := authctxtest.Machine(actorID, tenantID, authctx.CredentialPAT, otherPerm)
	tenantKeyWithoutPerm := authctxtest.Machine(machineID, tenantID, authctx.CredentialTenantAPIKey, otherPerm)
	wrongPlaneStaff := authctxtest.Staff(actorID, "SUPERADMIN", authctx.StaffReadOnly)
	missingTenant := authctxtest.Machine(machineID, uuid.Nil(), authctx.CredentialMachine, connectPerm)
	suspendedTenantNoPerm := authctxtest.Machine(machineID, tenantID, authctx.CredentialMachine, otherPerm)
	suspendedTenantNoPerm.TenantSuspended = true
	authorizedMachine := authctxtest.Machine(machineID, tenantID, authctx.CredentialMachine, connectPerm)

	cases := []struct {
		name           string
		ac             *authctx.AuthContext
		wantStatus     int
		wantNextCalled bool
	}{
		{
			name:           "unauthenticated_rejected_401",
			ac:             nil,
			wantStatus:     http.StatusUnauthorized,
			wantNextCalled: false,
		},
		{
			name:           "customer_session_without_connect_permission_rejected_403",
			ac:             &sessionWithoutPerm,
			wantStatus:     http.StatusForbidden,
			wantNextCalled: false,
		},
		{
			name:           "pat_without_connect_permission_rejected_403",
			ac:             &patWithoutPerm,
			wantStatus:     http.StatusForbidden,
			wantNextCalled: false,
		},
		{
			name:           "tenant_api_key_without_connect_permission_rejected_403",
			ac:             &tenantKeyWithoutPerm,
			wantStatus:     http.StatusForbidden,
			wantNextCalled: false,
		},
		{
			name:           "staff_principal_on_customer_plane_rejected_403",
			ac:             &wrongPlaneStaff,
			wantStatus:     http.StatusForbidden,
			wantNextCalled: false,
		},
		{
			name:           "machine_credential_without_tenant_rejected_403",
			ac:             &missingTenant,
			wantStatus:     http.StatusForbidden,
			wantNextCalled: false,
		},
		{
			name:           "suspended_tenant_missing_permission_rejected_403",
			ac:             &suspendedTenantNoPerm,
			wantStatus:     http.StatusForbidden,
			wantNextCalled: false,
		},
		{
			name:           "authorized_machine_credential_allowed_to_upgrade",
			ac:             &authorizedMachine,
			wantStatus:     http.StatusSwitchingProtocols,
			wantNextCalled: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			nextCalled := false
			handler := reg.authorizeWebSocketUpgrade(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusSwitchingProtocols)
			}))

			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, newWebSocketUpgradeRequest(t, procPath, tc.ac))
			if nextCalled != tc.wantNextCalled {
				t.Fatalf("nextCalled = %v, want %v (status=%d body=%q)", nextCalled, tc.wantNextCalled, rec.Code, rec.Body.String())
			}
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

func TestAuthorizeWebSocketUpgradeHumanOnlyAndStaffPlane(t *testing.T) {
	t.Parallel()

	t.Run("customer_human_only_rejects_machine_before_upgrade", func(t *testing.T) {
		t.Parallel()

		const procPath = "/memoh.demo.v1.HumanStreamService/Connect"
		sd := buildUpgradeTestService(
			t,
			"memoh/demo/v1/human_stream.proto",
			"HumanStreamService",
			commonv1.Plane_PLANE_CUSTOMER,
			&commonv1.MethodAuthRule{
				Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
				Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
				AllowMachine: false,
				Permission:   "demo:interactive",
			},
		)
		reg := NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
		reg.recordDescriptor(sd)

		tenantID := uuid.NewV7()
		machineCred := authctxtest.Machine(uuid.NewV7(), tenantID, authctx.CredentialMachine, "demo:interactive")
		humanSession := authctxtest.Customer(uuid.NewV7(), tenantID, "demo:interactive")

		var nextCalled bool
		handler := reg.authorizeWebSocketUpgrade(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			nextCalled = true
			w.WriteHeader(http.StatusSwitchingProtocols)
		}))

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, newWebSocketUpgradeRequest(t, procPath, &machineCred))
		if nextCalled || rec.Code != http.StatusForbidden {
			t.Fatalf("machine credential on allow_machine=false: nextCalled=%v status=%d", nextCalled, rec.Code)
		}

		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, newWebSocketUpgradeRequest(t, procPath, &humanSession))
		if !nextCalled || rec.Code != http.StatusSwitchingProtocols {
			t.Fatalf("customer session on allow_machine=false: nextCalled=%v status=%d", nextCalled, rec.Code)
		}
	})

	t.Run("staff_plane_enforces_staff_permission_before_upgrade", func(t *testing.T) {
		t.Parallel()

		const procPath = "/memoh.demo.v1.StaffStreamService/Connect"
		sd := buildUpgradeTestService(
			t,
			"memoh/demo/v1/staff_stream.proto",
			"StaffStreamService",
			commonv1.Plane_PLANE_STAFF,
			&commonv1.MethodAuthRule{
				Auth:       commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
				Permission: string(authctx.StaffWrite),
			},
		)
		reg := NewRegistrar(commonv1.Plane_PLANE_STAFF)
		reg.recordDescriptor(sd)

		readOnlyStaff := authctxtest.Staff(uuid.NewV7(), "READONLY", authctx.StaffReadOnly)
		writeStaff := authctxtest.Staff(uuid.NewV7(), "OPS", authctx.StaffReadOnly, authctx.StaffWrite)

		var nextCalled bool
		handler := reg.authorizeWebSocketUpgrade(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			nextCalled = true
			w.WriteHeader(http.StatusSwitchingProtocols)
		}))

		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, newWebSocketUpgradeRequest(t, procPath, &readOnlyStaff))
		if nextCalled || rec.Code != http.StatusForbidden {
			t.Fatalf("readonly staff on staff:write stream: nextCalled=%v status=%d", nextCalled, rec.Code)
		}

		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, newWebSocketUpgradeRequest(t, procPath, &writeStaff))
		if !nextCalled || rec.Code != http.StatusSwitchingProtocols {
			t.Fatalf("write staff on staff:write stream: nextCalled=%v status=%d", nextCalled, rec.Code)
		}
	})

	t.Run("non_websocket_request_passes_through_without_upgrade_guard", func(t *testing.T) {
		t.Parallel()

		const procPath = "/memoh.demo.v1.PlainStreamService/Connect"
		sd := buildUpgradeTestService(
			t,
			"memoh/demo/v1/plain_stream.proto",
			"PlainStreamService",
			commonv1.Plane_PLANE_CUSTOMER,
			&commonv1.MethodAuthRule{
				Auth:         commonv1.AuthRequirement_AUTH_REQUIREMENT_REQUIRED,
				Scope:        commonv1.AuthScope_AUTH_SCOPE_TENANT,
				AllowMachine: true,
				Permission:   "demo:connect",
			},
		)
		reg := NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
		reg.recordDescriptor(sd)

		nextCalled := false
		handler := reg.authorizeWebSocketUpgrade(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			nextCalled = true
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, procPath, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if !nextCalled || rec.Code != http.StatusOK {
			t.Fatalf("plain POST request: nextCalled=%v status=%d", nextCalled, rec.Code)
		}
	})
}
