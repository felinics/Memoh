// Package weburl provides domain-agnostic relative URL builders, query
// parameter helpers, and strict return-path sanitization shared across
// frontend planes.
package weburl

import (
	"net/url"
	"slices"
	"strings"
)

// Domain-agnostic root path and query parameter primitives.
const (
	// RootPath is the canonical relative root path.
	RootPath = "/"
	// ParamReturnTo is the query parameter name carrying a sanitized relative return target.
	ParamReturnTo = "return_to"
)

// Option configures optional query parameters for relative URL builders.
type Option func(*queryOptions)

type queryOptions struct {
	params url.Values
}

// WithParam sets an explicit query parameter when both key and value are non-empty after trimming.
func WithParam(key, value string) Option {
	return func(o *queryOptions) {
		k := strings.TrimSpace(key)
		v := strings.TrimSpace(value)
		if k == "" || v == "" {
			return
		}
		if o.params == nil {
			o.params = url.Values{}
		}
		o.params.Set(k, v)
	}
}

// WithReturnTo attaches a sanitized non-root return_to query parameter when raw is safe and non-root,
// rejecting any path matching blockedPrefixes.
func WithReturnTo(raw string, blockedPrefixes ...string) Option {
	return func(o *queryOptions) {
		if strings.TrimSpace(raw) == "" {
			return
		}
		if o.params == nil {
			o.params = url.Values{}
		}
		SetOptionalReturnTo(o.params, raw, blockedPrefixes...)
	}
}

// CollectOptions resolves a variadic list of Option values into a fresh url.Values map.
func CollectOptions(opts ...Option) url.Values {
	var cfg queryOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg.params
}

// BuildPath constructs a canonical relative URL from path and optional query parameters,
// omitting blank values and encoding query keys in deterministic lexical order.
func BuildPath(path string, params url.Values) string {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		cleanPath = RootPath
	}
	if len(params) == 0 {
		return cleanPath
	}
	filtered := url.Values{}
	for key, vals := range params {
		k := strings.TrimSpace(key)
		if k == "" {
			continue
		}
		for _, val := range vals {
			if v := strings.TrimSpace(val); v != "" {
				filtered.Add(k, v)
			}
		}
	}
	encoded := filtered.Encode()
	if encoded == "" {
		return cleanPath
	}
	return cleanPath + "?" + encoded
}

// AppendQuery merges non-empty parameters from params onto rawPath without producing
// duplicate question marks, overriding matching keys while preserving any fragment.
func AppendQuery(rawPath string, params url.Values) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return BuildPath(RootPath, params)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return BuildPath(trimmed, params)
	}
	merged := parsed.Query()
	for key, vals := range params {
		k := strings.TrimSpace(key)
		if k == "" {
			continue
		}
		nonEmpty := make([]string, 0, len(vals))
		for _, val := range vals {
			if v := strings.TrimSpace(val); v != "" {
				nonEmpty = append(nonEmpty, v)
			}
		}
		if len(nonEmpty) > 0 {
			merged[k] = nonEmpty
		}
	}
	parsed.RawQuery = merged.Encode()
	return parsed.String()
}

// AppendReturnTo attaches a sanitized non-root return_to query parameter onto rawPath when present,
// rejecting any path matching blockedPrefixes.
func AppendReturnTo(rawPath, returnTo string, blockedPrefixes ...string) string {
	params := url.Values{}
	SetOptionalReturnTo(params, returnTo, blockedPrefixes...)
	if len(params) == 0 {
		return strings.TrimSpace(rawPath)
	}
	return AppendQuery(rawPath, params)
}

// SetOptionalReturnTo writes a sanitized non-root return_to entry into params when rawReturnTo is safe and non-root,
// rejecting any path matching blockedPrefixes.
func SetOptionalReturnTo(params url.Values, rawReturnTo string, blockedPrefixes ...string) {
	if params == nil || strings.TrimSpace(rawReturnTo) == "" {
		return
	}
	if safe := SanitizeRelativePath(rawReturnTo, blockedPrefixes...); safe != RootPath {
		params.Set(ParamReturnTo, safe)
	}
}

// JoinUniqueNonEmpty trims, deduplicates, and joins non-empty items with sep while preserving first-seen order.
func JoinUniqueNonEmpty(items []string, sep string) string {
	cleaned := make([]string, 0, len(items))
	for _, item := range items {
		if v := strings.TrimSpace(item); v != "" && !slices.Contains(cleaned, v) {
			cleaned = append(cleaned, v)
		}
	}
	return strings.Join(cleaned, sep)
}
