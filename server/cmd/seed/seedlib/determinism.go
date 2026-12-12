package seedlib

import (
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"strings"
	"uuid"

	"github.com/felinics/memoh/v2/server/kernel/telemetry"
	"github.com/felinics/memoh/v2/server/kernel/typeid"
)

const (
	// DefaultSeed is the canonical deterministic seed string used when callers do not override --seed.
	DefaultSeed = "memoh-dev-v1"
	// DefaultDevEmailDomain is the default local development email domain for generated fixture identities.
	DefaultDevEmailDomain = "dev.memoh.ai"

	uuidV7EpochByte0   = 0x01
	uuidV7EpochByte1Hi = 0x90
)

type seedRequestPrefix struct{}

// Generator derives deterministic UUIDs, key material, pseudo-random streams, credentials,
// and human-readable names from a single seed string.
type Generator struct {
	seed string
}

// Prefix returns the canonical req TypeID prefix for deterministic seed request IDs.
func (seedRequestPrefix) Prefix() string { return telemetry.RequestIDPrefix }

// NewGenerator constructs a deterministic Generator for seed, defaulting to DefaultSeed when blank.
func NewGenerator(seed string) *Generator {
	trimmed := strings.TrimSpace(seed)
	if trimmed == "" {
		trimmed = DefaultSeed
	}
	return &Generator{seed: trimmed}
}

// Seed returns the normalized seed string backing g.
func (g *Generator) Seed() string {
	if g == nil || g.seed == "" {
		return DefaultSeed
	}
	return g.seed
}

// IsDefaultSeed reports whether g uses DefaultSeed.
func (g *Generator) IsDefaultSeed() bool {
	return g.Seed() == DefaultSeed
}

// UUID derives a deterministic, collision-free RFC 9562 UUIDv7 for (scope, key) from g's seed.
func (g *Generator) UUID(scope, key string) uuid.UUID {
	sum := g.Bytes32("uuid:"+scope, key)
	var raw [16]byte
	copy(raw[:], sum[:16])
	// Keep the 48-bit timestamp prefix within 2024..2026 while preserving 110 bits of SHA-256 entropy.
	raw[0] = uuidV7EpochByte0
	raw[1] = uuidV7EpochByte1Hi | (raw[1] & 0x0f)
	raw[6] = (raw[6] & 0x0f) | 0x70
	raw[8] = (raw[8] & 0x3f) | 0x80
	return uuid.UUID(raw)
}

// Bytes32 derives deterministic 32-byte material for (scope, key) using SHA-256.
func (g *Generator) Bytes32(scope, key string) [sha256.Size]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(g.Seed()))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(scope))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(key))
	var out [sha256.Size]byte
	h.Sum(out[:0])
	return out
}

// RNG returns a deterministic ChaCha8-backed pseudo-random generator isolated to stream.
func (g *Generator) RNG(stream string) *rand.Rand {
	seedBytes := g.Bytes32("rng", stream)
	//nolint:gosec // Deterministic pseudo-random stream for local development fixture generation only.
	return rand.New(rand.NewChaCha8(seedBytes))
}

// RequestID returns a canonical req_ TypeID derived deterministically from (scope, key).
func (g *Generator) RequestID(scope, key string) string {
	return typeid.FromUUID[seedRequestPrefix](g.UUID(scope, key)).String()
}

// TraceID returns a canonical 32-lowercase-hex W3C TraceID derived deterministically from (scope, key).
func (g *Generator) TraceID(scope, key string) string {
	return strings.ReplaceAll(g.UUID(scope, key).String(), "-", "")
}

// SessionSecret derives a deterministic session secret for label.
// When g uses DefaultSeed, it matches DeriveDevSessionSecret(label) for anchor compatibility.
func (g *Generator) SessionSecret(label string) SessionSecret {
	if g.IsDefaultSeed() {
		return DeriveDevSessionSecret(label)
	}
	return deriveSessionSecret(SeedDerivationNamespace + g.Seed() + ":session:" + label)
}

// StructuredSecret derives a deterministic checksummed token for prefix and label.
// When g uses DefaultSeed, it matches DeriveDevStructuredSecret(prefix, label) for anchor compatibility.
func (g *Generator) StructuredSecret(prefix, label string) StructuredSecret {
	if g.IsDefaultSeed() {
		return DeriveDevStructuredSecret(prefix, label)
	}
	return deriveStructuredSecret(prefix, SeedDerivationNamespace+g.Seed()+":structured:"+prefix+":"+label)
}

// NamedEmail formats an indexed email using canonical anchor naming:
// index <= 1 yields "localPrefix@domain"; index >= 2 yields "localPrefix-N@domain".
func (g *Generator) NamedEmail(localPrefix, domain string, index int) string {
	return NamedEmail(localPrefix, domain, index)
}

// NamedDisplay formats an indexed display name:
// index <= 1 yields "baseName"; index >= 2 yields "baseName N".
func (g *Generator) NamedDisplay(baseName string, index int) string {
	return NamedDisplay(baseName, index)
}

// DeterministicUUIDv7 returns a stable UUIDv7-shaped identifier for the given fixture group and sequence number.
func DeterministicUUIDv7(group uint16, seq uint32) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("01900000-0000-7%03x-8000-%012x", group&0x0FFF, seq))
}

// DeterministicRequestID returns a canonical req_ TypeID derived from DeterministicUUIDv7.
func DeterministicRequestID(group uint16, seq uint32) string {
	return typeid.FromUUID[seedRequestPrefix](DeterministicUUIDv7(group, seq)).String()
}

// DeterministicTraceID returns a canonical 32-lowercase-hex W3C TraceID derived from DeterministicUUIDv7.
func DeterministicTraceID(group uint16, seq uint32) string {
	return strings.ReplaceAll(DeterministicUUIDv7(group, seq).String(), "-", "")
}

// NamedEmail formats an indexed email using canonical anchor naming:
// index <= 1 yields "localPrefix@domain"; index >= 2 yields "localPrefix-N@domain".
func NamedEmail(localPrefix, domain string, index int) string {
	prefix := strings.TrimSpace(localPrefix)
	dom := strings.TrimSpace(domain)
	if dom == "" {
		dom = DefaultDevEmailDomain
	}
	if index <= 1 {
		return prefix + "@" + dom
	}
	return fmt.Sprintf("%s-%d@%s", prefix, index, dom)
}

// NamedDisplay formats an indexed display name:
// index <= 1 yields "baseName"; index >= 2 yields "baseName N".
func NamedDisplay(baseName string, index int) string {
	trimmed := strings.TrimSpace(baseName)
	if index <= 1 {
		return trimmed
	}
	return fmt.Sprintf("%s %d", trimmed, index)
}
