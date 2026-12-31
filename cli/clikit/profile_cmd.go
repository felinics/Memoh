package clikit

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	profileHintList     = "run \"profile list\" to inspect configured profiles"
	profileKeyName      = "name"
	profileKeyCurrent   = "current"
	profileKeyServer    = "server"
	profileKeySubject   = "subject"
	profileKeyTenantID  = "tenant_id"
	profileKeyHasToken  = "has_token"
	profileKeyTokenID   = "token_id"
	profileKeyExpiresAt = "expires_at"
	profileKeyConfig    = "config"
)

// ProfileCommandOptions configures the reusable profile management command group created by
// NewProfileCommand.
type ProfileCommandOptions struct {
	// Store opens the multi-profile credential store for the current invocation.
	Store func(inv *Invocation) (*Store, error)
	// ProfileName optionally resolves an explicit profile name override from flags or environment.
	ProfileName func(inv *Invocation) string
}

// ProfileSummary is a redacted, JSON-safe snapshot of a stored profile. Plaintext credentials
// are never included; HasToken indicates whether a credential is stored.
type ProfileSummary struct {
	// Name is the profile name.
	Name string `json:"name"`
	// Current reports whether this profile is currently active.
	Current bool `json:"current"`
	// Server is the configured server origin.
	Server string `json:"server,omitempty"`
	// Subject is the display label for the signed-in principal.
	Subject string `json:"subject,omitempty"`
	// TenantID is the selected tenant identifier, when set.
	TenantID string `json:"tenant_id,omitempty"`
	// HasToken reports whether a bearer credential is stored on this profile.
	HasToken bool `json:"has_token"`
	// TokenID identifies the stored credential server-side, when known.
	TokenID string `json:"token_id,omitempty"`
	// ExpiresAt is the stored credential expiry timestamp, when known.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Extra holds application-specific profile metadata when included by detail commands.
	Extra map[string]string `json:"extra,omitempty"`
}

// ProfileListResult is the typed JSON payload returned by `profile list`.
type ProfileListResult struct {
	// CurrentProfile is the active profile name.
	CurrentProfile string `json:"current_profile"`
	// Config is the configuration file path.
	Config string `json:"config"`
	// Items lists every stored profile sorted by name.
	Items []ProfileSummary `json:"items"`
}

// ProfileCurrentResult is the typed JSON payload returned by `profile current`.
type ProfileCurrentResult struct {
	// Profile is the active profile name.
	Profile string `json:"profile"`
	// Configured reports whether the active profile exists in the store.
	Configured bool `json:"configured"`
	// Server is the configured server origin, when present.
	Server string `json:"server,omitempty"`
	// Subject is the display label for the signed-in principal, when present.
	Subject string `json:"subject,omitempty"`
	// TenantID is the selected tenant identifier, when present.
	TenantID string `json:"tenant_id,omitempty"`
	// HasToken reports whether a bearer credential is stored on the active profile.
	HasToken bool `json:"has_token"`
	// TokenID identifies the stored credential server-side, when known.
	TokenID string `json:"token_id,omitempty"`
	// ExpiresAt is the stored credential expiry timestamp, when known.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Config is the configuration file path.
	Config string `json:"config"`
}

// ProfileDeleteResult is the typed JSON payload returned by `profile delete`.
type ProfileDeleteResult struct {
	// Deleted is the name of the removed profile.
	Deleted string `json:"deleted"`
	// CurrentProfile is the effective active profile name after deletion.
	CurrentProfile string `json:"current_profile"`
	// Config is the configuration file path.
	Config string `json:"config"`
}

// NewProfileCommand constructs a reusable `profile` command group with `list`, `current`,
// `show`, `use`, and `delete` (alias `rm`) subcommands. None of the subcommands ever emit
// plaintext stored tokens.
func NewProfileCommand(opts ProfileCommandOptions) *Command {
	cmd := &Command{
		Name:      "profile",
		Short:     "Inspect and switch stored connection profiles",
		LocalOnly: true,
	}
	cmd.Add(
		profileListCommand(opts),
		profileCurrentCommand(opts),
		profileShowCommand(opts),
		profileUseCommand(opts),
		profileDeleteCommand(opts),
	)
	return cmd
}

func profileListCommand(opts ProfileCommandOptions) *Command {
	return &Command{
		Name:        "list",
		Short:       "List configured profiles",
		Annotations: Annotations{ReadOnly: true, Idempotent: true},
		Run: func(_ context.Context, inv *Invocation) error {
			store, cfg, err := loadProfileStore(opts, inv)
			if err != nil {
				return err
			}
			active := resolveEffectiveProfile(opts, inv, cfg)
			names := cfg.ProfileNames()
			items := make([]ProfileSummary, 0, len(names))
			hasTenantID := false
			for _, name := range names {
				p := cfg.Profiles[name]
				if p == nil {
					continue
				}
				summary := buildProfileSummary(name, active, p, false)
				if summary.TenantID != "" {
					hasTenantID = true
				}
				items = append(items, summary)
			}
			data := ProfileListResult{
				CurrentProfile: active,
				Config:         store.Path,
				Items:          items,
			}
			return inv.Print(Result{Data: data, View: buildProfileListTable(items, hasTenantID)})
		},
	}
}

func profileCurrentCommand(opts ProfileCommandOptions) *Command {
	return &Command{
		Name:        profileKeyCurrent,
		Short:       "Show the active profile summary",
		Annotations: Annotations{ReadOnly: true, Idempotent: true},
		Run: func(_ context.Context, inv *Invocation) error {
			store, cfg, err := loadProfileStore(opts, inv)
			if err != nil {
				return err
			}
			active := resolveEffectiveProfile(opts, inv, cfg)
			p, configured := cfg.LookupProfile(active)
			res := ProfileCurrentResult{
				Profile:    active,
				Configured: configured,
				Config:     store.Path,
			}
			if configured {
				res.Server = p.Server
				res.Subject = p.Subject
				res.TenantID = p.TenantID
				res.HasToken = strings.TrimSpace(p.Token) != ""
				res.TokenID = p.TokenID
				res.ExpiresAt = p.ExpiresAt
			}
			return inv.Print(Result{Data: res, View: buildProfileCurrentFields(res)})
		},
	}
}

func profileShowCommand(opts ProfileCommandOptions) *Command {
	return &Command{
		Name:        "show",
		Short:       "Show redacted details for a profile",
		Annotations: Annotations{ReadOnly: true, Idempotent: true},
		Args: []ArgSpec{
			{
				Name:        profileKeyName,
				Description: "Profile name (defaults to the active profile)",
			},
		},
		Run: func(_ context.Context, inv *Invocation) error {
			_, cfg, err := loadProfileStore(opts, inv)
			if err != nil {
				return err
			}
			active := resolveEffectiveProfile(opts, inv, cfg)
			target := active
			if len(inv.Args) > 0 {
				target = strings.TrimSpace(inv.Args[0])
			}
			p, ok := lookupExactProfile(cfg, target)
			if !ok {
				return ConfigWithHint(fmt.Sprintf("profile %q not found", target), profileHintList)
			}
			summary := buildProfileSummary(target, active, p, true)
			return inv.Print(Result{Data: summary, View: buildProfileSummaryFields(summary)})
		},
	}
}

func profileUseCommand(opts ProfileCommandOptions) *Command {
	return &Command{
		Name:        "use",
		Short:       "Switch the active default profile",
		Annotations: Annotations{Idempotent: true},
		Args: []ArgSpec{
			{
				Name:        profileKeyName,
				Description: "Profile name to activate",
				Required:    true,
			},
		},
		Run: func(_ context.Context, inv *Invocation) error {
			store, err := openProfileStore(opts, inv)
			if err != nil {
				return err
			}
			target := strings.TrimSpace(inv.Args[0])
			var summary ProfileSummary
			if err := store.Update(func(cfg *Config) error {
				p, ok := lookupExactProfile(cfg, target)
				if !ok {
					return ConfigWithHint(fmt.Sprintf("profile %q not found", target), profileHintList)
				}
				cfg.CurrentProfile = target
				summary = buildProfileSummary(target, target, p, false)
				return nil
			}); err != nil {
				return err
			}
			return inv.Print(Result{Data: summary, View: buildProfileSummaryFields(summary)})
		},
	}
}

func profileDeleteCommand(opts ProfileCommandOptions) *Command {
	return &Command{
		Name:        "delete",
		Aliases:     []string{"rm"},
		Short:       "Delete a stored profile",
		Annotations: Annotations{Destructive: true},
		Args: []ArgSpec{
			{
				Name:        profileKeyName,
				Description: "Profile name to remove",
				Required:    true,
			},
		},
		Run: func(_ context.Context, inv *Invocation) error {
			store, err := openProfileStore(opts, inv)
			if err != nil {
				return err
			}
			target := strings.TrimSpace(inv.Args[0])
			var nextCurrent string
			if err := store.Update(func(cfg *Config) error {
				if _, ok := lookupExactProfile(cfg, target); !ok {
					return ConfigWithHint(fmt.Sprintf("profile %q not found", target), profileHintList)
				}
				cfg.DeleteProfile(target)
				nextCurrent = cfg.ResolveName("")
				return nil
			}); err != nil {
				return err
			}
			res := ProfileDeleteResult{
				Deleted:        target,
				CurrentProfile: nextCurrent,
				Config:         store.Path,
			}
			view := Fields{
				{Key: "deleted", Value: res.Deleted},
				{Key: "current_profile", Value: res.CurrentProfile},
				{Key: profileKeyConfig, Value: res.Config},
			}
			return inv.Print(Result{Data: res, View: view})
		},
	}
}

func openProfileStore(opts ProfileCommandOptions, inv *Invocation) (*Store, error) {
	if opts.Store == nil {
		return nil, Configf("profile store is not configured")
	}
	return opts.Store(inv)
}

func loadProfileStore(opts ProfileCommandOptions, inv *Invocation) (*Store, *Config, error) {
	store, err := openProfileStore(opts, inv)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := store.Load()
	if err != nil {
		return nil, nil, err
	}
	return store, cfg, nil
}

func resolveEffectiveProfile(opts ProfileCommandOptions, inv *Invocation, cfg *Config) string {
	explicit := ""
	if opts.ProfileName != nil {
		explicit = strings.TrimSpace(opts.ProfileName(inv))
	}
	return cfg.ResolveName(explicit)
}

func lookupExactProfile(cfg *Config, name string) (*Profile, bool) {
	if cfg == nil || cfg.Profiles == nil || name == "" {
		return nil, false
	}
	p, ok := cfg.Profiles[name]
	return p, ok && p != nil
}

func buildProfileSummary(name, active string, p *Profile, includeExtra bool) ProfileSummary {
	summary := ProfileSummary{
		Name:      name,
		Current:   name == active,
		Server:    p.Server,
		Subject:   p.Subject,
		TenantID:  p.TenantID,
		HasToken:  strings.TrimSpace(p.Token) != "",
		TokenID:   p.TokenID,
		ExpiresAt: p.ExpiresAt,
	}
	if includeExtra && len(p.Extra) > 0 {
		summary.Extra = maps.Clone(p.Extra)
	}
	return summary
}

func buildProfileListTable(items []ProfileSummary, hasTenantID bool) *Table {
	cols := []string{profileKeyName, profileKeyCurrent, profileKeyServer, profileKeySubject}
	if hasTenantID {
		cols = append(cols, profileKeyTenantID)
	}
	cols = append(cols, profileKeyHasToken, profileKeyTokenID, profileKeyExpiresAt)
	rows := make([][]string, 0, len(items))
	for _, it := range items {
		row := []string{
			it.Name,
			strconv.FormatBool(it.Current),
			it.Server,
			it.Subject,
		}
		if hasTenantID {
			row = append(row, it.TenantID)
		}
		row = append(row,
			strconv.FormatBool(it.HasToken),
			it.TokenID,
			formatOptionalTime(it.ExpiresAt),
		)
		rows = append(rows, row)
	}
	return &Table{Columns: cols, Rows: rows}
}

func buildProfileCurrentFields(res ProfileCurrentResult) Fields {
	fields := Fields{
		{Key: "profile", Value: res.Profile},
		{Key: "configured", Value: strconv.FormatBool(res.Configured)},
	}
	if res.Server != "" {
		fields = append(fields, Field{Key: profileKeyServer, Value: res.Server})
	}
	if res.Subject != "" {
		fields = append(fields, Field{Key: profileKeySubject, Value: res.Subject})
	}
	if res.TenantID != "" {
		fields = append(fields, Field{Key: profileKeyTenantID, Value: res.TenantID})
	}
	fields = append(fields, Field{Key: profileKeyHasToken, Value: strconv.FormatBool(res.HasToken)})
	if res.TokenID != "" {
		fields = append(fields, Field{Key: profileKeyTokenID, Value: res.TokenID})
	}
	if !res.ExpiresAt.IsZero() {
		fields = append(fields, Field{Key: profileKeyExpiresAt, Value: formatOptionalTime(res.ExpiresAt)})
	}
	fields = append(fields, Field{Key: profileKeyConfig, Value: res.Config})
	return fields
}

func buildProfileSummaryFields(s ProfileSummary) Fields {
	fields := Fields{
		{Key: profileKeyName, Value: s.Name},
		{Key: profileKeyCurrent, Value: strconv.FormatBool(s.Current)},
		{Key: profileKeyServer, Value: s.Server},
		{Key: profileKeySubject, Value: s.Subject},
	}
	if s.TenantID != "" {
		fields = append(fields, Field{Key: profileKeyTenantID, Value: s.TenantID})
	}
	fields = append(fields, Field{Key: profileKeyHasToken, Value: strconv.FormatBool(s.HasToken)})
	if s.TokenID != "" {
		fields = append(fields, Field{Key: profileKeyTokenID, Value: s.TokenID})
	}
	if !s.ExpiresAt.IsZero() {
		fields = append(fields, Field{Key: profileKeyExpiresAt, Value: formatOptionalTime(s.ExpiresAt)})
	}
	for _, k := range slices.Sorted(maps.Keys(s.Extra)) {
		fields = append(fields, Field{Key: "extra." + k, Value: s.Extra[k]})
	}
	return fields
}

func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
