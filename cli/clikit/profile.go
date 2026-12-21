package clikit

import (
	"net"
	"net/url"
	"strconv"
	"strings"
)

const (
	schemeHTTP          = "http"
	schemeHTTPS         = "https"
	localProfileName    = "local"
	fallbackProfileName = "server"
)

// ProfileEnv binds global flag names, environment variable names, and fallback values to
// resolve active profile settings without storing mutable state on the application.
type ProfileEnv struct {
	// ProfileFlag is the global flag name selecting a profile (for example "profile").
	ProfileFlag string
	// ProfileEnv is the environment variable selecting a profile.
	ProfileEnv string
	// ServerFlag is the global flag name overriding the server origin (for example "server").
	ServerFlag string
	// ServerEnv is the environment variable overriding the server origin.
	ServerEnv string
	// DefaultServer is the fallback server origin when neither flag, env, nor profile sets one.
	DefaultServer string
	// TokenFlag is the global flag name overriding the bearer token (for example "token").
	TokenFlag string
	// TokenEnv is the environment variable overriding the bearer token.
	TokenEnv string
	// TenantFlag is the optional global flag name overriding the active tenant identifier.
	TenantFlag string
	// TenantEnv is the optional environment variable overriding the active tenant identifier.
	TenantEnv string
}

// ResolveSetting returns the first non-empty trimmed value following flag > env > profile > fallback precedence.
func ResolveSetting(flagVal, envVal, profileVal, fallback string) string {
	for _, cand := range []string{flagVal, envVal, profileVal, fallback} {
		if s := strings.TrimSpace(cand); s != "" {
			return s
		}
	}
	return ""
}

// ResolveLoginProfileName selects a profile name for saving credentials targeting targetServer
// without silently clobbering an existing default profile pointed at a different server.
//
// An explicit profile name always wins. Otherwise, DefaultProfile ("default") is used when no
// default profile exists yet, when its Server is empty, or when its normalized Server matches
// targetServer. When default already points to a different server, an existing profile matching
// targetServer (in sorted name order) is reused; failing that, a deterministic slug is derived
// from targetServer's host ("local" or "local-<port>" for loopback hosts, or a sanitized
// hostname slug), appending -2, -3, and so on if occupied by another server.
func ResolveLoginProfileName(cfg *Config, explicitName, targetServer string) string {
	if explicit := strings.TrimSpace(explicitName); explicit != "" {
		return explicit
	}
	target := normalizeServerOrigin(targetServer)
	if cfg == nil || target == "" {
		return DefaultProfile
	}
	if def := cfg.Profiles[DefaultProfile]; def == nil || normalizeServerOrigin(def.Server) == "" || normalizeServerOrigin(def.Server) == target {
		return DefaultProfile
	}
	for _, name := range cfg.ProfileNames() {
		if p := cfg.Profiles[name]; p != nil && normalizeServerOrigin(p.Server) == target {
			return name
		}
	}
	return deriveUnusedProfileName(cfg, target)
}

// ProfileName returns the explicitly requested profile name from flags or environment, or "".
func (e ProfileEnv) ProfileName(inv *Invocation) string {
	return ResolveSetting(flagExplicit(inv, e.ProfileFlag), envValue(inv, e.ProfileEnv), flagOrEmpty(inv, e.ProfileFlag), "")
}

// ActiveProfile resolves the effective profile name and returns the matching *Profile (or nil if absent).
func (e ProfileEnv) ActiveProfile(inv *Invocation, cfg *Config) (string, *Profile) {
	name := cfg.ResolveName(e.ProfileName(inv))
	p, _ := cfg.LookupProfile(name)
	return name, p
}

// ServerURL resolves the server base URL using flag > env > profile > DefaultServer precedence.
func (e ProfileEnv) ServerURL(inv *Invocation, cfg *Config) string {
	_, p := e.ActiveProfile(inv, cfg)
	profileVal := ""
	if p != nil {
		profileVal = p.Server
	}
	return ResolveSetting(flagExplicit(inv, e.ServerFlag), envValue(inv, e.ServerEnv), profileVal, e.DefaultServer)
}

// Token resolves the bearer credential using flag > env > profile precedence.
func (e ProfileEnv) Token(inv *Invocation, cfg *Config) string {
	_, p := e.ActiveProfile(inv, cfg)
	profileVal := ""
	if p != nil {
		profileVal = p.Token
	}
	return ResolveSetting(flagExplicit(inv, e.TokenFlag), envValue(inv, e.TokenEnv), profileVal, "")
}

// TenantID resolves the active tenant identifier using flag > env > profile precedence.
func (e ProfileEnv) TenantID(inv *Invocation, cfg *Config) string {
	_, p := e.ActiveProfile(inv, cfg)
	profileVal := ""
	if p != nil {
		profileVal = p.TenantID
	}
	return ResolveSetting(flagExplicit(inv, e.TenantFlag), envValue(inv, e.TenantEnv), profileVal, "")
}

// Extra resolves an application-specific key stored in Profile.Extra using flag > env > profile > fallback precedence.
func (e ProfileEnv) Extra(inv *Invocation, cfg *Config, flagName, envKey, extraKey, fallback string) string {
	_, p := e.ActiveProfile(inv, cfg)
	profileVal := ""
	if p != nil && p.Extra != nil {
		profileVal = p.Extra[extraKey]
	}
	return ResolveSetting(flagExplicit(inv, flagName), envValue(inv, envKey), profileVal, fallback)
}

func normalizeServerOrigin(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return strings.ToLower(strings.TrimRight(trimmed, "/"))
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == schemeHTTP && port == "80") || (scheme == schemeHTTPS && port == "443") {
		port = ""
	}
	hostPort := formatNormalizedHostPort(host, port)
	path := strings.TrimRight(u.Path, "/")
	return scheme + "://" + hostPort + path
}

func formatNormalizedHostPort(host, port string) string {
	if port != "" {
		return net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

func deriveUnusedProfileName(cfg *Config, normalizedTarget string) string {
	u, err := url.Parse(normalizedTarget)
	var host, port string
	if err == nil {
		host = strings.ToLower(u.Hostname())
		port = u.Port()
	}
	if isLoopbackHost(host) {
		if !profileOccupied(cfg, localProfileName) {
			return localProfileName
		}
		base := localProfileName
		if port != "" {
			base = localProfileName + "-" + port
		}
		return nextAvailableSlug(cfg, base)
	}
	slug := sanitizeProfileSlug(host)
	if slug == "" {
		slug = fallbackProfileName
	}
	return nextAvailableSlug(cfg, slug)
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func sanitizeProfileSlug(raw string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(raw) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if b.Len() > 0 && !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

func nextAvailableSlug(cfg *Config, base string) string {
	if !profileOccupied(cfg, base) {
		return base
	}
	for n := 2; ; n++ {
		cand := base + "-" + strconv.Itoa(n)
		if !profileOccupied(cfg, cand) {
			return cand
		}
	}
}

func profileOccupied(cfg *Config, name string) bool {
	if cfg == nil || cfg.Profiles == nil {
		return false
	}
	_, exists := cfg.Profiles[name]
	return exists
}

func flagExplicit(inv *Invocation, name string) string {
	if inv == nil || name == "" || !inv.FlagSet(name) {
		return ""
	}
	return inv.String(name)
}

func flagOrEmpty(inv *Invocation, name string) string {
	if inv == nil || name == "" {
		return ""
	}
	return inv.String(name)
}

func envValue(inv *Invocation, key string) string {
	if inv == nil || key == "" {
		return ""
	}
	return inv.Getenv(key)
}
