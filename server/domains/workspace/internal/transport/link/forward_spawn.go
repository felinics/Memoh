package link

import (
	"fmt"
	"strings"
	"uuid"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func spawnBinding(route shared.Route, workspace public.WorkspaceID, job shared.ForwardedSpawn) string {
	return fmt.Sprintf("%s:%s:%s:%d", callBinding(workspace, route),
		job.TenantID, job.ExecutionID, job.ExpiresAt)
}

// SealSpawn binds the launch to the selected connection and the registered
// execution under the v3 holder binding prefix.
func SealSpawn(keys *crypto.Keyring, route shared.Route, workspace public.WorkspaceID, job shared.ForwardedSpawn) (*forwardingv1.ForwardSpawnRequest, error) {
	c := job.Command
	if !route.ValidForward() || workspace.IsZero() || job.ExecutionID.IsZero() || job.TenantID == uuid.Nil() ||
		c.InitiatorType == "" || !validCaller(c.Initiator, c.InitiatorType, c.AccessRevision, c.Scope) ||
		strings.TrimSpace(c.Script) == "" || !validToolProofSize(c.ToolProof) {
		return nil, process.ErrCommandUnreadable
	}
	spec := &linkv1.SpawnSpec{
		Script:         c.Script,
		Tty:            c.TTY,
		Interpreter:    c.Interpreter,
		Dir:            c.Dir,
		Directories:    c.Directories,
		TimeoutNanos:   c.TimeoutNanos,
		ToolCredential: c.ToolProof,
	}
	for name, value := range c.Env {
		if name == "" || strings.Contains(name, "=") {
			return nil, process.ErrCommandUnreadable
		}
		spec.Env = append(spec.Env, name+"="+value)
	}
	body := &forwardingv1.Spawn{
		Access: encodeAccess(c.Initiator, c.InitiatorType, c.AccessRevision, c.Scope),
		Spec:   spec,
	}
	if !encodeClientStart(body, workspace, job) {
		return nil, process.ErrCommandUnreadable
	}
	sealed, err := sealPayload(keys, body, spawnBinding(route, workspace, job))
	if err != nil {
		return nil, err
	}
	return &forwardingv1.ForwardSpawnRequest{
		Target: encodeTarget(route, workspace), TenantId: job.TenantID.String(), ExecutionId: job.ExecutionID.String(),
		ExpiresUnixMillis: job.ExpiresAt, SealedCommand: sealed,
	}, nil
}

func spawnHeader(req *forwardingv1.ForwardSpawnRequest) (shared.ForwardedSpawn, bool) {
	tenant, tenantErr := uuid.Parse(req.GetTenantId())
	execution, executionErr := public.ParseExecutionID(req.GetExecutionId())
	job := shared.ForwardedSpawn{ExpiresAt: req.GetExpiresUnixMillis(), TenantID: tenant, ExecutionID: execution}
	return job, tenantErr == nil && executionErr == nil && tenant != uuid.Nil() &&
		req.GetSealedCommand().GetCiphertext() != "" && len(req.ProtoReflect().GetUnknown()) == 0
}

func openSpawn(keys *crypto.Keyring, route shared.Route, workspace public.WorkspaceID, req *forwardingv1.ForwardSpawnRequest) (shared.ForwardedSpawn, error) {
	target, id, valid := decodeTarget(req.GetTarget())
	if !valid || target != route || id != workspace {
		return shared.ForwardedSpawn{}, process.ErrCommandUnreadable
	}
	job, ok := spawnHeader(req)
	var body forwardingv1.Spawn
	if !ok || openPayload(keys, req.GetSealedCommand(), spawnBinding(route, workspace, job), &body) != nil {
		return shared.ForwardedSpawn{}, process.ErrCommandUnreadable
	}
	access, err := decodeAccess(body.GetAccess())
	spec := body.GetSpec()
	actorType := body.GetAccess().GetActorType()
	if err != nil || spec == nil || actorType == "" || strings.TrimSpace(spec.GetScript()) == "" || !validToolProofSize(spec.GetToolCredential()) {
		return shared.ForwardedSpawn{}, process.ErrCommandUnreadable
	}
	env := make(map[string]string, len(spec.GetEnv()))
	for _, pair := range spec.GetEnv() {
		name, value, found := strings.Cut(pair, "=")
		if _, duplicate := env[name]; !found || duplicate || name == "" {
			return shared.ForwardedSpawn{}, process.ErrCommandUnreadable
		}
		env[name] = value
	}
	job.Command = shared.SpawnCommand{
		Initiator: access.Principal, InitiatorType: actorType, Scope: access.Scope, AccessRevision: access.Revision,
		Script: spec.GetScript(), Interpreter: spec.GetInterpreter(), TTY: spec.GetTty(), Directories: spec.GetDirectories(), Dir: spec.GetDir(), TimeoutNanos: spec.GetTimeoutNanos(),
		Env: env, ToolProof: spec.GetToolCredential(),
	}
	return decodeClientStart(body.GetClientStart(), workspace, job)
}

func encodeClientStart(body *forwardingv1.Spawn, workspace public.WorkspaceID, job shared.ForwardedSpawn) bool {
	e := job.ClientStart
	if e == nil {
		return true
	}
	if !validClientStart(*e, workspace, job) {
		return false
	}
	body.ClientStart = &forwardingv1.Spawn_ClientStart{
		SessionId: e.SessionID.String(), InstanceId: e.InstanceID, DispatchId: e.DispatchID, WorkerFence: e.WorkerFence,
	}
	return true
}

func decodeClientStart(start *forwardingv1.Spawn_ClientStart, workspace public.WorkspaceID, job shared.ForwardedSpawn) (shared.ForwardedSpawn, error) {
	if start == nil {
		return job, nil
	}
	session, err := agentsessionpublic.ParseSessionID(start.GetSessionId())
	invocation := agentsessionpublic.Invocation{
		TenantID: job.TenantID, WorkspaceID: workspace, SessionID: session,
		InstanceID: start.GetInstanceId(), DispatchID: start.GetDispatchId(), WorkerFence: start.GetWorkerFence(),
	}
	e := agentsessionpublic.ExecutionRequest{Invocation: invocation, ExecutionID: job.ExecutionID}
	if err != nil || !validClientStart(e, workspace, job) {
		return shared.ForwardedSpawn{}, process.ErrCommandUnreadable
	}
	job.ClientStart = &e
	return job, nil
}

func validClientStart(e agentsessionpublic.ExecutionRequest, workspace public.WorkspaceID, job shared.ForwardedSpawn) bool {
	return e.Valid() && e.TenantID == job.TenantID && e.WorkspaceID == workspace && e.ExecutionID == job.ExecutionID &&
		job.Command.Scope.Session
}

func spawnReceipt(keys *crypto.Keyring, job shared.ForwardedSpawn, binding string) (*forwardingv1.ForwardSpawnResponse, error) {
	ack := &linkv1.CommandReply{CommandId: job.ExecutionID.String(), Result: &linkv1.CommandReply_Status{Status: linkv1.ReplyStatus_REPLY_STATUS_OK}}
	sealed, err := sealPayload(keys, ack, binding)
	if err != nil {
		return nil, err
	}
	return &forwardingv1.ForwardSpawnResponse{SealedReply: sealed}, nil
}

func confirmedSpawn(keys *crypto.Keyring, response *forwardingv1.ForwardSpawnResponse, job shared.ForwardedSpawn, binding string) bool {
	var ack linkv1.CommandReply
	return response != nil && len(response.ProtoReflect().GetUnknown()) == 0 && openPayload(keys, response.GetSealedReply(), binding, &ack) == nil &&
		ack.GetCommandId() == job.ExecutionID.String() && ack.GetStatus() == linkv1.ReplyStatus_REPLY_STATUS_OK
}
