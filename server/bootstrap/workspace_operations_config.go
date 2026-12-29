package bootstrap

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/netip"
	"net/textproto"
	"os"
	"strings"

	"golang.org/x/net/http/httpguts"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

// WorkspaceOperationsConfig binds a dedicated worker to one connector.
type WorkspaceOperationsConfig struct {
	BaseURL      string        `json:"base_url,omitzero" doc:"Connector origin with a literal private IP and port; plain HTTP requires development loopback"`
	SharedSecret config.Secret `json:"shared_secret,omitzero" doc:"Dedicated worker-to-connector workload token"`
	CAFile       string        `json:"ca_file,omitzero" doc:"PEM trust anchors for the connector server certificate"`
	CertFile     string        `json:"cert_file,omitzero" doc:"PEM worker client certificate chain"`
	KeyFile      string        `json:"key_file,omitzero" doc:"Worker client private key file"`
	// Env comes from the worker process, never from the connector settings.
	Env string `json:"-"`
}

func validWorkspaceOperationsAddress(addr netip.AddrPort) bool {
	ip := addr.Addr()
	return addr.Port() != 0 && ip.Zone() == "" && !ip.Is4In6() && (ip.IsPrivate() || ip.IsLoopback())
}

func validWorkspaceOperationsSecret(secret config.Secret) bool {
	raw := secret.ExposeSecret()
	return len(raw) >= 32 && httpguts.ValidHeaderFieldValue(raw) && textproto.TrimString(raw) == raw && !config.IsWeakDevSecret(raw)
}

// Validate rejects partial configuration and any target requiring DNS, proxying or path resolution.
func (c WorkspaceOperationsConfig) Validate(env string) error {
	if c == (WorkspaceOperationsConfig{Env: c.Env}) {
		if !IsDevEnv(env) {
			return errors.New("workspace_operations is required outside development for a dedicated agent-worker")
		}
		return nil
	}
	scheme, host, ok := strings.Cut(c.BaseURL, "://")
	addr, err := netip.ParseAddrPort(host)
	if !ok || err != nil || !validWorkspaceOperationsAddress(addr) || addr.String() != host {
		return errors.New("workspace_operations.base_url requires a private IP address and port")
	}
	if !validWorkspaceOperationsSecret(c.SharedSecret) {
		return errors.New("workspace_operations.shared_secret requires a strong workload token of at least 32 bytes")
	}
	return c.validateTransport(scheme, IsDevEnv(env) && addr.Addr().IsLoopback())
}

func (c WorkspaceOperationsConfig) validateTransport(scheme string, local bool) error {
	if scheme == httpkit.SchemeHTTP && local && c.CAFile == "" && c.CertFile == "" && c.KeyFile == "" {
		return nil
	}
	if scheme != httpkit.SchemeHTTPS || strings.TrimSpace(c.CAFile) == "" || strings.TrimSpace(c.CertFile) == "" || strings.TrimSpace(c.KeyFile) == "" {
		return errors.New("workspace_operations requires HTTPS with ca_file, cert_file and key_file")
	}
	return nil
}

func (c WorkspaceOperationsConfig) clientTLS() (*tls.Config, error) {
	ca, err := os.ReadFile(c.CAFile)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("workspace_operations: cannot load connector CA")
	}
	identity, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, errors.New("workspace_operations: cannot load worker certificate and key")
	}
	// The transport verifies the server IP SAN against the exact configured origin.
	settings := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{})
	settings.RootCAs = roots
	settings.Certificates = []tls.Certificate{identity}
	return settings, nil
}
