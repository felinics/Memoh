package filesystem

import (
	"context"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// ValidToolRead verifies that r is a bounded read-only file request issued on behalf of a managed CLI command.
func (r Request) ValidToolRead() bool {
	return r.Action == Read && len(r.Directories) <= 1 &&
		r.Offset == 0 && r.Limit == 0 && r.Cursor == "" && r.Destination == "" &&
		len(r.Data) == 0 && r.Mode == 0 && r.ClientPatch == nil && !r.ContextRead &&
		r.Validate() == nil
}

// ReadToolFile reads one bounded local file within the workspace's file root for an authenticated managed CLI execution.
func ReadToolFile(
	ctx context.Context,
	base *shared.Base,
	link ClientLink,
	ws public.WorkspaceID,
	access shared.ForwardAccess,
	directory string,
	filePath string,
) ([]byte, error) {
	if !access.ValidClientScope() || ws.IsZero() || link == nil || strings.TrimSpace(filePath) == "" {
		return nil, shared.Forbidden()
	}
	// Clear any inbound tool machine AuthContext so link forwarding uses the explicit member ForwardAccess.
	ctx = authctx.WithContext(ctx, authctx.AuthContext{})
	var dirs []string
	if strings.TrimSpace(directory) != "" {
		dirs = []string{directory}
	}
	req := Request{
		Action:         Read,
		Directories:    dirs,
		Path:           filePath,
		ToolRead:       true,
		ClientAccess:   access,
		AccessRevision: access.Revision,
	}
	if !req.ValidToolRead() {
		return nil, shared.Forbidden()
	}
	f := Files{base: base, link: link, tenant: access.Tenant, workspace: ws, run: &domain.Run{}}
	if err := f.run.BindRegistration(access.Revision); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	target, err := link.ClientMachine(ctx, ws, access)
	if err != nil {
		return nil, err
	}
	if activeErr := f.checkActive(ctx, target, &req, access.Scope, access.Principal); activeErr != nil {
		return nil, activeErr
	}
	res, err := link.FileCall(ctx, target, req)
	if err != nil {
		return nil, err
	}
	if f.checkActive(ctx, target, &req, access.Scope, access.Principal) != nil || f.base.Enabled(ctx, f.tenant) != nil || ctx.Err() != nil {
		return nil, public.ErrOutcomeUnknown
	}
	return res.Data, nil
}
