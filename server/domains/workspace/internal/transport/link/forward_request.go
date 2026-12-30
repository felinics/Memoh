package link

import (
	"uuid"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	agentsessionpublic "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
)

func sealCall(keys *crypto.Keyring, call holderCall, workspace public.WorkspaceID, route shared.Route) (*forwardingv1.Sealed, error) {
	if call.ID == uuid.Nil() || !call.valid(call.ProcessBoot) {
		return nil, process.ErrCommandUnreadable
	}
	a := call.Access
	body := &forwardingv1.Call{
		ExpiresUnixMillis: call.Expires, TenantId: a.Tenant.String(),
		Access: encodeAccess(a.Principal, call.ActorType, a.Revision, a.Scope),
	}
	switch p := call.Payload.(type) {
	case holderProbe:
		body.Operation = &forwardingv1.Call_ProbeId{ProbeId: call.ID.String()}
	case holderRefreshExecutors:
		body.Operation = &forwardingv1.Call_RefreshExecutorsId{RefreshExecutorsId: call.ID.String()}
	case holderFile:
		file, err := encodeFileRequest(p.Request)
		if err != nil {
			return nil, process.ErrCommandUnreadable
		}
		file.Id = call.ID.String()
		body.Operation = &forwardingv1.Call_File{File: file}
		body.ContextRead = p.ContextRead
		body.ToolRead = p.ToolRead
		if e := p.ClientPatch; e != nil {
			if e.WorkspaceID != workspace {
				return nil, process.ErrCommandUnreadable
			}
			body.ClientPatch = &forwardingv1.Call_ClientPatch{
				SessionId: e.SessionID.String(), InstanceId: e.InstanceID, DispatchId: e.DispatchID, WorkerFence: e.WorkerFence,
			}
		}
	default:
		cmd, err := call.command()
		if err != nil {
			return nil, err
		}
		body.Operation = &forwardingv1.Call_Command{Command: cmd}
	}
	return sealPayload(keys, body, callBinding(workspace, route))
}

func (call holderCall) command() (*linkv1.Command, error) {
	cmd := &linkv1.Command{Id: call.ID.String(), ExecutionId: call.Execution.String(), StartSequence: call.ProcessBoot}
	switch p := call.Payload.(type) {
	case holderKill:
		cmd.Operation = &linkv1.Command_Kill{Kill: &linkv1.KillCommand{}}
	case holderInput:
		cmd.Operation = &linkv1.Command_WriteStdin{WriteStdin: &linkv1.WriteStdinCommand{
			WriteId: p.WriteID.String(), Data: p.Data, CloseStdin: p.CloseStdin,
		}}
	case holderOutput:
		cmd.Operation = &linkv1.Command_ReadOutput{ReadOutput: &linkv1.ReadOutputCommand{
			Offset: p.Offset, Limit: p.Limit,
		}}
	default:
		return nil, process.ErrCommandUnreadable
	}
	return cmd, nil
}

func openCall(keys *crypto.Keyring, sealed *forwardingv1.Sealed, workspace public.WorkspaceID, route shared.Route) (holderCall, error) {
	var body forwardingv1.Call
	if err := openPayload(keys, sealed, callBinding(workspace, route), &body); err != nil {
		return holderCall{}, err
	}
	access, err := decodeCallAccess(&body)
	if err != nil {
		return holderCall{}, err
	}
	call := holderCall{Expires: body.GetExpiresUnixMillis(), Access: access, ActorType: body.GetAccess().GetActorType()}
	if (body.GetClientPatch() != nil || body.GetToolRead() || body.GetContextRead()) && body.GetFile() == nil {
		return holderCall{}, process.ErrCommandUnreadable
	}
	id, err := decodeCallOperation(&body, access, workspace, &call)
	if err != nil {
		return holderCall{}, err
	}
	call.ID, err = uuid.Parse(id)
	if err != nil || call.ID == uuid.Nil() || !call.valid(call.ProcessBoot) {
		return holderCall{}, process.ErrCommandUnreadable
	}
	return call, nil
}

func decodeCallOperation(body *forwardingv1.Call, access shared.ForwardAccess, workspace public.WorkspaceID, call *holderCall) (string, error) {
	switch op := body.GetOperation().(type) {
	case *forwardingv1.Call_ProbeId:
		call.Payload = holderProbe{}
		return op.ProbeId, nil
	case *forwardingv1.Call_RefreshExecutorsId:
		call.Payload = holderRefreshExecutors{}
		return op.RefreshExecutorsId, nil
	case *forwardingv1.Call_File:
		call.Payload = decodeHolderFile(body, access, workspace)
		return op.File.GetId(), nil
	case *forwardingv1.Call_Command:
		execID, err := public.ParseExecutionID(op.Command.GetExecutionId())
		if err != nil {
			return "", process.ErrCommandUnreadable
		}
		call.Execution = execID
		call.ProcessBoot = op.Command.GetStartSequence()
		call.Payload = decodeHolderCommand(op.Command)
		return op.Command.GetId(), nil
	default:
		return "", process.ErrCommandUnreadable
	}
}

func decodeCallAccess(body *forwardingv1.Call) (shared.ForwardAccess, error) {
	access, err := decodeAccess(body.GetAccess())
	if err != nil {
		return shared.ForwardAccess{}, err
	}
	access.Tenant, err = uuid.Parse(body.GetTenantId())
	if err != nil || access.Tenant == uuid.Nil() {
		return shared.ForwardAccess{}, process.ErrCommandUnreadable
	}
	return access, nil
}

func decodeHolderFile(body *forwardingv1.Call, access shared.ForwardAccess, workspace public.WorkspaceID) holderPayload {
	req := decodeFileRequest(body.GetFile(), access.Revision)
	if req == nil {
		return nil
	}
	file := holderFile{Request: *req, ContextRead: body.GetContextRead(), ToolRead: body.GetToolRead()}
	if file.ContextRead && file.ToolRead {
		return nil
	}
	if d := body.GetClientPatch(); d != nil {
		if file.ContextRead || file.ToolRead {
			return nil
		}
		session, err := agentsessionpublic.ParseSessionID(d.GetSessionId())
		if err != nil {
			return nil
		}
		file.ClientPatch = &agentsessionpublic.Invocation{
			TenantID: access.Tenant, SessionID: session, InstanceID: d.GetInstanceId(), DispatchID: d.GetDispatchId(),
			WorkerFence: d.GetWorkerFence(), WorkspaceID: workspace,
		}
		return file
	}
	return file
}

func decodeHolderCommand(cmd *linkv1.Command) holderPayload {
	switch op := cmd.GetOperation().(type) {
	case *linkv1.Command_Kill:
		return holderKill{}
	case *linkv1.Command_WriteStdin:
		write := op.WriteStdin
		id, err := uuid.Parse(write.GetWriteId())
		if err != nil {
			return nil
		}
		return holderInput{WriteID: id, Data: write.GetData(), CloseStdin: write.GetCloseStdin()}
	case *linkv1.Command_ReadOutput:
		return holderOutput{Offset: op.ReadOutput.GetOffset(), Limit: op.ReadOutput.GetLimit()}
	}
	return nil
}
