package crypto

import "crypto/tls"

// TLSOptions configures TLS policy constructors using Go's standard default key exchange curves,
// which prioritize hybrid post-quantum KEMs (X25519MLKEM768, SecP256r1MLKEM768, and
// SecP384r1MLKEM1024) while seamlessly supporting classical X25519, CurveP256, CurveP384, and
// CurveP521 peers.
type TLSOptions struct {
	// AllowTLS12 relaxes the minimum protocol version from TLS 1.3 to TLS 1.2 for legacy peers.
	AllowTLS12 bool
	// ServerName optionally overrides the SNI and certificate verification hostname.
	ServerName string
}

// InternalTLSConfig returns a hardened TLS configuration for internal infrastructure links (PostgreSQL, Redis, internal RPC).
// It defaults to TLS 1.3 and leaves CurvePreferences nil so Go uses its standard defaults (prioritizing
// hybrid post-quantum KEMs while remaining compatible with classical curves).
func InternalTLSConfig(opts TLSOptions) *tls.Config {
	return &tls.Config{
		MinVersion: resolveMinTLSVersion(opts.AllowTLS12),
		ServerName: opts.ServerName,
	}
}

// OutboundTLSConfig returns a hardened TLS configuration for outbound external HTTPS clients.
// It defaults to TLS 1.3 and leaves CurvePreferences nil so Go uses its standard defaults (prioritizing
// hybrid post-quantum KEMs while seamlessly supporting classical curves).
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

// ApplyOutboundTLS clones base (preserving RootCAs, ServerName, and Certificates),
// enforces the outbound MinVersion policy, disables InsecureSkipVerify, and clears
// CurvePreferences so Go's standard hybrid post-quantum defaults apply.
func ApplyOutboundTLS(base *tls.Config, opts TLSOptions) *tls.Config {
	if base == nil {
		return OutboundTLSConfig(opts)
	}
	cloned := base.Clone()
	cloned.MinVersion = resolveMinTLSVersion(opts.AllowTLS12)
	cloned.CurvePreferences = nil
	cloned.InsecureSkipVerify = false
	if opts.ServerName != "" {
		cloned.ServerName = opts.ServerName
	}
	return cloned
}

// IsPQCCurve reports whether id is a post-quantum or hybrid post-quantum TLS 1.3 key exchange group.
func IsPQCCurve(id tls.CurveID) bool {
	switch id {
	case tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024, tls.MLKEM1024:
		return true
	default:
		return false
	}
}

func resolveMinTLSVersion(allowTLS12 bool) uint16 {
	if allowTLS12 {
		return tls.VersionTLS12
	}
	return tls.VersionTLS13
}
