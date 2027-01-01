package cliapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli"
)

const (
	existingKindPending    replacementExistingKind = "pending"
	existingKindRegistered replacementExistingKind = "registered"
	existingKindOrphan     replacementExistingKind = "orphan"

	confirmationScopePersonal         = "personal"
	confirmationScopeTeam             = "team"
	confirmationUnknown               = "unknown"
	maxConfirmationAttempts           = 3
	maxConfirmationDrainBytes         = 4096
	replacementPromptQuestion         = "Replace the local registration?"
	confirmationPromptLine            = replacementPromptQuestion + " [Y/n]: "
	confirmationNonInteractiveMessage = "interactive controlling terminal is required to confirm replacing an existing registration"
	confirmationRetryNotice           = "\r\nPlease enter y or n and press Enter.\r\n"
	confirmationPreInputLineMsg       = "Input received before the prompt was ignored. Please answer again.\r\n"
	confirmationPreInputPartMsg       = "Input arrived before the prompt. Press Enter to discard it.\r\n"
	confirmationEraseSeq              = "\b \b"
)

const (
	answerInvalid confirmationAnswer = iota
	answerYes
	answerNo
)

const (
	confirmPending confirmationDecision = iota
	confirmAccepted
	confirmDeclined
)

const (
	escNone confirmationEscState = iota
	escSeen
	escCSI
	escSS3
)

// ErrReplacementDeclined is returned only when the user explicitly declines
// replacement confirmation (for example by entering "n"/"no", or pressing Enter
// on a default-no prompt).
var (
	ErrReplacementDeclined   = errors.New("replacement cancelled")
	errNoControllingTerminal = errors.New("no interactive controlling terminal")
	errTTYIO                 = errors.New("controlling terminal I/O failed")
)

type (
	replacementExistingKind string
	confirmationAnswer      uint8
	confirmationDecision    uint8
	confirmationEscState    uint8
)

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

// confirmationPrompt couples sanitized multi-line prompt text with the exact
// yes/no default so rendered "[Y/n]: " / "[y/N]: " hints cannot diverge from
// Enter handling. Its zero value defaults to no (fail-closed).
type confirmationPrompt struct {
	Body       string
	Question   string
	DefaultYes bool
}

type editorStep struct {
	decision   confirmationDecision
	retry      bool
	eraseCount int
	err        error
}

// confirmationEditor is a fixed-memory, secret-free line editor shared by the
// POSIX and Windows controlling-terminal confirmation paths.
type confirmationEditor struct {
	prompt      confirmationPrompt
	prefix      [3]byte
	prefixLen   int
	shown       [3]byte
	shownLen    int
	invalid     bool
	inPaste     bool
	escState    confirmationEscState
	csiBuf      [16]byte
	csiLen      int
	csiOverflow bool
	pendingCR   bool
	lineBytes   int
	attempt     int
}

func (p confirmationPrompt) questionLine() string {
	if p.DefaultYes {
		return p.Question + " [Y/n]: "
	}
	return p.Question + " [y/N]: "
}

func (p confirmationPrompt) fullText() string {
	if p.Body == "" {
		return p.questionLine()
	}
	return p.Body + p.questionLine()
}

func newConfirmationEditor(prompt confirmationPrompt) confirmationEditor {
	return confirmationEditor{prompt: prompt}
}

func (e *confirmationEditor) setPendingCR() {
	e.pendingCR = true
}

func (e *confirmationEditor) resetMemory() {
	clear(e.prefix[:])
	clear(e.shown[:])
	clear(e.csiBuf[:])
	e.prefixLen = 0
	e.shownLen = 0
	e.csiLen = 0
}

// feed consumes a single raw input byte without ever retaining arbitrary user text.
func (e *confirmationEditor) feed(b byte) editorStep {
	if b == 0x03 {
		return editorStep{err: context.Canceled}
	}
	if b == 0x04 {
		return editorStep{err: io.EOF}
	}
	if e.pendingCR {
		e.pendingCR = false
		if b == '\n' {
			return editorStep{}
		}
	}
	if consumed, step := e.feedEscapeOrPaste(b); consumed {
		return step
	}
	if b == '\r' || b == '\n' {
		if b == '\r' {
			e.pendingCR = true
		}
		return e.submitLine()
	}
	if e.exceededLineLimit() {
		return editorStep{err: memohcli.ErrConfirmationInvalidInput}
	}
	return e.feedLineByte(b)
}

func (e *confirmationEditor) feedEscapeOrPaste(b byte) (bool, editorStep) {
	if e.escState != escNone && e.feedEscape(b) {
		if e.exceededLineLimit() {
			return true, editorStep{err: memohcli.ErrConfirmationInvalidInput}
		}
		return true, editorStep{}
	}
	if b == 0x1b {
		e.invalidateLine()
		e.escState = escSeen
		if e.exceededLineLimit() {
			return true, editorStep{err: memohcli.ErrConfirmationInvalidInput}
		}
		return true, editorStep{}
	}
	if e.inPaste {
		if e.exceededLineLimit() {
			return true, editorStep{err: memohcli.ErrConfirmationInvalidInput}
		}
		return true, editorStep{}
	}
	return false, editorStep{}
}

// syncEcho computes the minimal controlled ASCII erase/echo sequence needed to
// reconcile the terminal display with the current whitelisted prefix.
func (e *confirmationEditor) syncEcho() []byte {
	common := 0
	limit := min(e.shownLen, e.prefixLen)
	for common < limit && e.shown[common] == e.prefix[common] {
		common++
	}
	erases := e.shownLen - common
	appends := e.prefixLen - common
	if erases == 0 && appends == 0 {
		return nil
	}
	out := make([]byte, 0, erases*len(confirmationEraseSeq)+appends)
	for range erases {
		out = append(out, confirmationEraseSeq...)
	}
	out = append(out, e.prefix[common:e.prefixLen]...)
	e.shown = e.prefix
	e.shownLen = e.prefixLen
	return out
}

func (e *confirmationEditor) feedLineByte(b byte) editorStep {
	if b == 0x7f || b == 0x08 {
		if !e.invalid && e.prefixLen > 0 {
			e.prefixLen--
			e.prefix[e.prefixLen] = 0
		}
		return editorStep{}
	}
	if e.invalid {
		return editorStep{}
	}
	if isValidConfirmationPrefix(e.prefix, e.prefixLen, b) {
		e.prefix[e.prefixLen] = b
		e.prefixLen++
		return editorStep{}
	}
	e.invalidateLine()
	return editorStep{}
}

func (e *confirmationEditor) feedEscape(b byte) bool {
	switch e.escState {
	case escSeen:
		return e.feedEscSeen(b)
	case escSS3:
		return e.feedEscSS3(b)
	case escCSI:
		return e.feedCSI(b)
	default:
		e.escState = escNone
		return false
	}
}

func (e *confirmationEditor) feedEscSeen(b byte) bool {
	switch b {
	case '[':
		e.escState = escCSI
		e.csiLen = 0
		e.csiOverflow = false
		return true
	case 'O':
		e.escState = escSS3
		return true
	case 0x1b:
		e.invalidateLine()
		return true
	case '\r', '\n':
		e.escState = escNone
		return false
	default:
		e.escState = escNone
		return true
	}
}

func (e *confirmationEditor) feedEscSS3(b byte) bool {
	switch b {
	case 0x1b:
		e.escState = escSeen
		return true
	case '\r', '\n':
		e.escState = escNone
		return false
	default:
		e.escState = escNone
		return true
	}
}

func (e *confirmationEditor) feedCSI(b byte) bool {
	if b >= 0x20 && b <= 0x3f {
		if e.csiLen < len(e.csiBuf) {
			e.csiBuf[e.csiLen] = b
			e.csiLen++
		} else {
			e.csiOverflow = true
		}
		return true
	}
	if b >= 0x40 && b <= 0x7e {
		e.handleCSIFinal(b)
		e.resetCSI()
		return true
	}
	if b == 0x1b {
		e.resetCSI()
		e.escState = escSeen
		return true
	}
	e.resetCSI()
	return b != '\r' && b != '\n'
}

func (e *confirmationEditor) handleCSIFinal(finalByte byte) {
	if e.csiOverflow || finalByte != '~' || e.csiLen != 3 {
		return
	}
	if e.csiBuf[0] == '2' && e.csiBuf[1] == '0' && e.csiBuf[2] == '0' {
		e.inPaste = true
		e.invalidateLine()
		return
	}
	if e.csiBuf[0] == '2' && e.csiBuf[1] == '0' && e.csiBuf[2] == '1' {
		e.inPaste = false
		e.invalidateLine()
	}
}

func (e *confirmationEditor) resetCSI() {
	clear(e.csiBuf[:])
	e.csiLen = 0
	e.csiOverflow = false
	e.escState = escNone
}

func (e *confirmationEditor) submitLine() editorStep {
	if !e.invalid {
		if decision, ok := e.resolveValidPrefix(); ok {
			return editorStep{decision: decision}
		}
	}
	eraseCount := 0
	if e.invalid {
		eraseCount = e.shownLen
	}
	e.attempt++
	e.resetLine()
	if e.attempt >= maxConfirmationAttempts {
		return editorStep{eraseCount: eraseCount, err: memohcli.ErrConfirmationInvalidInput}
	}
	return editorStep{retry: true, eraseCount: eraseCount}
}

func (e *confirmationEditor) resolveValidPrefix() (confirmationDecision, bool) {
	switch e.prefixLen {
	case 0:
		if e.prompt.DefaultYes {
			return confirmAccepted, true
		}
		return confirmDeclined, true
	case 1:
		if isASCIIFold(e.prefix[0], 'y') {
			return confirmAccepted, true
		}
		if isASCIIFold(e.prefix[0], 'n') {
			return confirmDeclined, true
		}
	case 2:
		if isASCIIFold(e.prefix[0], 'n') && isASCIIFold(e.prefix[1], 'o') {
			return confirmDeclined, true
		}
	case 3:
		if isASCIIFold(e.prefix[0], 'y') && isASCIIFold(e.prefix[1], 'e') && isASCIIFold(e.prefix[2], 's') {
			return confirmAccepted, true
		}
	}
	return confirmPending, false
}

func (e *confirmationEditor) exceededLineLimit() bool {
	e.lineBytes++
	if e.lineBytes > maxConfirmationDrainBytes {
		e.resetLine()
		return true
	}
	return false
}

func (e *confirmationEditor) invalidateLine() {
	e.invalid = true
	clear(e.prefix[:])
	e.prefixLen = 0
}

func (e *confirmationEditor) resetLine() {
	clear(e.prefix[:])
	e.prefixLen = 0
	clear(e.shown[:])
	e.shownLen = 0
	e.invalid = false
	e.inPaste = false
	e.lineBytes = 0
	e.resetCSI()
}

// buildReplacementPrompt builds a sanitized confirmation prompt for replacing
// an existing local registration, defaulting to yes on explicit Enter.
func buildReplacementPrompt(s replacementSummary) confirmationPrompt {
	var b strings.Builder
	writeExistingSummary(&b, s)
	b.WriteByte('\n')
	writeNewTargetSummary(&b, s)
	b.WriteByte('\n')
	writeReplacementImpact(&b, s)
	b.WriteByte('\n')
	return confirmationPrompt{
		Body:       b.String(),
		Question:   replacementPromptQuestion,
		DefaultYes: true,
	}
}

// formatReplacementPrompt renders a non-secret confirmation prompt showing
// current local state, new registration target, and replacement impact.
func formatReplacementPrompt(s replacementSummary) string {
	return buildReplacementPrompt(s).fullText()
}

// parseConfirmationAnswer classifies a single submitted confirmation line.
// Only exact ASCII "", "y", "yes", "n", or "no" (case-insensitive) with at most
// one trailing CR, LF, or CRLF are valid; whitespace, tabs, NULs, repeated keys
// like "yy", and partial prefixes like "ye" return answerInvalid.
func parseConfirmationAnswer(line string, defaultYes bool) confirmationAnswer {
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	switch len(line) {
	case 0:
		if defaultYes {
			return answerYes
		}
		return answerNo
	case 1:
		if isASCIIFold(line[0], 'y') {
			return answerYes
		}
		if isASCIIFold(line[0], 'n') {
			return answerNo
		}
	case 2:
		if isASCIIFold(line[0], 'n') && isASCIIFold(line[1], 'o') {
			return answerNo
		}
	case 3:
		if isASCIIFold(line[0], 'y') && isASCIIFold(line[1], 'e') && isASCIIFold(line[2], 's') {
			return answerYes
		}
	}
	return answerInvalid
}

func mapReplacementPromptError(err error) error {
	switch {
	case errors.Is(err, errNoControllingTerminal):
		return nonInteractiveConfirmationError()
	case errors.Is(err, context.Canceled):
		return &clikit.ExitError{Code: exitCodeInterrupted, Err: context.Canceled}
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, io.EOF):
		return fmt.Errorf("controlling terminal closed before confirmation: %w", io.EOF)
	case errors.Is(err, memohcli.ErrConfirmationInvalidInput):
		return &clikit.ExitError{
			Code: clikit.ExitDataErr,
			Err:  fmt.Errorf("confirmation aborted after invalid responses: %w", memohcli.ErrConfirmationInvalidInput),
		}
	default:
		return fmt.Errorf("controlling terminal confirmation failed: %w", errTTYIO)
	}
}

func nonInteractiveConfirmationError() error {
	return clikit.Configf(confirmationNonInteractiveMessage)
}

func isValidConfirmationPrefix(prefix [3]byte, n int, next byte) bool {
	switch n {
	case 0:
		return isASCIIFold(next, 'y') || isASCIIFold(next, 'n')
	case 1:
		if isASCIIFold(prefix[0], 'y') {
			return isASCIIFold(next, 'e')
		}
		if isASCIIFold(prefix[0], 'n') {
			return isASCIIFold(next, 'o')
		}
		return false
	case 2:
		return isASCIIFold(prefix[0], 'y') && isASCIIFold(prefix[1], 'e') && isASCIIFold(next, 's')
	default:
		return false
	}
}

func isASCIIFold(b, lower byte) bool {
	return b == lower || b == lower-('a'-'A')
}

func normalizeCRLF(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
}

func formatRetryOutput(prompt confirmationPrompt, eraseCount int) string {
	if eraseCount <= 0 {
		return confirmationRetryNotice + prompt.questionLine()
	}
	return strings.Repeat(confirmationEraseSeq, eraseCount) + confirmationRetryNotice + prompt.questionLine()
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
	if s.Kind == existingKindRegistered {
		b.WriteString("  - Portal setup waits for your approval before stopping the old service and disconnecting this device from the previous workspace.\n")
		b.WriteString("  - If you reuse a session, the server atomically revokes its matching active binding and creates the new binding when the claim commits. A new session does not revoke another session's binding.\n")
	}
	b.WriteString("  - The previous workspace record is not deleted from the server.\n")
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
	case confirmationScopePersonal, scopeUserValue:
		return confirmationScopePersonal
	case confirmationScopeTeam, scopeTenantValue:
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
	return strings.Contains(lower, "mc_penr_") ||
		strings.Contains(lower, "mc_pat_") ||
		strings.Contains(lower, "mc_tk_") ||
		strings.Contains(lower, "mc_ng_") ||
		strings.Contains(lower, "mc_nta_") ||
		strings.Contains(lower, "mc_ntc_") ||
		strings.Contains(lower, "mc_ntl_")
}

func isUnsafeTerminalRune(r rune) bool {
	return !unicode.IsPrint(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
}
