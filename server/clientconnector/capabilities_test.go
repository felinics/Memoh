package clientconnector

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1/operationsv1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspacepub "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

type bindingStub struct {
	sessionpub.WorkspaceOperations
	resolve func(sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error)
}

func (s bindingStub) WorkspaceCapabilities(_ context.Context, b sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
	return s.resolve(b)
}

func TestWorkspaceOperationsCapabilities(t *testing.T) {
	t.Parallel()
	req := sessionpub.BindingRequest{TenantID: uuid.NewV7(), SessionID: sessionpub.NewSessionID(), WorkspaceID: workspacepub.NewWorkspaceID(), WorkerFence: strings.Repeat("c", 64)}
	for _, want := range []sessionpub.WorkspaceCapabilities{
		{},
		{CanPatch: true},
		{CanStart: true, CanReadOutput: true},
		{CanInspect: true, CanStop: true},
		{CanWriteStdin: true},
		{Source: "rev-1:conn-2", Directory: "proj", Name: "laptop", Shell: "bash", CLI: true, CanStart: true, CanAsk: true},
		{CLI: true, CanAgent: true},
		{CLI: true, CanReadProviders: true},
		{CLI: true, CanWriteProviders: true},
	} {
		c := roundTripClient(t, bindingStub{resolve: func(got sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
			if got != req {
				t.Error("binding changed during discovery")
			}
			return want, nil
		}})
		if got, err := c.WorkspaceCapabilities(t.Context(), req); err != nil || got != want {
			t.Fatalf("capabilities changed: %+v, %v", got, err)
		}
	}
	contextReq := req
	contextReq.IncludeContext = true
	largeEscaped := strings.Repeat("\x01", 128<<10)
	for _, want := range []sessionpub.WorkspaceCapabilities{
		{Source: "rev-2:conn-1", Directory: "app", Name: "devbox", Shell: "zsh", CLI: true, CanStart: true},
		{Source: "rev-2:conn-1", Project: &sessionpub.WorkspaceContext{Cwd: "/repo", Incomplete: true}},
		{
			Source: "rev-2:conn-1", Directory: "app", Name: "devbox", Shell: "zsh", CLI: true,
			Interpreters:  "zsh,python",
			CustomScripts: "pgsql",
			CanStart:      true, CanInspect: true, CanReadOutput: true, CanStop: true, CanWriteStdin: true, CanPatch: true,
			Catalog: &sessionpub.WorkspaceCatalog{
				Workspaces: []sessionpub.WorkspaceCatalogEntry{
					{ID: "wks_01h455vb4pex5vsknk084sn02q", Name: "devbox", Availability: "online", Current: true, Executors: []string{"zsh", "python"}, CustomScripts: []string{"pgsql"}},
					{ID: "wks_01h455vb4pex5vsknk084sn02r", Name: "remote", Availability: "offline"},
				},
			},
			Project: &sessionpub.WorkspaceContext{
				Cwd:          "/repo/app",
				Instructions: []sessionpub.ProjectInstruction{{Path: "/repo/AGENTS.md", Text: largeEscaped}},
				Skills:       []sessionpub.Skill{{Name: "build", Description: "Run build", Path: "/repo/skills/build/SKILL.md"}},
				Incomplete:   true,
			},
		},
	} {
		c := roundTripClient(t, bindingStub{resolve: func(got sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
			if got != contextReq {
				t.Error("context request changed during discovery")
			}
			return want, nil
		}})
		if got, err := c.WorkspaceCapabilities(t.Context(), contextReq); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("context capabilities changed: err=%v", err)
		}
	}
	// Verify JSON responses carrying 128 KiB of control characters (~768 KiB escaped) stay within responseMaxBytes.
	jsonWant := sessionpub.WorkspaceCapabilities{
		Source: "rev-2:conn-1",
		CLI:    true, CanAsk: true, CanAgent: true, CanReadProviders: true, CanWriteProviders: true,
		Project: &sessionpub.WorkspaceContext{
			Cwd:          "/repo/app",
			Instructions: []sessionpub.ProjectInstruction{{Path: "/repo/AGENTS.md", Text: largeEscaped}},
		},
	}
	jsonReply := &operationsv1.WorkspaceCapabilitiesResponse{
		Binding:      encodeBinding(contextReq),
		Capabilities: encodeCapabilities(jsonWant, true),
	}
	rawJSON, err := protojson.Marshal(jsonReply)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawJSON) <= 512<<10 || len(rawJSON) >= responseMaxBytes {
		t.Fatalf("unexpected escaped JSON size: %d", len(rawJSON))
	}
	secret := config.NewSecret(rand.Text() + rand.Text())
	jsonSrv := httptest.NewTestServer(t, operationRouter(t, secret, bindingStub{resolve: func(got sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
		if got != contextReq {
			t.Error("context request changed over JSON")
		}
		return jsonWant, nil
	}}))
	jsonCodec := connectproto.NewJSONCodec()
	jsonCodec.UnmarshalOptions.DiscardUnknown = false
	rpcCfg := rpckit.DefaultClientConfig(jsonSrv.URL)
	rpcCfg.SharedSecret = secret
	rpcCfg.DefaultCallTimeout = defaultCallTimeout
	jsonRPC := rpckit.NewClientWithInterceptors(jsonSrv.Client(), jsonSrv.URL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(rpcCfg)},
		connecthttp.WithCodecs(jsonCodec), connecthttp.WithSendMaxBytes(requestMaxBytes), connecthttp.WithReadMaxBytes(responseMaxBytes))
	jsonClient := client{rpc: operationsv1connect.NewWorkspaceOperationsServiceClient(jsonRPC)}
	if got, err := jsonClient.WorkspaceCapabilities(t.Context(), contextReq); err != nil || !reflect.DeepEqual(got, jsonWant) {
		t.Fatalf("escaped JSON context failed: err=%v", err)
	}
	reject := func(c sessionpub.WorkspaceOperations, req sessionpub.BindingRequest) {
		t.Helper()
		got, err := c.WorkspaceCapabilities(t.Context(), req)
		if err == nil || got != (sessionpub.WorkspaceCapabilities{}) || strings.Contains(err.Error(), "private diagnostics") {
			t.Fatal("failed discovery exposed capabilities or diagnostics")
		}
	}
	reject(roundTripClient(t, bindingStub{resolve: func(sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
		return sessionpub.WorkspaceCapabilities{CanPatch: true}, errors.New("private diagnostics")
	}}), req)
	for _, bad := range []sessionpub.WorkspaceCapabilities{
		{Project: &sessionpub.WorkspaceContext{Cwd: "/repo"}},
	} {
		reject(roundTripClient(t, bindingStub{resolve: func(sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
			return bad, nil
		}}), req)
	}
	for _, bad := range []sessionpub.WorkspaceCapabilities{
		{Project: &sessionpub.WorkspaceContext{}},
		{Project: &sessionpub.WorkspaceContext{Incomplete: true, Instructions: []sessionpub.ProjectInstruction{{Path: "AGENTS.md", Text: "rules"}}}},
		{Project: &sessionpub.WorkspaceContext{Cwd: "/repo", Instructions: []sessionpub.ProjectInstruction{{Path: "AGENTS.md"}}}},
		{Project: &sessionpub.WorkspaceContext{Cwd: "/repo", Instructions: []sessionpub.ProjectInstruction{{Text: "rules"}}}},
		{Project: &sessionpub.WorkspaceContext{Cwd: "/repo", Skills: []sessionpub.Skill{{Name: "s", Description: "d"}}}},
		{Project: &sessionpub.WorkspaceContext{Cwd: "/repo", Skills: []sessionpub.Skill{{Name: "s", Path: "SKILL.md"}}}},
		{Project: &sessionpub.WorkspaceContext{Cwd: "/repo", Skills: []sessionpub.Skill{{Description: "d", Path: "SKILL.md"}}}},
	} {
		reject(roundTripClient(t, bindingStub{resolve: func(sessionpub.BindingRequest) (sessionpub.WorkspaceCapabilities, error) {
			return bad, nil
		}}), contextReq)
	}
	for _, bad := range []sessionpub.BindingRequest{
		{SessionID: req.SessionID, WorkspaceID: req.WorkspaceID, WorkerFence: req.WorkerFence},
		{TenantID: req.TenantID, WorkspaceID: req.WorkspaceID, WorkerFence: req.WorkerFence},
		{TenantID: req.TenantID, SessionID: req.SessionID, WorkerFence: req.WorkerFence},
		{TenantID: req.TenantID, SessionID: req.SessionID, WorkspaceID: req.WorkspaceID},
	} {
		reject(client{}, bad)
	}
	mixed := &operationsv1.WorkspaceCapabilitiesRequest{Binding: encodeBinding(req)}
	addFields(t, mixed, &operationsv1.ApplyPatchRequest{Apply: encodeInvocation(testOperation().Invocation)})
	if got, err := (handler{}).WorkspaceCapabilities(t.Context(), mixed); err == nil || got != nil {
		t.Fatal("discovery accepted a pending dispatch")
	}
	for _, change := range []func(*operationsv1.WorkspaceCapabilitiesResponse){
		func(r *operationsv1.WorkspaceCapabilitiesResponse) { r.Binding.WorkerFence = strings.Repeat("a", 64) },
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.Binding.WorkspaceId = workspacepub.NewWorkspaceID().String()
		},
		func(r *operationsv1.WorkspaceCapabilitiesResponse) { r.Capabilities = nil },
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.Capabilities.Project = &operationsv1.WorkspaceContext{Cwd: "/repo"}
		},
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.GetCapabilities().ProtoReflect().SetUnknown([]byte{0x50, 1})
		},
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			addFields(t, r, &operationsv1.ApplyPatchResponse{Apply: encodeInvocation(testOperation().Invocation)})
		},
	} {
		res := &operationsv1.WorkspaceCapabilitiesResponse{Binding: encodeBinding(req), Capabilities: &operationsv1.Capabilities{CanPatch: true}}
		change(res)
		reject(deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceWorkspaceCapabilitiesProcedure, operationReply(t, res)), req)
	}
	for _, change := range []func(*operationsv1.WorkspaceCapabilitiesResponse){
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.GetCapabilities().GetProject().ProtoReflect().SetUnknown([]byte{0x50, 1})
		},
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.Capabilities.Project.Instructions[0] = nil
		},
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.GetCapabilities().GetProject().GetInstructions()[0].ProtoReflect().SetUnknown([]byte{0x50, 1})
		},
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.Capabilities.Project.Skills[0] = nil
		},
		func(r *operationsv1.WorkspaceCapabilitiesResponse) {
			r.GetCapabilities().GetProject().GetSkills()[0].ProtoReflect().SetUnknown([]byte{0x50, 1})
		},
	} {
		res := &operationsv1.WorkspaceCapabilitiesResponse{
			Binding: encodeBinding(contextReq),
			Capabilities: &operationsv1.Capabilities{
				Project: &operationsv1.WorkspaceContext{
					Cwd:          "/repo",
					Instructions: []*operationsv1.ProjectInstruction{{Path: "AGENTS.md", Text: "rules"}},
					Skills:       []*operationsv1.Skill{{Name: "s", Description: "d", Path: "SKILL.md"}},
				},
			},
		}
		change(res)
		reject(deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceWorkspaceCapabilitiesProcedure, operationReply(t, res)), contextReq)
	}
}

func TestCapabilitiesWithoutCLI(t *testing.T) {
	t.Parallel()
	caps := sessionpub.WorkspaceCapabilities{CanStart: true, CanAsk: true, CanAgent: true, CanReadProviders: true, CanWriteProviders: true}
	if got := encodeCapabilities(caps, false); !proto.Equal(got, &operationsv1.Capabilities{CanStart: true}) {
		t.Fatalf("advertised commands without a CLI: %v", got)
	}
	wire := &operationsv1.Capabilities{CanStart: true, CanAsk: true, CanAgent: true, CanReadProviders: true, CanWriteProviders: true}
	if got, ok := decodeCapabilities(wire, false); !ok || got != (sessionpub.WorkspaceCapabilities{CanStart: true}) {
		t.Fatalf("invalid terminal capabilities without a CLI: %+v, ok=%v", got, ok)
	}
}

func TestWorkspaceOperationsRejectCrossMethodReplies(t *testing.T) {
	t.Parallel()
	req := testOperation()
	target := encodeTarget(req)
	summary := encodeSummary(req, sessionpub.ExecutionResult{ExecutionID: req.ExecutionID, Phase: workspacepub.ExecutionPhaseRunning})
	for _, tc := range []struct {
		path  string
		reply proto.Message
		call  func(sessionpub.WorkspaceOperations, context.Context, sessionpub.ExecutionRequest) (sessionpub.ExecutionResult, error)
	}{
		{operationsv1connect.WorkspaceOperationsServiceStopExecutionProcedure, &operationsv1.StartExecutionResponse{Start: target, Execution: summary}, sessionpub.WorkspaceOperations.StopExecution},
		{operationsv1connect.WorkspaceOperationsServiceInspectExecutionProcedure, &operationsv1.StopExecutionResponse{Stop: target, Execution: summary}, sessionpub.WorkspaceOperations.InspectExecution},
		{operationsv1connect.WorkspaceOperationsServiceStartExecutionProcedure, &operationsv1.StopExecutionResponse{Stop: target, Execution: summary}, sessionpub.WorkspaceOperations.StartExecution},
	} {
		c := deliverOnce(t, tc.path, operationReply(t, tc.reply))
		if got, err := tc.call(c, t.Context(), req); err == nil || got != (sessionpub.ExecutionResult{}) {
			t.Errorf("accepted another method's response on %s", tc.path)
		}
	}
	writeReply := &operationsv1.StartExecutionResponse{Start: target, Execution: summary}
	c := deliverOnce(t, operationsv1connect.WorkspaceOperationsServiceWriteStdinProcedure, operationReply(t, writeReply))
	if got, err := c.WriteStdin(t.Context(), req); err == nil || got != (sessionpub.InputResult{}) {
		t.Error("accepted another method's response on write_stdin")
	}
}
