package crypto

import "crypto/tls"

// TLSOptions configures TLS policy constructors using Go's standard default key exchange curves,
// which prioritize hybrid post-quantum X25519MLKEM768 while seamlessly supporting classical X25519,
// CurveP256, and CurveP384 peers.
type TLSOptions struct {
	// AllowTLS12 relaxes the minimum protocol version from TLS 1.3 to TLS 1.2 for legacy peers.
	AllowTLS12 bool
	// ServerName optionally overrides the SNI and certificate verification hostname.
	ServerName string
}

// InternalTLSConfig returns a hardened TLS configuration for internal infrastructure links (PostgreSQL, Redis, internal RPC).
// It defaults to TLS 1.3 and leaves CurvePreferences nil so Go uses its standard defaults (prioritizing X25519MLKEM768
// while remaining compatible with X25519, CurveP256, and CurveP384).
func InternalTLSConfig(opts TLSOptions) *tls.Config {
	return &tls.Config{
		MinVersion: resolveMinTLSVersion(opts.AllowTLS12),
		ServerName: opts.ServerName,
	}
}

// OutboundTLSConfig returns a hardened TLS configuration for outbound external HTTPS clients.
// It defaults to TLS 1.3 and leaves CurvePreferences nil so Go uses its standard defaults (prioritizing X25519MLKEM768
// while seamlessly supporting classical curves such as X25519, CurveP256, and CurveP384).
func OutboundTLSConfig(opts TLSOptions) *tls.Config {
	return &tls.Config{
		MinVersion: resolveMinTLSVersion(opts.AllowTLS12),
		ServerName: opts.ServerName,
	}
}

// ApplyInternalTLS clones base (preserving RootCAs, ServerName, InsecureSkipVerify, and Certificates),
// overlays the internal MinVersion policy, and clears CurvePreferences so Go's standard defaults apply.
func ApplyInternalTLS(base *tls.Config, opts TLSOptions) *tls.Config {
	if base == nil {
		return InternalTLSConfig(opts)
	}
	cloned := base.Clone()
	cloned.MinVersion = resolveMinTLSVersion(opts.AllowTLS12)
	cloned.CurvePreferences = nil
	if opts.ServerName != "" {
		cloned.ServerName = opts.ServerName
	}
	return cloned
}

func resolveMinTLSVersion(allowTLS12 bool) uint16 {
	if allowTLS12 {
		return tls.VersionTLS12
	}
	return tls.VersionTLS13
}
