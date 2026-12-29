package bootstrap

import (
	"errors"
	"net/http"
	"time"

	"github.com/felinics/memoh/v2/server/clientconnector"
)

// NewWorkspaceOperations returns no port only for an unconfigured development worker.
func NewWorkspaceOperations(cfg WorkspaceOperationsConfig) (clientconnector.Client, error) {
	transport, err := cfg.clientTransport()
	if err != nil || transport == nil {
		return nil, err
	}
	return clientconnector.NewClient(cfg.BaseURL, cfg.SharedSecret, transport), nil
}

func (deps *AgentWorkerDeps) wireWorkspace(cfg AgentWorkerConfig) error {
	if deps.WorkspaceOperations != nil {
		if cfg.WorkspaceOperations != (WorkspaceOperationsConfig{}) {
			return errors.New("bootstrap: cannot combine local and remote workspace operations")
		}
		return nil
	}
	remote := cfg.WorkspaceOperations
	remote.Env = cfg.Env
	client, err := NewWorkspaceOperations(remote)
	if err != nil || client == nil {
		return err
	}
	deps.WorkspaceOperations = client
	if deps.WorkspaceConnectIssuer == nil {
		deps.WorkspaceConnectIssuer = client.IssueConnectCommand
	}
	// ACP needs a lease-bound duplex stream to the daemon holder. The unary
	// operations client cannot provide one; never borrow forwarding credentials.
	return nil
}

func (c WorkspaceOperationsConfig) clientTransport() (*http.Transport, error) {
	// Validate even without an origin: only an empty configuration disables dispatch.
	if err := c.Validate(c.Env); err != nil || c.BaseURL == "" {
		return nil, err
	}
	// A fresh HTTP/1 connection avoids stale-connection and HTTP/2 stream retries.
	// Never inherit a proxy or follow a redirect with the workload token.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport := &http.Transport{
		Protocols: protocols, DisableKeepAlives: true, MaxConnsPerHost: 64,
		TLSHandshakeTimeout: 3 * time.Second,
	}
	if c.CAFile != "" {
		settings, err := c.clientTLS()
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig = settings
	}
	return transport, nil
}
