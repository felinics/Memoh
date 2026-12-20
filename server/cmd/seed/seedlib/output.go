package seedlib

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"
)

const defaultInlineEmailLimit = 6

// CoreCounts holds the shared OSS fixture row counts embedded in seed reports.
type CoreCounts struct {
	// Users is the number of seeded IAM users.
	Users int `json:"users"`
	// Tenants is the number of seeded IAM tenants.
	Tenants int `json:"tenants"`
	// Memberships is the number of seeded tenant membership rows.
	Memberships int `json:"memberships"`
	// Sessions is the number of seeded customer sessions.
	Sessions int `json:"sessions"`
	// OAuthIdentities is the number of seeded OIDC external identity links.
	OAuthIdentities int `json:"oauth_identities"`
	// Invitations is the number of seeded tenant invitations.
	Invitations int `json:"invitations"`
	// TenantAPIKeys is the number of seeded tenant API keys.
	TenantAPIKeys int `json:"tenant_api_keys"`
	// PATs is the number of seeded personal access tokens.
	PATs int `json:"personal_access_tokens"`
	// SecurityEvents is the number of seeded IAM security events.
	SecurityEvents int `json:"auth_security_events"`
	// LocalPasswords is the number of seeded customer local password credentials.
	LocalPasswords int `json:"local_passwords"`
	// TOTPFactors is the number of seeded verified customer TOTP factors.
	TOTPFactors int `json:"totp_factors"`
	// RecoveryCodes is the number of seeded customer MFA recovery codes.
	RecoveryCodes int `json:"recovery_codes"`
	// InboxItems is the number of seeded notification inbox items.
	InboxItems int `json:"inbox_items"`
	// Preferences is the number of seeded 4NF notification preference rows.
	Preferences int `json:"preferences"`
}

// CheatSheetSection groups a header title and pre-formatted lines for human-readable seed output.
type CheatSheetSection struct {
	// Header is the optional section heading (written with a leading blank line when non-empty).
	Header string
	// Lines holds the section lines written verbatim with trailing newlines.
	Lines []string
}

// CheatSheetSpec defines the banner, sections, and closing rule of a seed cheat sheet.
type CheatSheetSpec struct {
	// Title is the opening banner line.
	Title string
	// Sections holds ordered sections rendered after Title.
	Sections []CheatSheetSection
	// Footer is the closing separator line.
	Footer string
}

// NewCoreCounts builds CoreCounts from IAM and Notifications seeding summaries.
func NewCoreCounts(iamRes IAMSummary, notifRes NotificationsSummary) CoreCounts {
	return CoreCounts{
		Users:           iamRes.Users,
		Tenants:         iamRes.Tenants,
		Memberships:     iamRes.Memberships,
		Sessions:        iamRes.Sessions,
		OAuthIdentities: iamRes.OAuthIdentities,
		Invitations:     iamRes.Invitations,
		TenantAPIKeys:   iamRes.TenantAPIKeys,
		PATs:            iamRes.PATs,
		SecurityEvents:  iamRes.SecurityEvents,
		LocalPasswords:  iamRes.LocalPasswords,
		TOTPFactors:     iamRes.TOTPFactors,
		RecoveryCodes:   iamRes.RecoveryCodes,
		InboxItems:      notifRes.InboxItems,
		Preferences:     notifRes.Preferences,
	}
}

// FormatRoleEmailSummary formats a compact cheat-sheet line grouping accounts under one role.
func FormatRoleEmailSummary(roleLabel string, emails []string) string {
	if len(emails) == 0 {
		return ""
	}
	prefix := fmt.Sprintf("%-14s", fmt.Sprintf("%s (x%d):", roleLabel, len(emails)))
	if len(emails) <= defaultInlineEmailLimit {
		return prefix + " " + strings.Join(emails, ", ")
	}
	shown := strings.Join(emails[:defaultInlineEmailLimit], ", ")
	return fmt.Sprintf("%s %s, ... (+%d more)", prefix, shown, len(emails)-defaultInlineEmailLimit)
}

// WriteJSONReport marshals report as indented JSON followed by a trailing newline.
func WriteJSONReport(w io.Writer, report any) error {
	raw, err := json.Marshal(report, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("marshal seed json report: %w", err)
	}
	_, err = fmt.Fprintf(w, "%s\n", raw)
	return err
}

// WriteCheatSheet formats and writes a human-readable seed credential cheat sheet.
func WriteCheatSheet(w io.Writer, spec CheatSheetSpec) error {
	var sb strings.Builder
	sb.WriteByte('\n')
	sb.WriteString(spec.Title)
	sb.WriteByte('\n')
	for _, sec := range spec.Sections {
		if len(sec.Lines) == 0 {
			continue
		}
		if sec.Header != "" {
			sb.WriteByte('\n')
			sb.WriteString(sec.Header)
			sb.WriteByte('\n')
		}
		for _, line := range sec.Lines {
			sb.WriteString(line)
			sb.WriteByte('\n')
		}
	}
	sb.WriteString(spec.Footer)
	sb.WriteByte('\n')
	_, err := io.WriteString(w, sb.String())
	return err
}
