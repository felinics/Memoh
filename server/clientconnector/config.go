package clientconnector

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"os"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// StreamIdleConnTimeout bounds idle HTTP/2 stream connections reused by OpenACP.
const StreamIdleConnTimeout = 90 * time.Second

// ClientConfig binds a dedicated agent worker to one connector's internal operations listener.
type ClientConfig struct {
	BaseURL      string        `json:"base_url,omitzero" doc:"Connector origin with a literal private IP and port; plain HTTP requires development loopback"`
	SharedSecret config.Secret `json:"shared_secret,omitzero" doc:"Dedicated worker-to-connector workload token"`
	CAFile       string        `json:"ca_file,omitzero" doc:"PEM trust anchors for the connector server certificate"`
	CertFile     string        `json:"cert_file,omitzero" doc:"PEM worker client certificate chain"`
	KeyFile      string        `json:"key_file,omitzero" doc:"Worker client private key file"`
}

// ServerConfig authenticates agent workers on the connector's internal listener,
// independently of peer forwarding and ordinary internal RPC.
type ServerConfig struct {
	SharedSecret config.Secret `json:"shared_secret" doc:"Dedicated worker-to-connector workload token"`
	CAFile       string        `json:"ca_file,omitzero" doc:"PEM trust anchors dedicated to agent worker client certificates"`
	CertFile     string        `json:"cert_file,omitzero" doc:"PEM connector server certificate chain with an IP SAN"`
	KeyFile      string        `json:"key_file,omitzero" doc:"Connector server private key file"`
}

// Validate rejects partial configuration and any target requiring DNS, proxying, or path resolution.
func (c ClientConfig) Validate(isDev bool) error {
	if c == (ClientConfig{}) {
		if !isDev {
			return errors.New("workspace_operations is required outside development for a dedicated agent-worker")
		}
		return nil
	}
	scheme, host, ok := strings.Cut(c.BaseURL, "://")
	addr, err := netip.ParseAddrPort(host)
	if !ok || err != nil || !validEndpointAddr(addr) || addr.String() != host {
		return errors.New("workspace_operations.base_url requires a private IP address and port")
	}
	if !validWorkloadSecret(c.SharedSecret) {
		return errors.New("workspace_operations.shared_secret requires a strong workload token of at least 32 bytes")
	}
	return c.validateTransport(scheme, isDev && addr.Addr().IsLoopback())
}

// Open validates c and returns a dedicated connector Client, or (nil, nil) when unconfigured in development.
func (c ClientConfig) Open(isDev bool) (Client, error) {
	transport, err := c.ClientTransport(isDev)
	if err != nil || transport == nil {
		return nil, err
	}
	streamTransport := StreamTransportFrom(transport, c.CAFile != "")
	return NewClient(c.BaseURL, c.SharedSecret, transport, WithStreamTransport(streamTransport)), nil
}

// StreamTransportFrom clones a validated unary transport for proxy-free pooled
// HTTP/2 (with mTLS) or unencrypted HTTP/2 (for explicit development loopback) OpenACP streams.
func StreamTransportFrom(unary *http.Transport, useTLS bool) *http.Transport {
	// Clone reuses the already-loaded TLSClientConfig (with a distinct copy) without reloading certs.
	stream := unary.Clone()
	stream.DisableKeepAlives = false
	stream.IdleConnTimeout = StreamIdleConnTimeout
	protocols := new(http.Protocols)
	if useTLS {
		protocols.SetHTTP2(true)
		if stream.TLSClientConfig != nil {
			stream.TLSClientConfig.NextProtos = []string{"h2"}
		}
	} else {
		// Validate restricts plaintext origins strictly to explicit development loopback.
		protocols.SetUnencryptedHTTP2(true)
	}
	stream.Protocols = protocols
	return stream
}

// ClientTransport validates c and builds a single-use, proxy-free HTTP/1 transport with optional mTLS.
func (c ClientConfig) ClientTransport(isDev bool) (*http.Transport, error) {
	if err := c.Validate(isDev); err != nil || c.BaseURL == "" {
		return nil, err
	}
	// A fresh HTTP/1 connection avoids stale-connection and HTTP/2 stream retries.
	// Never inherit a proxy or follow a redirect with the workload token.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	transport := &http.Transport{
		Protocols:           protocols,
		DisableKeepAlives:   true,
		MaxConnsPerHost:     64,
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

// Validate checks internal RPC prerequisites, private IP listener bounds, distinct workload secret,
// and mTLS files (allowing plaintext only on an explicit development loopback listener).
func (c ServerConfig) Validate(internalRPC rpckit.ServerConfig, isDev bool) error {
	if !internalRPC.Enabled {
		return errors.New("clientconnector: client connector requires the internal plane")
	}
	if err := internalRPC.Validate(); err != nil {
		return err
	}
	addr, err := netip.ParseAddrPort(internalRPC.HTTP.Addr)
	if err != nil || !validEndpointAddr(addr) || addr.String() != internalRPC.HTTP.Addr {
		return errors.New("workspace_operations_server requires a private IP address and port")
	}
	if !validWorkloadSecret(c.SharedSecret) || c.SharedSecret == internalRPC.SharedSecret {
		return errors.New("workspace_operations_server.shared_secret requires a distinct workload token of at least 32 bytes")
	}
	return c.validateTLS(isDev && addr.Addr().IsLoopback())
}

// ServerTLS loads the worker CA and connector certificate chain into a mutual-TLS server configuration.
func (c ServerConfig) ServerTLS() (*tls.Config, error) {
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

// TLSEnabled reports whether mutual TLS is configured on the connector internal listener.
func (c ServerConfig) TLSEnabled() bool {
	return c.CAFile != ""
}

// ListenTLS binds a mutual-TLS TCP listener on addr using the configured worker CA and server certificate.
func (c ServerConfig) ListenTLS(addr string) (net.Listener, error) {
	settings, err := c.ServerTLS()
	if err != nil {
		return nil, err
	}
	listener, err := tls.Listen("tcp", addr, settings)
	if err != nil {
		return nil, fmt.Errorf("workspace_operations_server: listen: %w", err)
	}
	return listener, nil
}

func (c ClientConfig) validateTransport(scheme string, local bool) error {
	if scheme == httpkit.SchemeHTTP && local && c.CAFile == "" && c.CertFile == "" && c.KeyFile == "" {
		return nil
	}
	if scheme != httpkit.SchemeHTTPS || strings.TrimSpace(c.CAFile) == "" || strings.TrimSpace(c.CertFile) == "" || strings.TrimSpace(c.KeyFile) == "" {
		return errors.New("workspace_operations requires HTTPS with ca_file, cert_file and key_file")
	}
	return nil
}

func (c ClientConfig) clientTLS() (*tls.Config, error) {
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

func (c ServerConfig) validateTLS(local bool) error {
	if local && c.CAFile == "" && c.CertFile == "" && c.KeyFile == "" {
		return nil
	}
	if strings.TrimSpace(c.CAFile) == "" || strings.TrimSpace(c.CertFile) == "" || strings.TrimSpace(c.KeyFile) == "" {
		return errors.New("workspace_operations_server requires mutual TLS with ca_file, cert_file and key_file")
	}
	return nil
}

func validEndpointAddr(addr netip.AddrPort) bool {
	ip := addr.Addr()
	return addr.Port() != 0 && ip.Zone() == "" && !ip.Is4In6() && (ip.IsPrivate() || ip.IsLoopback())
}

func validWorkloadSecret(secret config.Secret) bool {
	raw := secret.ExposeSecret()
	return len(raw) >= 32 && httpguts.ValidHeaderFieldValue(raw) && textproto.TrimString(raw) == raw && !config.IsWeakDevSecret(raw)
}
