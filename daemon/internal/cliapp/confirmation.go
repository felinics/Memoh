package cliapp

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/felinics/memoh/v2/cli/clikit"
)

const (
	existingKindPending    replacementExistingKind = "pending"
	existingKindRegistered replacementExistingKind = "registered"
	existingKindOrphan     replacementExistingKind = "orphan"

	confirmationScopePersonal         = "personal"
	confirmationScopeTeam             = "team"
	confirmationUnknown               = "unknown"
	maxConfirmationLineBytes          = 64
	maxConfirmationDrainBytes         = 4096
	confirmationPromptLine            = "Replace the local registration? [y/N]: "
	confirmationNonInteractiveMessage = "interactive controlling terminal is required to confirm replacing an existing registration"
)

// ErrReplacementDeclined is returned when the user declines, presses Enter,
// sends EOF, interrupts, or cancels confirmation.
var (
	ErrReplacementDeclined   = errors.New("replacement cancelled")
	errNoControllingTerminal = errors.New("no interactive controlling terminal")
	errConfirmationOverflow  = errors.New("response too long")
)

type replacementExistingKind string

type replacementSummary struct {
	Kind                 replacementExistingKind
	CurrentWorkspace     string
	CurrentServer        string
	CurrentConnector     string
	CurrentWorkdir       string
	CurrentHosting       string
	CurrentLegacyNoFiles bool
	CurrentOrphanCount   int
	CurrentVaultStore    string
	PriorPendingAttempt  string
	NewScope             string
	NewServer            string
	NewConnector         string
	NewWorkdir           string
	NewHosting           string
}

// formatReplacementPrompt renders a non-secret confirmation prompt showing
// current local state, new registration target, and replacement impact.
func formatReplacementPrompt(s replacementSummary) string {
	var b strings.Builder
	writeExistingSummary(&b, s)
	b.WriteByte('\n')
	writeNewTargetSummary(&b, s)
	b.WriteByte('\n')
	writeReplacementImpact(&b, s)
	b.WriteByte('\n')
	b.WriteString(confirmationPromptLine)
	return b.String()
}

// parseConfirmationAnswer returns true only for exact ASCII "y" or "yes"
// (case-insensitive) after trimming one optional trailing CR/LF and surrounding
// ASCII spaces.
func parseConfirmationAnswer(line string) bool {
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	line = strings.Trim(line, " ")
	switch len(line) {
	case 1:
		return line[0] == 'y' || line[0] == 'Y'
	case 3:
		return (line[0] == 'y' || line[0] == 'Y') &&
			(line[1] == 'e' || line[1] == 'E') &&
			(line[2] == 's' || line[2] == 'S')
	default:
		return false
	}
}

func nonInteractiveConfirmationError() error {
	return clikit.Configf(confirmationNonInteractiveMessage)
}

func writeExistingSummary(b *strings.Builder, s replacementSummary) {
	switch s.Kind {
	case existingKindPending:
		b.WriteString("Existing local registration detected:\n")
		b.WriteString("  Status:        previous redemption outcome unknown (pending)\n")
		fmt.Fprintf(b, "  API server:    %s\n", sanitizeConfirmationField(s.CurrentServer, confirmationUnknown))
		fmt.Fprintf(b, "  Connector:     %s\n", sanitizeConfirmationField(s.CurrentConnector, confirmationUnknown))
		fmt.Fprintf(b, "  Folder:        %s\n", sanitizeConfirmationField(s.CurrentWorkdir, confirmationUnknown))
		if s.CurrentHosting != "" {
			fmt.Fprintf(b, "  Hosting:       %s\n", sanitizeConfirmationField(s.CurrentHosting, confirmationUnknown))
		}
	case existingKindRegistered:
		b.WriteString("Existing local registration detected:\n")
		fmt.Fprintf(b, "  Status:        registered %s\n", sanitizeConfirmationField(s.CurrentWorkspace, confirmationUnknown))
		b.WriteString("  Scope:         unknown\n")
		fmt.Fprintf(b, "  API server:    %s\n", sanitizeConfirmationField(s.CurrentServer, confirmationUnknown))
		fmt.Fprintf(b, "  Connector:     %s\n", sanitizeConfirmationField(s.CurrentConnector, confirmationUnknown))
		fmt.Fprintf(b, "  Folder:        %s\n", sanitizeConfirmationField(s.CurrentWorkdir, confirmationUnknown))
		fmt.Fprintf(b, "  Hosting:       %s\n", sanitizeConfirmationField(s.CurrentHosting, confirmationUnknown))
		if s.CurrentLegacyNoFiles {
			b.WriteString("  Note:          previous registration disabled file access; the new registration will enable file access\n")
		}
	case existingKindOrphan:
		b.WriteString("Existing local credentials detected:\n")
		fmt.Fprintf(b, "  Status:        %s\n", formatOrphanStatus(s))
		b.WriteString("  Details:       original targets unknown; unmatched credentials will be retained\n")
	default:
		b.WriteString("Existing local registration detected:\n")
		b.WriteString("  Status:        unknown\n")
	}
	if s.PriorPendingAttempt != "" {
		fmt.Fprintf(b, "  Prior attempt: %s\n", sanitizeConfirmationField(s.PriorPendingAttempt, confirmationUnknown))
	}
}

func formatOrphanStatus(s replacementSummary) string {
	storeName := sanitizeConfirmationField(s.CurrentVaultStore, "unknown credential store")
	switch {
	case s.CurrentOrphanCount == 1:
		return "1 saved credential in " + storeName
	case s.CurrentOrphanCount > 1:
		return fmt.Sprintf("%d saved credentials in %s", s.CurrentOrphanCount, storeName)
	default:
		return "saved credentials in " + storeName
	}
}

func writeNewTargetSummary(b *strings.Builder, s replacementSummary) {
	b.WriteString("New registration target:\n")
	fmt.Fprintf(b, "  Scope:         %s\n", replacementScopeLabel(s.NewScope))
	fmt.Fprintf(b, "  API server:    %s\n", sanitizeConfirmationField(s.NewServer, confirmationUnknown))
	fmt.Fprintf(b, "  Connector:     %s\n", sanitizeConfirmationField(s.NewConnector, confirmationUnknown))
	fmt.Fprintf(b, "  Folder:        %s\n", sanitizeConfirmationField(s.NewWorkdir, confirmationUnknown))
	fmt.Fprintf(b, "  Hosting:       %s\n", sanitizeConfirmationField(s.NewHosting, confirmationUnknown))
}

func writeReplacementImpact(b *strings.Builder, s replacementSummary) {
	b.WriteString("Impact:\n")
	b.WriteString("  - A new workspace will be created. File access will be enabled.\n")
	if shouldWarnRunningWork(s) {
		b.WriteString("  - Running work may be interrupted when the old service stops.\n")
	}
	b.WriteString("  - This does not revoke the old machine credential on the server.\n")
	if replacementScopeLabel(s.NewScope) == confirmationScopeTeam {
		b.WriteString("  - Active team members can run commands as your local account. Commands are not sandboxed and can access files outside the selected folder.\n")
		return
	}
	b.WriteString("  - Commands are not sandboxed and can access files outside the selected folder.\n")
}

func shouldWarnRunningWork(s replacementSummary) bool {
	if s.Kind == existingKindRegistered {
		return true
	}
	hosting := strings.TrimSpace(s.CurrentHosting)
	return hosting != "" && !strings.EqualFold(hosting, "none")
}

func replacementScopeLabel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case confirmationScopePersonal, "user":
		return confirmationScopePersonal
	case confirmationScopeTeam, "tenant":
		return confirmationScopeTeam
	default:
		return sanitizeConfirmationField(raw, confirmationUnknown)
	}
}

func sanitizeConfirmationField(raw, fallback string) string {
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	if containsConfirmationSecret(raw) || displayValue(raw) != raw || strings.IndexFunc(raw, isUnsafeTerminalRune) >= 0 {
		return "[hidden]"
	}
	return raw
}

func containsConfirmationSecret(s string) bool {
	if containsSecretMaterial(s) {
		return true
	}
	lower := strings.ToLower(s)
	return strings.Contains(lower, "mc_pat_") ||
		strings.Contains(lower, "mc_tk_") ||
		strings.Contains(lower, "mc_ng_") ||
		strings.Contains(lower, "mc_nta_") ||
		strings.Contains(lower, "mc_ntc_") ||
		strings.Contains(lower, "mc_ntl_")
}

func isUnsafeTerminalRune(r rune) bool {
	return !unicode.IsPrint(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}
