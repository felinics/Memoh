package bootstrap

import (
	"net/http"
	"time"

	"github.com/felinics/memoh/v2/server/clientconnector"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

// NewWorkspaceOperations returns no port when the worker has no configured connector.
func NewWorkspaceOperations(cfg WorkspaceOperationsConfig) (sessionpub.WorkspaceOperations, error) {
	transport, err := cfg.clientTransport()
	if err != nil || transport == nil {
		return nil, err
	}
	return clientconnector.NewClient(cfg.BaseURL, cfg.SharedSecret, transport), nil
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
