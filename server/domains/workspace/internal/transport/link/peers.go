package link

import (
	"bytes"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"slices"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"golang.org/x/net/http/httpguts"

	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/config"
	kcrypto "github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var errInvalidPeers = errors.New("workspace: invalid internal listener, node identity or peer inventory")

// Nodes owns the frozen trust set, not the host's listener lifecycle.
type Nodes struct {
	Listener      net.Listener
	Clients       map[uuid.UUID]forwardingv1connect.HolderServiceClient
	StreamClients map[uuid.UUID]forwardingv1connect.HolderServiceClient
	pins          map[string]uuid.UUID
	transports    []*http.Transport
}

func privateAddress(addr netip.AddrPort) bool {
	ip := addr.Addr()
	return addr.Port() != 0 && ip.Zone() == "" && !ip.Is4In6() && (ip.IsPrivate() || ip.IsLoopback())
}

func nodeLeaf(id uuid.UUID, der []byte) (*x509.Certificate, error) {
	c, err := x509.ParseCertificate(bytes.Clone(der))
	if err != nil || id == uuid.Nil() || c.IsCA || c.KeyUsage != x509.KeyUsageDigitalSignature ||
		!slices.Equal(c.DNSNames, []string{id.String() + ".workspace.internal"}) ||
		!slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageClientAuth) ||
		!bytes.Equal(c.RawIssuer, c.RawSubject) || c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature) != nil {
		return nil, errInvalidPeers
	}
	roots := x509.NewCertPool()
	roots.AddCert(c)
	if _, err = c.Verify(x509.VerifyOptions{Roots: roots, DNSName: c.DNSNames[0]}); err != nil {
		return nil, errInvalidPeers
	}
	return c, nil
}

func nodeIdentity(cfg spi.Forwarding) (tls.Certificate, error) {
	if len(cfg.Identity.Certificate) != 1 {
		return tls.Certificate{}, errInvalidPeers
	}
	leaf, err := nodeLeaf(cfg.Node, cfg.Identity.Certificate[0])
	signer, ok := cfg.Identity.PrivateKey.(crypto.Signer)
	if err != nil || !ok {
		return tls.Certificate{}, errInvalidPeers
	}
	key, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil || !bytes.Equal(leaf.RawSubjectPublicKeyInfo, key) {
		return tls.Certificate{}, errInvalidPeers
	}
	return tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: signer, Leaf: leaf}, nil
}

func validWorkload(secret config.Secret) bool {
	raw := secret.ExposeSecret()
	return len(raw) >= 32 && httpguts.ValidHeaderFieldValue(raw) && textproto.TrimString(raw) == raw && !config.IsWeakDevSecret(raw)
}

// NewNodes requires mutual authentication in addition to the workload token.
// Only literal, private endpoints from the host inventory can be dialed.
func NewNodes(cfg spi.Forwarding, secret config.Secret) (*Nodes, error) {
	if cfg.Listener == nil {
		return nil, errInvalidPeers
	}
	local, err := netip.ParseAddrPort(cfg.Listener.Addr().String())
	if err != nil || !privateAddress(local) {
		return nil, errInvalidPeers
	}
	return newNodes(cfg, secret, local)
}

// NewClientNodes builds outbound holder clients without creating a listener
// or accepting any inbound identity.
func NewClientNodes(cfg spi.Forwarding, secret config.Secret) (*Nodes, error) {
	if cfg.Listener != nil || len(cfg.ClientPins) != 0 {
		return nil, errInvalidPeers
	}
	return newNodes(cfg, secret, netip.AddrPort{})
}

func newNodes(cfg spi.Forwarding, secret config.Secret, local netip.AddrPort) (*Nodes, error) {
	count := len(cfg.Peers) + len(cfg.ClientPins)
	if count == 0 || count > 256 || !validWorkload(secret) {
		return nil, errInvalidPeers
	}
	identity, err := nodeIdentity(cfg)
	if err != nil {
		return nil, err
	}
	leaves, err := peerLeaves(cfg, identity.Leaf)
	if err != nil {
		return nil, err
	}
	n := &Nodes{
		Clients:       make(map[uuid.UUID]forwardingv1connect.HolderServiceClient),
		StreamClients: make(map[uuid.UUID]forwardingv1connect.HolderServiceClient),
	}
	addresses := map[netip.AddrPort]bool{local: true}
	for id, peer := range cfg.Peers {
		if !privateAddress(peer.Address) || addresses[peer.Address] {
			return nil, errInvalidPeers
		}
		addresses[peer.Address] = true
		n.addClient(id, peer.Address, identity, leaves[id], secret)
	}
	if cfg.Listener == nil {
		return n, nil
	}
	listener := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{})
	listener.Certificates = []tls.Certificate{identity}
	listener.ClientAuth = tls.RequireAndVerifyClientCert
	listener.ClientCAs = x509.NewCertPool()
	listener.SessionTicketsDisabled = true
	listener.NextProtos = []string{"h2", "http/1.1"}
	n.pins = make(map[string]uuid.UUID, len(leaves))
	for id, cert := range leaves {
		n.pins[string(cert.Raw)] = id
		listener.ClientCAs.AddCert(cert)
	}
	n.Listener = tls.NewListener(cfg.Listener, listener)
	return n, nil
}

// Holders and inbound-only callers must have distinct identities and keys.
func peerLeaves(cfg spi.Forwarding, local *x509.Certificate) (map[uuid.UUID]*x509.Certificate, error) {
	pins := make(map[uuid.UUID][]byte, len(cfg.Peers)+len(cfg.ClientPins))
	maps.Copy(pins, cfg.ClientPins)
	for id, peer := range cfg.Peers {
		if _, duplicate := pins[id]; duplicate {
			return nil, errInvalidPeers
		}
		pins[id] = peer.Certificate
	}
	leaves := make(map[uuid.UUID]*x509.Certificate, len(pins))
	keys := map[string]bool{string(local.RawSubjectPublicKeyInfo): true}
	for id, der := range pins {
		cert, err := nodeLeaf(id, der)
		if err != nil || id == cfg.Node || keys[string(cert.RawSubjectPublicKeyInfo)] {
			return nil, errInvalidPeers
		}
		keys[string(cert.RawSubjectPublicKeyInfo)] = true
		leaves[id] = cert
	}
	return leaves, nil
}

// CloseIdleConnections drains outbound pools without touching other listeners.
func (n *Nodes) CloseIdleConnections() {
	for _, tr := range n.transports {
		tr.CloseIdleConnections()
	}
}

// Authenticated verifies the selected client leaf again at request time.
func (n *Nodes) Authenticated(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cs := r.TLS
		if cs == nil || cs.Version < tls.VersionTLS13 || len(cs.VerifiedChains) == 0 || len(cs.PeerCertificates) != 1 ||
			n.pins[string(cs.PeerCertificates[0].Raw)] == uuid.Nil() || time.Now().After(cs.PeerCertificates[0].NotAfter) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (n *Nodes) addClient(id uuid.UUID, address netip.AddrPort, identity tls.Certificate, leaf *x509.Certificate, secret config.Secret) {
	settings := kcrypto.InternalTLSConfig(kcrypto.TLSOptions{ServerName: leaf.DNSNames[0]})
	settings.Certificates = []tls.Certificate{identity}
	settings.RootCAs = x509.NewCertPool()
	settings.RootCAs.AddCert(leaf)
	settings.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.VerifiedChains) == 0 || len(cs.PeerCertificates) != 1 || !cs.PeerCertificates[0].Equal(leaf) {
			return errInvalidPeers
		}
		return nil
	}
	// Keep unary POSTs on the selected socket. Never inherit a proxy or follow
	// a redirect with the workload secret. Verify both leaves on every call.
	tr := &http.Transport{TLSClientConfig: settings, TLSHandshakeTimeout: 3 * time.Second, DisableKeepAlives: true, MaxConnsPerHost: 64}
	n.transports = append(n.transports, tr)
	cfg := rpckit.DefaultClientConfig("https://" + address.String())
	cfg.SharedSecret = secret
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	rpc := rpckit.NewClientWithInterceptors(client, cfg.BaseURL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(cfg)})
	n.Clients[id] = forwardingv1connect.NewHolderServiceClient(rpc)
	streamTr := tr.Clone()
	streamTr.DisableKeepAlives = false
	streamTr.IdleConnTimeout = 90 * time.Second
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	streamTr.Protocols = protocols
	streamTr.TLSClientConfig.NextProtos = []string{"h2"}
	n.transports = append(n.transports, streamTr)
	streamClient := &http.Client{Transport: streamTr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	streamCfg := cfg
	streamCfg.DefaultCallTimeout = 0
	streamRPC := rpckit.NewClientWithInterceptors(streamClient, streamCfg.BaseURL, []connect.ClientInterceptor{rpckit.NewClientInterceptor(streamCfg)})
	n.StreamClients[id] = forwardingv1connect.NewHolderServiceClient(streamRPC)
}
