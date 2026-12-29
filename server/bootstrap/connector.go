package bootstrap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"

	"github.com/felinics/memoh/v2/server/clientconnector"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

// WorkspaceOperationsServerConfig authenticates agent workers on the connector's
// internal listener, independently of peer forwarding and ordinary internal RPC.
type WorkspaceOperationsServerConfig struct {
	SharedSecret config.Secret `json:"shared_secret" doc:"Dedicated worker-to-connector workload token"`
	CAFile       string        `json:"ca_file,omitzero" doc:"PEM trust anchors dedicated to agent worker client certificates"`
	CertFile     string        `json:"cert_file,omitzero" doc:"PEM connector server certificate chain with an IP SAN"`
	KeyFile      string        `json:"key_file,omitzero" doc:"Connector server private key file"`
}

// Validate allows plaintext only on an explicit development loopback listener.
func (c WorkspaceOperationsServerConfig) Validate(cfg APIConfig) error {
	if !cfg.InternalRPC.Enabled {
		return errors.New("bootstrap: client connector requires the internal plane")
	}
	if err := cfg.InternalRPC.Validate(); err != nil {
		return err
	}
	addr, err := netip.ParseAddrPort(cfg.InternalRPC.HTTP.Addr)
	if err != nil || !validWorkspaceOperationsAddress(addr) || addr.String() != cfg.InternalRPC.HTTP.Addr {
		return errors.New("workspace_operations_server requires a private IP address and port")
	}
	if !validWorkspaceOperationsSecret(c.SharedSecret) || c.SharedSecret == cfg.InternalRPC.SharedSecret {
		return errors.New("workspace_operations_server.shared_secret requires a distinct workload token of at least 32 bytes")
	}
	return c.validateTLS(cfg.IsDevEnv() && addr.Addr().IsLoopback())
}

func (c WorkspaceOperationsServerConfig) validateTLS(local bool) error {
	if local && c.CAFile == "" && c.CertFile == "" && c.KeyFile == "" {
		return nil
	}
	if strings.TrimSpace(c.CAFile) == "" || strings.TrimSpace(c.CertFile) == "" || strings.TrimSpace(c.KeyFile) == "" {
		return errors.New("workspace_operations_server requires mutual TLS with ca_file, cert_file and key_file")
	}
	return nil
}

func (c WorkspaceOperationsServerConfig) serverTLS() (*tls.Config, error) {
	ca, err := os.ReadFile(c.CAFile)
	workers := x509.NewCertPool()
	if err != nil || !workers.AppendCertsFromPEM(ca) {
		return nil, errors.New("workspace_operations_server: cannot load worker CA")
	}
	identity, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, errors.New("workspace_operations_server: cannot load connector certificate and key")
	}
	settings := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{})
	settings.Certificates = []tls.Certificate{identity}
	settings.ClientCAs = workers
	settings.ClientAuth = tls.RequireAndVerifyClientCert
	settings.NextProtos = []string{"h2", "http/1.1"}
	return settings, nil
}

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
		return ext.WorkspaceOperationsServer.Validate(cfg)
	}
	if ext.WorkspaceOperationsServer != (WorkspaceOperationsServerConfig{}) {
		return errors.New("bootstrap: workspace operations server requires the client connector role")
	}
	return nil
}

func (a *Assembly) mountConnector(cfg APIConfig, listenerCfg WorkspaceOperationsServerConfig, deps InfraDeps) error {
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
	clientconnector.Mount(a.InternalRegistrar, a.InternalRouter, operations, a.issueConnectCommand)
	if err := errors.Join(a.PublicRegistrar.ValidateAllAnnotated(), a.InternalRegistrar.ValidateAllAnnotated()); err != nil {
		return err
	}
	httpCfg := cfg.InternalRPC.HTTP
	httpCfg.GRPCReflectionEnabled = false
	handler := httpkit.InternalEdgeMiddleware(a.InternalRouter, deps.Logger)
	a.connectorServer = &httpkit.ManagedServer{
		Name: "internal_rpc", Config: httpCfg,
		Server: httpkit.NewHTTPServer(httpCfg, handler, listenerCfg.CAFile == ""),
	}
	if listenerCfg.CAFile == "" {
		return nil
	}
	settings, err := listenerCfg.serverTLS()
	if err != nil {
		return err
	}
	listener, err := tls.Listen("tcp", httpCfg.Addr, settings)
	if err != nil {
		return fmt.Errorf("workspace_operations_server: listen: %w", err)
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

// Recheck the original lease before returning a bearer command. A lost reply
// leaves the enrollment to expire; never retry the mutation here.
func (a *Assembly) issueConnectCommand(ctx context.Context, target sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
	intent, verify, err := a.AgentSession.ResolveConnect(ctx, target)
	if err != nil {
		return sessionpub.WorkspaceConnectCommand{}, err
	}
	cmd, err := a.Workspace.IssueAgentConnectCommand(ctx, intent)
	if err != nil {
		return sessionpub.WorkspaceConnectCommand{}, err
	}
	if err = verify(ctx); err != nil {
		return sessionpub.WorkspaceConnectCommand{}, err
	}
	return cmd, nil
}
