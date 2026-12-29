package bootstrap

import (
	"errors"
	"fmt"
	"net"

	"github.com/felinics/memoh/v2/server/clientconnector"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

func (ext Extension) validateRole(cfg APIConfig) error {
	if !ext.Role.Valid() {
		return fmt.Errorf("bootstrap: invalid host role %d", ext.Role)
	}
	if ext.WorkspaceForwarding != nil && !cfg.InternalRPC.Enabled {
		return errors.New("bootstrap: workspace forwarding requires the internal plane")
	}
	if ext.Role == app.RoleBusinessAPI && ext.WorkspaceForwarding != nil && ext.WorkspaceForwarding.Listener != nil {
		return errors.New("bootstrap: business API cannot own a forwarding listener")
	}
	if ext.Role == app.RoleClientConnector {
		return ext.WorkspaceOperationsServer.Validate(cfg.InternalRPC, cfg.IsDevEnv())
	}
	if ext.WorkspaceOperationsServer != (clientconnector.ServerConfig{}) {
		return errors.New("bootstrap: workspace operations server requires the client connector role")
	}
	return nil
}

func (a *Assembly) mountConnector(cfg APIConfig, listenerCfg clientconnector.ServerConfig, deps InfraDeps) error {
	if a.IAM == nil || a.Workspace == nil || a.Workspace.CredentialAuthenticator() == nil {
		return errors.New("bootstrap: client connector requires customer and machine credential resolvers")
	}
	// Keep the container for authorization, event topology and drain hooks.
	// Mounting the whole container would also expose business and overlay RPCs.
	a.Workspace.RegisterStreams(a.PublicRegistrar, a.PublicRouter)
	a.AgentSession.RegisterStreams(a.PublicRegistrar, a.PublicRouter)
	operations := a.Workspace.WorkspaceOperations(a.AgentSession)
	if operations == nil {
		return errors.New("bootstrap: connector has no workspace operations service")
	}
	clientconnector.Mount(a.InternalRegistrar, a.InternalRouter, operations, clientconnector.NewConnectIssuer(a.AgentSession, a.Workspace))
	if err := errors.Join(a.PublicRegistrar.ValidateAllAnnotated(), a.InternalRegistrar.ValidateAllAnnotated()); err != nil {
		return err
	}
	httpCfg := cfg.InternalRPC.HTTP
	httpCfg.GRPCReflectionEnabled = false
	handler := httpkit.InternalEdgeMiddleware(a.InternalRouter, deps.Logger)
	a.connectorServer = &httpkit.ManagedServer{
		Name:   "internal_rpc",
		Config: httpCfg,
		Server: httpkit.NewHTTPServer(httpCfg, handler, !listenerCfg.TLSEnabled()),
	}
	if !listenerCfg.TLSEnabled() {
		return nil
	}
	listener, err := listenerCfg.ListenTLS(httpCfg.Addr)
	if err != nil {
		return err
	}
	a.connectorServer.Listener = listener
	// Release a pre-bound socket even if startup fails before Serve takes it.
	a.Container.Add(closerFunc(func() error {
		if err := listener.Close(); !errors.Is(err, net.ErrClosed) {
			return err
		}
		return nil
	}))
	return nil
}
