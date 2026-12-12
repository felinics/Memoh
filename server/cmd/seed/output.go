package main

import (
	"fmt"
	"io"
	"uuid"

	"github.com/felinics/memoh/v2/server/cmd/seed/seedlib"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
)

type seedCounts = seedlib.CoreCounts

type seedURLs struct {
	PublicAPI   string `json:"public_api"`
	InternalRPC string `json:"internal_rpc,omitzero"`
	Pprof       string `json:"pprof,omitzero"`
	Mailpit     string `json:"mailpit"`
	S3Console   string `json:"s3_console"`
	MockOIDC    string `json:"mock_oidc"`
	Grafana     string `json:"grafana"`
}

type seedCredentials struct {
	CustomerSessionCookie string `json:"customer_session_cookie"`
	CustomerSessionToken  string `json:"customer_session_token"`
	PersonalAccessToken   string `json:"personal_access_token"`
	TeamAPIKey            string `json:"team_api_key"`
}

type seedReport struct {
	Spec              seedlib.CoreSpec         `json:"spec"`
	Profile           string                   `json:"profile"`
	Env               string                   `json:"env"`
	FounderUserID     string                   `json:"founder_user_id"`
	FounderUserUUID   uuid.UUID                `json:"founder_user_uuid"`
	FounderEmail      string                   `json:"founder_email"`
	DevTeamID         string                   `json:"dev_team_id"`
	DevTeamUUID       uuid.UUID                `json:"dev_team_uuid"`
	DevTeamSlug       string                   `json:"dev_team_slug"`
	CredentialEnv     string                   `json:"credential_env"`
	Customers         []seedlib.SeededCustomer `json:"customers"`
	JITCustomerEmail  string                   `json:"jit_customer_email,omitzero"`
	OIDCConfigPath    string                   `json:"oidc_config_path,omitzero"`
	OIDCConfigChanged bool                     `json:"oidc_config_changed,omitzero"`
	URLs              seedURLs                 `json:"urls"`
	Credentials       seedCredentials          `json:"credentials"`
	Counts            seedCounts               `json:"counts"`
}

func writeCheatSheet(w io.Writer, report seedReport) error {
	headerLines := buildHeaderLines(report)
	customerLines := buildCustomerLines(report)
	identityLines := []string{
		fmt.Sprintf("Founder User:  %s  (%s / %s)", report.FounderEmail, report.FounderUserID, report.FounderUserUUID),
		fmt.Sprintf("Primary Team:  %s  (%s / %s)", report.DevTeamSlug, report.DevTeamID, report.DevTeamUUID),
		fmt.Sprintf("Totals:        users=%d teams=%d memberships=%d keys=%d pats=%d events=%d inbox=%d",
			report.Counts.Users, report.Counts.Teams, report.Counts.Memberships,
			report.Counts.TeamAPIKeys, report.Counts.PATs, report.Counts.SecurityEvents, report.Counts.InboxItems),
	}
	credLines := []string{
		"Customer Cookie (HTTP):  Cookie: " + report.Credentials.CustomerSessionCookie,
		"Personal Access Token:   Authorization: Bearer " + report.Credentials.PersonalAccessToken,
		"Team API Key:            Authorization: Bearer " + report.Credentials.TeamAPIKey,
		"Team Header:             X-Memoh-Team-ID: " + report.DevTeamID,
	}

	return seedlib.WriteCheatSheet(w, seedlib.CheatSheetSpec{
		Title:  "=== Memoh OSS Dev Seed Cheat Sheet ===",
		Footer: "======================================",
		Sections: []seedlib.CheatSheetSection{
			{Lines: headerLines},
			{
				Header: "--- Customer Accounts (Mock OIDC password: " + seedlib.DefaultDevPassword + ") ---",
				Lines:  customerLines,
			},
			{
				Header: "--- Primary Identities & Volumes ---",
				Lines:  identityLines,
			},
			{
				Header: "--- Browser / Interactive Login ---",
				Lines: []string{
					"Customer Login:  founder@dev.memoh.ai via Email OTP (check Mailpit UI) or Mock OIDC (" + seedlib.DefaultDevPassword + ")",
				},
			},
			{
				Header: "--- Real DB-Hashed Dev Credentials (Primary Owner #1) ---",
				Lines:  credLines,
			},
		},
	})
}

func buildHeaderLines(report seedReport) []string {
	specSummary := fmt.Sprintf("%s (env=%s, seed=%s, scale=%d)", report.Profile, report.Env, report.Spec.Seed, report.Spec.Scale)
	if report.Spec.At != "" {
		specSummary = fmt.Sprintf("%s (env=%s, seed=%s, scale=%d, at=%s)", report.Profile, report.Env, report.Spec.Seed, report.Spec.Scale, report.Spec.At)
	}
	lines := []string{
		"Profile:       " + specSummary,
		"Public API:    " + report.URLs.PublicAPI,
	}
	if report.URLs.InternalRPC != "" {
		lines = append(lines, "Internal RPC:  "+report.URLs.InternalRPC)
	}
	if report.URLs.Pprof != "" {
		lines = append(lines, "Pprof:         "+report.URLs.Pprof)
	}
	lines = append(lines,
		"Mailpit UI:    "+report.URLs.Mailpit,
		"S3 Console:    "+report.URLs.S3Console,
		"Mock OIDC:     "+report.URLs.MockOIDC,
		"Grafana LGTM:  "+report.URLs.Grafana+" (with obs profile)",
	)
	if report.OIDCConfigPath != "" {
		status := "unchanged"
		if report.OIDCConfigChanged {
			status = "updated"
		}
		lines = append(lines, fmt.Sprintf("Dex Config:    %s (%s)", report.OIDCConfigPath, status))
	}
	return lines
}

func buildCustomerLines(report seedReport) []string {
	byRole := map[string][]string{}
	for _, c := range report.Customers {
		byRole[c.Role] = append(byRole[c.Role], c.Email)
	}
	var lines []string
	for _, role := range []string{string(iampub.RoleOwner), string(iampub.RoleAdmin), string(iampub.RoleMember)} {
		if line := seedlib.FormatRoleEmailSummary(role, byRole[role]); line != "" {
			lines = append(lines, line)
		}
	}
	if report.JITCustomerEmail != "" {
		lines = append(lines, fmt.Sprintf("%-14s %s (unseeded in DB; tests fresh OIDC JIT signup)", "JIT OIDC:", report.JITCustomerEmail))
	}
	return lines
}
