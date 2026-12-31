package memohcli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	sitev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/site/v1/sitev1connect"
	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

const (
	catalogDiscoveryTimeout = 5 * time.Second

	discoveredKindLeaf      = "leaf"
	discoveredKindMCPServer = "mcp_server"
	discoveredKindMCPTool   = "mcp_tool"

	msgBackendUnreachable = "backend unreachable; check --server and network connectivity"
	msgBackendFailed      = "backend failed while returning the remote command catalog"

	clientSurfaceCustomerCLI   = "customer_cli"
	clientSurfaceCustomerCLIV2 = "customer_cli_v2"
)

var catalogClientSurfaces = []string{clientSurfaceCustomerCLI, clientSurfaceCustomerCLIV2}

// CatalogClientSurfaces returns the client surface tokens advertised during remote catalog discovery.
func CatalogClientSurfaces() []string {
	return slices.Clone(catalogClientSurfaces)
}

func newCatalogDiscoverer(rt *runtime.Runtime) clikit.CatalogDiscoverer {
	return func(ctx context.Context, inv *clikit.Invocation, path []string) (clikit.DiscoveryResult, error) {
		rpc, err := rt.RPC(ctx, inv, true)
		if err != nil {
			return classifyConfigDiscoveryError(err), nil
		}
		callCtx, cancel := context.WithTimeout(ctx, catalogDiscoveryTimeout)
		defer cancel()
		req := &sitev1.GetCliCatalogRequest{
			Path:           slices.Clone(path),
			ClientSurfaces: slices.Clone(catalogClientSurfaces),
		}
		resp, err := sitev1connect.NewSiteServiceClient(rpc.Conn()).GetCliCatalog(callCtx, req)
		if err != nil {
			return classifyRPCDiscoveryError(err, rpc.LastResponse()), nil
		}
		entries, ok := convertCatalogEntries(resp)
		if !ok {
			return clikit.DiscoveryResult{
				State:   clikit.DiscoveryStateBackendError,
				Message: "backend returned an invalid remote command catalog entry",
			}, nil
		}
		return clikit.DiscoveryResult{
			State:   clikit.DiscoveryStateOK,
			Entries: entries,
		}, nil
	}
}

func classifyConfigDiscoveryError(err error) clikit.DiscoveryResult {
	if res, ok := classifyOwnerDiscoveryError(err); ok {
		return res
	}
	cfgErr, ok := errors.AsType[*clikit.ConfigError](err)
	if !ok {
		return clikit.DiscoveryResult{
			State:   clikit.DiscoveryStateUnauthenticated,
			Message: "not signed in; run 'memoh config login' or set MEMOH_TOKEN",
		}
	}
	msg := strings.TrimSpace(cfgErr.Message)
	if hint := strings.TrimSpace(cfgErr.Hint); hint != "" {
		msg += "; " + hint
	}
	if strings.Contains(strings.ToLower(cfgErr.Message), "invalid server url") {
		return clikit.DiscoveryResult{
			State:   clikit.DiscoveryStateOffline,
			Message: msg,
		}
	}
	return clikit.DiscoveryResult{
		State:   clikit.DiscoveryStateUnauthenticated,
		Message: msg,
	}
}

func classifyOwnerDiscoveryError(err error) (clikit.DiscoveryResult, bool) {
	msg := formatDiscoveryErrorMsg(err)
	switch {
	case errors.Is(err, ownercontract.ErrDaemonUnavailable):
		return clikit.DiscoveryResult{State: clikit.DiscoveryStateOffline, Message: msg}, true
	case errors.Is(err, ownercontract.ErrTeamForbidden):
		return clikit.DiscoveryResult{State: clikit.DiscoveryStatePermissionDenied, Message: msg}, true
	case errors.Is(err, ownercontract.ErrInternal):
		return clikit.DiscoveryResult{State: clikit.DiscoveryStateBackendError, Message: msg}, true
	case errors.Is(err, ownercontract.ErrSignedOut),
		errors.Is(err, ownercontract.ErrExpired),
		errors.Is(err, ownercontract.ErrRevoked),
		errors.Is(err, ownercontract.ErrPeerRejected),
		errors.Is(err, ownercontract.ErrRevisionMismatch):
		return clikit.DiscoveryResult{State: clikit.DiscoveryStateUnauthenticated, Message: msg}, true
	default:
		return clikit.DiscoveryResult{}, false
	}
}

func formatDiscoveryErrorMsg(err error) string {
	if ee, ok := errors.AsType[*clikit.ExitError](err); ok {
		msg := strings.TrimSpace(ee.Error())
		if hint := strings.TrimSpace(ee.Hint); hint != "" {
			return msg + "; " + hint
		}
		return msg
	}
	return strings.TrimSpace(err.Error())
}

func classifyRPCDiscoveryError(err error, meta clikit.ResponseMeta) clikit.DiscoveryResult {
	if res, ok := classifyOwnerDiscoveryError(err); ok {
		return res
	}
	if _, isConfig := errors.AsType[*clikit.ConfigError](err); isConfig {
		return classifyConfigDiscoveryError(err)
	}
	ce, isConnect := errors.AsType[*connect.Error](err)
	if !isConnect {
		if meta.Status == 0 {
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateOffline, Message: msgBackendUnreachable}
		}
		return clikit.DiscoveryResult{State: clikit.DiscoveryStateBackendError, Message: msgBackendFailed}
	}
	switch ce.Code() {
	case connect.CodeUnauthenticated:
		return clikit.DiscoveryResult{
			State:   clikit.DiscoveryStateUnauthenticated,
			Message: firstNonEmptyMsg(ce.Message(), "credentials rejected; run 'memoh config login'"),
		}
	case connect.CodePermissionDenied:
		return clikit.DiscoveryResult{
			State:   clikit.DiscoveryStatePermissionDenied,
			Message: firstNonEmptyMsg(ce.Message(), "permission denied while discovering remote commands"),
		}
	default:
		if meta.Status == 0 {
			return clikit.DiscoveryResult{State: clikit.DiscoveryStateOffline, Message: msgBackendUnreachable}
		}
		return clikit.DiscoveryResult{
			State:   clikit.DiscoveryStateBackendError,
			Message: firstNonEmptyMsg(ce.Message(), msgBackendFailed),
		}
	}
}

func convertCatalogEntries(resp *sitev1.GetCliCatalogResponse) ([]clikit.DiscoveredEntry, bool) {
	if resp == nil {
		return nil, false
	}
	protoEntries := resp.GetEntries()
	out := make([]clikit.DiscoveredEntry, 0, len(protoEntries))
	for _, item := range protoEntries {
		if item == nil {
			return nil, false
		}
		kind, ok := fromProtoCommandKind(item.GetKind())
		if !ok || !validCatalogPath(item.GetPath()) {
			return nil, false
		}
		out = append(out, clikit.DiscoveredEntry{
			Path:    slices.Clone(item.GetPath()),
			Group:   item.GetGroup(),
			Kind:    kind,
			Summary: item.GetSummary(),
			Forms:   slices.Clone(item.GetForms()),
			Detail:  item.GetDetail(),
		})
	}
	return out, true
}

func fromProtoCommandKind(kind sitev1.CliCommandKind) (string, bool) {
	switch kind {
	case sitev1.CliCommandKind_CLI_COMMAND_KIND_LEAF:
		return discoveredKindLeaf, true
	case sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_SERVER:
		return discoveredKindMCPServer, true
	case sitev1.CliCommandKind_CLI_COMMAND_KIND_MCP_TOOL:
		return discoveredKindMCPTool, true
	default:
		return "", false
	}
}

func validCatalogPath(path []string) bool {
	if len(path) == 0 {
		return false
	}
	for _, seg := range path {
		if strings.TrimSpace(seg) == "" {
			return false
		}
	}
	return true
}

func firstNonEmptyMsg(msg, fallback string) string {
	if trimmed := strings.TrimSpace(msg); trimmed != "" {
		return trimmed
	}
	return fallback
}
