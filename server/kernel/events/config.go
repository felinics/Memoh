package events

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/httpclient"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const wildcardPrefix = "*"

// OutboundPeerConfig configures a remote :19090 EventIngressService peer receiving matching local domain events.
type OutboundPeerConfig struct {
	// Name uniquely identifies the target peer for isolated delivery queues, deduplication, and diagnostics.
	Name string `json:"name" doc:"Unique target peer name used for delivery isolation and diagnostics"`
	// Client configures the internal ConnectRPC endpoint URL, internal shared secret, timeout, and HTTP transport.
	Client rpckit.ClientConfig `json:"client" doc:"Internal ConnectRPC client settings targeting the peer's EventIngressService"`
	// PeerToken optionally supplies a dedicated per-peer credential sent via X-Memoh-Event-Peer-Token.
	PeerToken config.Secret `json:"peer_token,omitzero" doc:"Optional dedicated per-peer secret sent via X-Memoh-Event-Peer-Token"`
	// EventTypePrefixes lists non-empty CloudEvents event type prefixes routed to this peer.
	EventTypePrefixes []string `json:"event_type_prefixes" doc:"Non-empty CloudEvents event type prefixes routed to this peer"`
	// MaxAttempts optionally overrides the default River delivery retry budget for this peer when positive.
	MaxAttempts int `json:"max_attempts,omitzero" doc:"Optional maximum River delivery attempts for this peer (defaults to 12)"`
}

// IngressPeerPolicy binds an authorized remote peer pushing to :19090 EventIngressService/Deliver
// to explicit fail-closed CloudEvents source and event-type prefix allowlists.
type IngressPeerPolicy struct {
	// Name uniquely identifies the remote peer matched against the inbound X-Memoh-Event-Peer header.
	Name string `json:"name" doc:"Unique remote peer identifier matched against X-Memoh-Event-Peer"`
	// SharedSecret optionally binds a dedicated per-peer secret verified in constant time via X-Memoh-Event-Peer-Token.
	SharedSecret config.Secret `json:"shared_secret,omitzero" doc:"Optional dedicated per-peer secret verified via X-Memoh-Event-Peer-Token"`
	// AllowedSources lists exact CloudEvents source identifiers this peer is authorized to assert (empty fails closed).
	AllowedSources []string `json:"allowed_sources" doc:"Exact CloudEvents source identifiers this peer is allowed to assert"`
	// AllowedTypePrefixes lists CloudEvents event type prefixes this peer is authorized to publish (empty fails closed).
	AllowedTypePrefixes []string `json:"allowed_type_prefixes" doc:"CloudEvents event type prefixes this peer is allowed to publish"`
}

// Config configures domain event worker delivery, inbox schema targeting, outbound peer relay,
// and inbound :19090 event ingress authority allowlists.
type Config struct {
	// DeliverTimeout bounds each domain event subscriber delivery attempt when positive.
	DeliverTimeout time.Duration `json:"deliver_timeout,omitzero" doc:"Per-attempt timeout for domain event subscriber delivery jobs (defaults to 30s)"`
	// InboxSchema optionally overrides the PostgreSQL schema containing sys_event_inbox (defaults to "public").
	InboxSchema string `json:"inbox_schema,omitzero" doc:"PostgreSQL schema containing sys_event_inbox (defaults to public)"`
	// PeerName identifies this process via X-Memoh-Event-Peer when pushing events to remote peers.
	PeerName string `json:"peer_name,omitzero" doc:"Local producer peer identity sent via X-Memoh-Event-Peer on outbound peer deliveries"`
	// Peers lists remote internal ConnectRPC peers subscribed to subsets of locally published domain events.
	Peers []OutboundPeerConfig `json:"peers,omitzero" doc:"Configured remote EventIngressService peers for cross-process event relay"`
	// IngressPeers binds authorized remote producers calling EventIngressService/Deliver to fail-closed allowlists.
	IngressPeers []IngressPeerPolicy `json:"ingress_peers,omitzero" doc:"Fail-closed authority allowlists for remote peers pushing to EventIngressService"`
}

// DefaultConfig returns production defaults for domain event delivery and fail-closed cross-process ingress.
func DefaultConfig() Config {
	return Config{
		DeliverTimeout: DefaultDeliverTimeout,
		InboxSchema:    defaultInboxSchema,
	}
}

// Resolve returns a copy of c with omitted timeouts, inbox schema, and peer client defaults populated.
func (c Config) Resolve() Config {
	out := c
	if out.DeliverTimeout == 0 {
		out.DeliverTimeout = DefaultDeliverTimeout
	}
	if strings.TrimSpace(out.InboxSchema) == "" {
		out.InboxSchema = defaultInboxSchema
	}
	out.PeerName = strings.TrimSpace(out.PeerName)
	if len(c.Peers) > 0 {
		out.Peers = make([]OutboundPeerConfig, len(c.Peers))
		for i, peer := range c.Peers {
			out.Peers[i] = peer.resolve()
		}
	}
	if len(c.IngressPeers) > 0 {
		out.IngressPeers = make([]IngressPeerPolicy, len(c.IngressPeers))
		for i, pol := range c.IngressPeers {
			out.IngressPeers[i] = pol.resolve()
		}
	}
	return out
}

// Validate checks timeouts, PostgreSQL inbox schema identifiers, outbound peer definitions,
// and fail-closed ingress peer authority policies.
func (c Config) Validate() error {
	var errs []error
	if c.DeliverTimeout < 0 {
		errs = append(errs, errors.New("events: deliver_timeout must not be negative"))
	}
	if _, err := validateSchemaName(c.InboxSchema); err != nil {
		errs = append(errs, err)
	}
	if len(c.Peers) > 0 && strings.TrimSpace(c.PeerName) == "" {
		errs = append(errs, errors.New("events: peer_name is required when outbound peers are configured"))
	}
	errs = append(errs, validateOutboundPeers(c.Peers)...)
	errs = append(errs, validateIngressPolicies(c.IngressPeers)...)
	return errors.Join(errs...)
}

// MatchesType reports whether eventType matches any configured prefix on p.
func (p OutboundPeerConfig) MatchesType(eventType string) bool {
	if !hasCanonicalToken(eventType) {
		return false
	}
	for _, rawPrefix := range p.EventTypePrefixes {
		prefix := strings.TrimSpace(rawPrefix)
		if prefix == "" || prefix == wildcardPrefix {
			continue
		}
		if strings.HasPrefix(eventType, prefix) {
			return true
		}
	}
	return false
}

// Authorizes reports whether p explicitly authorizes (source, eventType).
// Empty values, inputs with leading or trailing whitespace, or empty allowlists always fail closed.
func (p IngressPeerPolicy) Authorizes(source, eventType string) bool {
	if !hasCanonicalToken(source) || !hasCanonicalToken(eventType) {
		return false
	}
	return p.allowsSource(source) && p.allowsTypePrefix(eventType)
}

func (p IngressPeerPolicy) allowsSource(source string) bool {
	for _, raw := range p.AllowedSources {
		candidate := strings.TrimSpace(raw)
		if candidate != "" && candidate != wildcardPrefix && candidate == source {
			return true
		}
	}
	return false
}

func (p IngressPeerPolicy) allowsTypePrefix(eventType string) bool {
	for _, rawPrefix := range p.AllowedTypePrefixes {
		prefix := strings.TrimSpace(rawPrefix)
		if prefix == "" || prefix == wildcardPrefix {
			continue
		}
		if strings.HasPrefix(eventType, prefix) {
			return true
		}
	}
	return false
}

func hasCanonicalToken(s string) bool {
	return s != "" && s == strings.TrimSpace(s)
}

func (p OutboundPeerConfig) resolve() OutboundPeerConfig {
	out := p
	out.Name = strings.TrimSpace(p.Name)
	defaults := rpckit.DefaultClientConfig(strings.TrimSpace(p.Client.BaseURL))
	if out.Client.BaseURL != "" {
		out.Client.BaseURL = strings.TrimSpace(out.Client.BaseURL)
	}
	if out.Client.DefaultCallTimeout == 0 {
		out.Client.DefaultCallTimeout = defaults.DefaultCallTimeout
	}
	if isZeroHTTPConfig(out.Client.HTTP) {
		out.Client.HTTP = defaults.HTTP
	}
	out.EventTypePrefixes = normalizeNonEmptyStrings(p.EventTypePrefixes)
	return out
}

func (p IngressPeerPolicy) resolve() IngressPeerPolicy {
	out := p
	out.Name = strings.TrimSpace(p.Name)
	out.AllowedSources = normalizeNonEmptyStrings(p.AllowedSources)
	out.AllowedTypePrefixes = normalizeNonEmptyStrings(p.AllowedTypePrefixes)
	return out
}

func isZeroHTTPConfig(cfg httpclient.Config) bool {
	return cfg == (httpclient.Config{})
}

func normalizeNonEmptyStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func validateOutboundPeers(peers []OutboundPeerConfig) []error {
	var errs []error
	seen := make(map[string]bool, len(peers))
	for i, peer := range peers {
		resolved := peer.resolve()
		switch {
		case resolved.Name == "":
			errs = append(errs, fmt.Errorf("events: peers[%d].name is required", i))
		case seen[resolved.Name]:
			errs = append(errs, fmt.Errorf("events: duplicate outbound peer name %q", resolved.Name))
		default:
			seen[resolved.Name] = true
		}
		if err := resolved.Client.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("events: peers[%d].client: %w", i, err))
		}
		if resolved.Client.SharedSecret.IsEmpty() {
			errs = append(errs, fmt.Errorf("events: peers[%d].client.shared_secret is required", i))
		}
		if peer.MaxAttempts < 0 {
			errs = append(errs, fmt.Errorf("events: peers[%d].max_attempts must not be negative", i))
		}
		errs = append(errs, validatePrefixList(fmt.Sprintf("events: peers[%d].event_type_prefixes", i), peer.EventTypePrefixes)...)
	}
	return errs
}

func validateIngressPolicies(policies []IngressPeerPolicy) []error {
	var errs []error
	seen := make(map[string]bool, len(policies))
	for i, pol := range policies {
		name := strings.TrimSpace(pol.Name)
		switch {
		case name == "":
			errs = append(errs, fmt.Errorf("events: ingress_peers[%d].name is required", i))
		case seen[name]:
			errs = append(errs, fmt.Errorf("events: duplicate ingress peer policy %q", name))
		default:
			seen[name] = true
		}
		errs = append(errs, validateExactList(fmt.Sprintf("events: ingress_peers[%d].allowed_sources", i), pol.AllowedSources)...)
		errs = append(errs, validatePrefixList(fmt.Sprintf("events: ingress_peers[%d].allowed_type_prefixes", i), pol.AllowedTypePrefixes)...)
	}
	return errs
}

func validateExactList(label string, values []string) []error {
	if len(values) == 0 {
		return []error{fmt.Errorf("%s must contain at least one entry", label)}
	}
	var errs []error
	for i, raw := range values {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == wildcardPrefix {
			errs = append(errs, fmt.Errorf("%s[%d] must be a concrete non-wildcard value", label, i))
		}
	}
	return errs
}

func validatePrefixList(label string, prefixes []string) []error {
	if len(prefixes) == 0 {
		return []error{fmt.Errorf("%s must contain at least one non-empty prefix", label)}
	}
	var errs []error
	for i, raw := range prefixes {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == wildcardPrefix || strings.Contains(trimmed, wildcardPrefix) {
			errs = append(errs, fmt.Errorf("%s[%d] must be a concrete non-wildcard prefix", label, i))
		}
	}
	return errs
}

func cloneIngressPolicies(policies []IngressPeerPolicy) map[string]IngressPeerPolicy {
	out := make(map[string]IngressPeerPolicy, len(policies))
	for _, pol := range policies {
		resolved := pol.resolve()
		if resolved.Name == "" {
			continue
		}
		out[resolved.Name] = IngressPeerPolicy{
			Name:                resolved.Name,
			SharedSecret:        resolved.SharedSecret,
			AllowedSources:      slices.Clone(resolved.AllowedSources),
			AllowedTypePrefixes: slices.Clone(resolved.AllowedTypePrefixes),
		}
	}
	return out
}
