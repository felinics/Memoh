package connect

import (
	"context"
	"slices"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/daemon/internal/upstream"
)

var _ upstream.ACPSender = (*Conn)(nil)

func acpCommand(req *linkv1.AcpRequest) upstream.Command {
	cmd := upstream.Command{ID: req.GetRequestId()}
	if cmd.ID == "" || req.GetBridgeId() == "" || !knownMessage(req) {
		return cmd
	}
	acpCmd := &upstream.ACPCommand{BridgeID: req.GetBridgeId()}
	if !populateACPAction(acpCmd, req) {
		return cmd
	}
	cmd.ACP = acpCmd
	return cmd
}

func (c *Conn) acpCommandFromProto(req *linkv1.AcpRequest) upstream.Command {
	cmd := acpCommand(req)
	if cmd.ACP == nil || cmd.ACP.Action != upstream.ACPOpen {
		return cmd
	}
	if len(cmd.ACP.ToolCredential) == 0 {
		return cmd
	}
	if !slices.Contains(c.capabilities, capabilityCLI) ||
		!upstream.ValidToolCredential(cmd.ACP.ToolCredential) ||
		!validExecutionID(cmd.ACP.ExecutionID) {
		cmd.ACP = nil
		return cmd
	}
	return cmd
}

func populateACPAction(dst *upstream.ACPCommand, req *linkv1.AcpRequest) bool {
	switch action := req.GetAction().(type) {
	case *linkv1.AcpRequest_Open:
		if action == nil || action.Open == nil || !knownMessage(action.Open) {
			return false
		}
		dst.Action = upstream.ACPOpen
		dst.Command = action.Open.GetCommand()
		dst.Args = slices.Clone(action.Open.GetArgs())
		dst.Dir = action.Open.GetDir()
		dst.Directories = slices.Clone(action.Open.GetDirectories())
		dst.Env = slices.Clone(action.Open.GetEnv())
		dst.ToolCredential = slices.Clone(action.Open.GetToolCredential())
		dst.ExecutionID = action.Open.GetExecutionId()
		return true
	case *linkv1.AcpRequest_Send:
		if action == nil || action.Send == nil || !knownMessage(action.Send) {
			return false
		}
		dst.Action = upstream.ACPSend
		dst.Line = action.Send.GetLine()
		return true
	case *linkv1.AcpRequest_Close:
		if action == nil || action.Close == nil || !knownMessage(action.Close) {
			return false
		}
		dst.Action = upstream.ACPClose
		return true
	default:
		return false
	}
}

// SendACPEvent emits an asynchronous ACP stdout line or process exit event over the daemon link.
func (c *Conn) SendACPEvent(_ context.Context, ev upstream.ACPEvent) error {
	msg := &linkv1.AcpEvent{BridgeId: ev.BridgeID}
	if ev.Exited {
		msg.Body = &linkv1.AcpEvent_Exited{Exited: &linkv1.AcpExited{
			ExitCode: ev.ExitCode,
			Message:  plainText(ev.Message),
		}}
	} else {
		msg.Body = &linkv1.AcpEvent_Line{Line: &linkv1.AcpLine{
			Line: ev.Line,
		}}
	}
	return c.send(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_AcpEvent{AcpEvent: msg}})
}
