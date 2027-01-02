package rpckit_test

import (
	"testing"

	"connectrpc.com/connect/v2"

	agentsessionv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/agentsession/v1/agentsessionv1connect"
	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

func TestExtractServiceRulesMatchesMountAndFailsClosed(t *testing.T) {
	t.Parallel()

	procSD := workspacev1.File_memoh_workspace_v1_process_proto.Services().ByName("ProcessControlService")
	mcpSD := agentsessionv1.File_memoh_agentsession_v1_mcp_proto.Services().ByName("McpService")

	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	reg.Mount(nil, procSD, func(srv *connect.Server) {
		workspacev1connect.RegisterProcessControlServiceHandler(srv, workspacev1connect.UnimplementedProcessControlServiceHandler{})
	})
	reg.Mount(nil, mcpSD, func(srv *connect.Server) {
		agentsessionv1connect.RegisterMcpServiceHandler(srv, agentsessionv1connect.UnimplementedMcpServiceHandler{})
	})
	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatalf("ValidateAllAnnotated: %v", err)
	}

	for _, tc := range []struct {
		name      string
		sd        interface{ Methods() interface{ Len() int } }
		wantProcs []string
	}{
		{
			name: "ProcessControlService",
			wantProcs: []string{
				workspacev1connect.ProcessControlServiceSpawnProcessProcedure,
				workspacev1connect.ProcessControlServiceGetProcessProcedure,
				workspacev1connect.ProcessControlServiceKillProcessProcedure,
				workspacev1connect.ProcessControlServiceReadOutputProcedure,
				workspacev1connect.ProcessControlServiceSendInputProcedure,
			},
		},
		{
			name: "McpService",
			wantProcs: []string{
				agentsessionv1connect.McpServiceListMcpServersProcedure,
				agentsessionv1connect.McpServiceGetMcpServerProcedure,
				agentsessionv1connect.McpServiceCreateMcpServerProcedure,
				agentsessionv1connect.McpServiceUpdateMcpServerProcedure,
				agentsessionv1connect.McpServiceDeleteMcpServerProcedure,
				agentsessionv1connect.McpServiceSetMcpServerEnabledProcedure,
				agentsessionv1connect.McpServiceReconnectMcpServerProcedure,
				agentsessionv1connect.McpServiceTransferMcpServerScopeProcedure,
				agentsessionv1connect.McpServiceCallMcpToolProcedure,
			},
		},
	} {
		sd := procSD
		if tc.name == "McpService" {
			sd = mcpSD
		}
		rules, err := rpckit.ExtractServiceRules(commonv1.Plane_PLANE_CUSTOMER, sd)
		if err != nil {
			t.Fatalf("ExtractServiceRules(%s): %v", tc.name, err)
		}
		if len(rules) != len(tc.wantProcs) {
			t.Fatalf("ExtractServiceRules(%s) count = %d, want %d", tc.name, len(rules), len(tc.wantProcs))
		}
		for _, proc := range tc.wantProcs {
			got, ok := rules[proc]
			if !ok {
				t.Fatalf("ExtractServiceRules(%s) missing %s", tc.name, proc)
			}
			want, wantOK := reg.RuleForProcedure(proc)
			if !wantOK || got != want {
				t.Fatalf("rule mismatch for %s: got=%+v want=%+v", proc, got, want)
			}
		}
	}

	if _, err := rpckit.ExtractServiceRules(commonv1.Plane_PLANE_UNSPECIFIED, procSD); err == nil {
		t.Fatal("expected error for PLANE_UNSPECIFIED")
	}
	if _, err := rpckit.ExtractServiceRules(commonv1.Plane_PLANE_CUSTOMER, nil); err == nil {
		t.Fatal("expected error for nil ServiceDescriptor")
	}
	if _, err := rpckit.ExtractServiceRules(commonv1.Plane_PLANE_CUSTOMER); err == nil {
		t.Fatal("expected error for empty ServiceDescriptor list")
	}
	if _, err := rpckit.ExtractServiceRules(commonv1.Plane_PLANE_STAFF, procSD); err == nil {
		t.Fatal("expected plane mismatch error for PLANE_STAFF on PLANE_CUSTOMER service")
	}
	// Cross-descriptor union succeeds cleanly when distinct, and fails closed on duplicate procedures.
	combined, err := rpckit.ExtractServiceRules(commonv1.Plane_PLANE_CUSTOMER, procSD, mcpSD)
	if err != nil {
		t.Fatalf("ExtractServiceRules(procSD, mcpSD): %v", err)
	}
	if len(combined) != procSD.Methods().Len()+mcpSD.Methods().Len() {
		t.Fatalf("combined rules count = %d, want %d", len(combined), procSD.Methods().Len()+mcpSD.Methods().Len())
	}
	if _, err := rpckit.ExtractServiceRules(commonv1.Plane_PLANE_CUSTOMER, procSD, procSD); err == nil {
		t.Fatal("expected duplicate procedure error when passing the same ServiceDescriptor twice")
	}
}
