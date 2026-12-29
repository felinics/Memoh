package spi

import (
	"crypto/tls"
	"net"
	"net/netip"
	"uuid"
)

// Forwarding is an explicit inventory of authenticated callers and holders.
// Each node pins one distinct self-signed leaf for both TLS roles. The DNS SAN
// is <node UUID>.workspace.internal; it is never used for address resolution.
// A holder binds its listener before assembly and closes it on assembly failure.
type Forwarding struct {
	// Node identifies this replica.
	Node uuid.UUID
	// Identity is the local leaf and its matching private signer.
	Identity tls.Certificate
	// Listener is the dedicated private TCP socket, nil for outbound-only callers.
	Listener net.Listener
	// Peers pins the other holders that this node can dial.
	Peers map[uuid.UUID]ForwardPeer
	// ClientPins trusts inbound-only callers by node ID and DER leaf. These
	// callers are never destinations, even if named in the shared directory.
	ClientPins map[uuid.UUID][]byte
}

// ForwardPeer associates a fixed private address with a pinned DER leaf.
type ForwardPeer struct {
	// Address is the fixed private endpoint of the holder service.
	Address netip.AddrPort
	// Certificate is the peer's self-signed DER leaf.
	Certificate []byte
}
