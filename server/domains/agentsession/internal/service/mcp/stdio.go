package mcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const stdioCloseTimeout = 5 * time.Second

type stdioClient struct {
	rpcClient
	sess public.ACPSession
}

func openWorkspaceStdioClient(
	ctx context.Context,
	bridge public.ACPBridge,
	tenantID, actorID uuid.UUID,
	cfg domain.StoredMCPConfig,
	secrets domain.MCPSecrets,
) (*stdioClient, error) {
	if bridge == nil {
		return nil, errors.New("mcp: workspace stdio bridge is not configured")
	}
	wsID, err := workspace.ParseWorkspaceID(cfg.WorkspaceID)
	if err != nil || wsID.IsZero() {
		return nil, errors.New("mcp: invalid stdio workspace_id")
	}
	command := cfg.Command
	args := slices.Clone(cfg.Args)
	if len(args) == 0 {
		command, args, err = domain.SplitMCPCommandLine(command)
		if err != nil {
			return nil, errors.New("mcp: invalid stdio command")
		}
	}
	env := make([]string, 0, len(secrets.StdioEnv))
	for _, key := range slices.Sorted(maps.Keys(secrets.StdioEnv)) {
		env = append(env, key+"="+secrets.StdioEnv[key])
	}
	dir := strings.TrimSpace(cfg.WorkingDirectory)
	if dir == "" {
		dir = "."
	}
	sess, err := bridge.OpenACP(ctx, public.ACPOpenRequest{
		TenantID:    tenantID,
		ActorID:     actorID,
		WorkspaceID: wsID,
		Directory:   dir,
		Command:     command,
		Args:        args,
		Env:         env,
	})
	if err != nil {
		return nil, errors.New("mcp: failed to open workspace stdio subprocess")
	}
	client := &stdioClient{sess: sess}
	client.exchange = client.sendLine
	return client, nil
}

func (c *stdioClient) close(ctx context.Context) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stdioCloseTimeout)
	defer cancel()
	_ = c.sess.Close(closeCtx)
}

func (c *stdioClient) sendLine(ctx context.Context, payload []byte, id int64, budget *responseBudget) (jsontext.Value, error) {
	if err := c.sess.SendLine(ctx, string(payload)); err != nil {
		return nil, errors.New("mcp: stdio send failed")
	}
	if id == 0 {
		return nil, nil
	}
	for budget.frames < maxResponseFrames {
		line, err := c.sess.RecvLine(ctx)
		if err != nil {
			return nil, errors.New("mcp: stdio receive failed")
		}
		if len(line) > maxMCPBodyBytes-budget.bytes {
			return nil, errResponseSize
		}
		budget.bytes += len(line)
		budget.frames++
		if strings.ContainsAny(line, "\r\n") {
			return nil, errInvalidFrame
		}
		result, decodeErr := decodeRPCFrame([]byte(line), id)
		if decodeErr != nil || result != nil {
			return result, decodeErr
		}
	}
	return nil, errFrameLimit
}
