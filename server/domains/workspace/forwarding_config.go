package workspace

import (
	"bytes"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
)

// ForwardingPeer pins a trusted internal workspace node identity to a private endpoint.
type ForwardingPeer struct {
	Node        uuid.UUID
	Address     netip.AddrPort
	Certificate []byte
}

// ForwardingConfig pins workspace forwarding node identities separately from the worker operations listener.
type ForwardingConfig struct {
	Node     string                   `json:"node" doc:"Local node UUID"`
	CertFile string                   `json:"cert_file" doc:"Absolute path to the local node PEM leaf"`
	KeyFile  string                   `json:"key_file" doc:"Absolute path to the local node mounted private key"`
	Listen   string                   `json:"listen,omitzero" doc:"Connector only: private IP:port for holder RPCs"`
	Peers    []ForwardingPeerConfig   `json:"peers,omitzero" doc:"Other connectors that may hold live connections"`
	Clients  []ForwardingClientConfig `json:"clients,omitzero" doc:"Connector only: inbound business API identities, never dialed"`
}

// ForwardingClientConfig identifies a node by its unique self-signed certificate.
type ForwardingClientConfig struct {
	Node     string `json:"node" doc:"Trusted node UUID"`
	CertFile string `json:"cert_file" doc:"Absolute path to the node's pinned PEM leaf"`
}

// ForwardingPeerConfig pairs a holder identity with a fixed private address.
type ForwardingPeerConfig struct {
	ForwardingClientConfig
	Address string `json:"address" doc:"Literal private IP:port of the holder listener"`
}

// BuildForwarding builds a host forwarding inventory. Module assembly verifies the leaf and every pin.
func BuildForwarding(node uuid.UUID, identity tls.Certificate, listener net.Listener, peers ...ForwardingPeer) (*spi.Forwarding, error) {
	cfg := &spi.Forwarding{
		Node:     node,
		Identity: identity,
		Listener: listener,
		Peers:    make(map[uuid.UUID]spi.ForwardPeer, len(peers)),
	}
	for _, p := range peers {
		if _, ok := cfg.Peers[p.Node]; ok {
			return nil, errors.New("workspace_forwarding: duplicate workspace node")
		}
		cfg.Peers[p.Node] = spi.ForwardPeer{Address: p.Address, Certificate: p.Certificate}
	}
	return cfg, nil
}

// Configured reports whether any forwarding field is set.
func (c ForwardingConfig) Configured() bool {
	return c.Node != "" || c.CertFile != "" || c.KeyFile != "" || c.Listen != "" || len(c.Peers)+len(c.Clients) != 0
}

// Validate checks forwarding node identities, private endpoints, and holder-vs-client role boundaries.
func (c ForwardingConfig) Validate(holder bool) error {
	if !c.Configured() {
		return nil
	}
	if len(c.Peers)+len(c.Clients) == 0 || len(c.Peers)+len(c.Clients) > 256 || !filepath.IsAbs(c.KeyFile) {
		return errors.New("workspace_forwarding: require a mounted key and a bounded trust list")
	}
	seen := make(map[string]bool)
	if !validForwardingNode(c.Node, c.CertFile, seen) {
		return errors.New("workspace_forwarding: invalid node identity")
	}
	return c.validatePeers(holder, seen)
}

// Open validates c, loads local and pinned PEM certificates, and opens the holder TCP listener last.
func (c ForwardingConfig) Open(holder bool) (*spi.Forwarding, error) {
	if err := c.Validate(holder); err != nil {
		return nil, err
	}
	identity, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
	if err != nil {
		return nil, errors.New("workspace_forwarding: cannot load local identity")
	}
	node, err := uuid.Parse(c.Node)
	if err != nil {
		return nil, err
	}
	peers := make([]ForwardingPeer, 0, len(c.Peers))
	for _, p := range c.Peers {
		id, cert, pinErr := p.pin()
		if pinErr != nil {
			return nil, pinErr
		}
		peers = append(peers, ForwardingPeer{
			Node:        id,
			Address:     netip.MustParseAddrPort(p.Address),
			Certificate: cert,
		})
	}
	inventory, err := BuildForwarding(node, identity, nil, peers...)
	if err != nil || !holder {
		return inventory, err
	}
	inventory.ClientPins = make(map[uuid.UUID][]byte, len(c.Clients))
	for _, client := range c.Clients {
		id, cert, pinErr := client.pin()
		if pinErr != nil {
			return nil, pinErr
		}
		inventory.ClientPins[id] = cert
	}
	addr := net.TCPAddrFromAddrPort(netip.MustParseAddrPort(c.Listen))
	inventory.Listener, err = net.ListenTCP("tcp", addr)
	if err != nil {
		return nil, err
	}
	return inventory, nil
}

func fixedForwardingEndpoint(s string) (netip.AddrPort, bool) {
	addr, err := netip.ParseAddrPort(s)
	ip := addr.Addr()
	return addr, err == nil && addr.Port() != 0 && ip.Zone() == "" && !ip.Is4In6() && (ip.IsPrivate() || ip.IsLoopback())
}

func validForwardingNode(node, file string, seen map[string]bool) bool {
	id, err := uuid.Parse(node)
	if err != nil || id == uuid.Nil() || id.String() != node || seen[node] || !filepath.IsAbs(file) {
		return false
	}
	seen[node] = true
	return true
}

func (c ForwardingConfig) validatePeers(holder bool, seen map[string]bool) error {
	addresses := make(map[netip.AddrPort]bool)
	if holder {
		addr, ok := fixedForwardingEndpoint(c.Listen)
		if !ok {
			return errors.New("workspace_forwarding: expected a fixed private listener")
		}
		addresses[addr] = true
	} else if c.Listen != "" || len(c.Clients) != 0 {
		return errors.New("workspace_forwarding: business API must be outbound only")
	}
	for _, peer := range c.Peers {
		addr, ok := fixedForwardingEndpoint(peer.Address)
		if !ok || addresses[addr] || !validForwardingNode(peer.Node, peer.CertFile, seen) {
			return errors.New("workspace_forwarding: invalid or duplicate holder")
		}
		addresses[addr] = true
	}
	for _, client := range c.Clients {
		if !validForwardingNode(client.Node, client.CertFile, seen) {
			return errors.New("workspace_forwarding: invalid or duplicate client")
		}
	}
	return nil
}

func (c ForwardingClientConfig) pin() (uuid.UUID, []byte, error) {
	id, err := uuid.Parse(c.Node)
	if err != nil {
		return uuid.Nil(), nil, err
	}
	raw, err := os.ReadFile(c.CertFile)
	if err != nil {
		return uuid.Nil(), nil, errors.New("workspace_forwarding: cannot load pinned certificate")
	}
	leaf, rest := pem.Decode(raw)
	if leaf == nil || leaf.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 {
		return uuid.Nil(), nil, errors.New("workspace_forwarding: expected one PEM certificate")
	}
	return id, leaf.Bytes, nil
}
