package cliapp

import (
	"fmt"
	"io"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/width"

	"github.com/felinics/memoh/v2/cli/clikit"
)

const cardWidth = 44

type setupCard struct {
	name, workspaceID, tenantID, dir, account string
	team, localReady                          bool
	mode                                      hostingMode
	updatePolicy                              updatePolicy
}

func (c setupCard) warn(out io.Writer) {
	who := "Only you"
	if c.team {
		who = "Active team members"
	}
	_, _ = fmt.Fprintf(out, "%s can run commands as %s. Commands are not sandboxed and can access files outside %s.\n",
		who, displayValue(c.account), displayValue(c.dir))
}

func (c setupCard) heading(style func(string, string) string) string {
	status, color := "◌ Starting", "33"
	if c.localReady {
		status, color = "◌ Standby (awaiting bind)", "33"
	}
	room := cardWidth - utf8.RuneCountInString(status)
	name, rest, n := takeColumns(c.name, room-3)
	if rest != "" {
		name += "…"
		n++
	}
	return style(color, status) + strings.Repeat(" ", room-n) + style("1", name)
}

func (c setupCard) print(out io.Writer) {
	color := clikit.ColorEnabled(out, nil)
	style := func(code, text string) string {
		if color {
			return "\x1b[" + code + "m" + text + "\x1b[0m"
		}
		return text
	}
	access := "Personal"
	if c.team {
		access = "Team"
	}
	edge := strings.Repeat("─", cardWidth+4)
	line := func(text string) { _, _ = fmt.Fprintf(out, "  │  %s  │\n", text) }
	blank := strings.Repeat(" ", cardWidth)
	_, _ = fmt.Fprintf(out, "\n  %s\n\n  %s\n\n  ╭%s╮\n", style("1", "Memoh Setup"), style("32", "✓ Installation complete"), edge)
	line(blank)
	line(c.heading(style))
	line(blank)
	field := func(label, value string) {
		for value != "" {
			part, remaining, used := takeColumns(value, cardWidth-14)
			line(fmt.Sprintf("%-14s%s%s", label, part, strings.Repeat(" ", cardWidth-14-used)))
			label, value = "", remaining
		}
	}
	field("Directory", displayValue(c.dir))
	field("Access", access)
	field("Run as", displayValue(c.account))
	c.printHostingFields(field)
	line(blank)
	_, _ = fmt.Fprintf(out, "  ╰%s╯\n", edge)
	c.printModeNote(out)
}

func (c setupCard) printHostingFields(field func(string, string)) {
	if c.mode == hostingModeDetached {
		field("Mode", "Detached")
		field("Auto-start", "Disabled")
		var updates string
		switch c.updatePolicy {
		case updatePolicyDisabled:
			updates = "Disabled"
		case updatePolicyManual:
			updates = "Manual"
		default:
			updates = "Automatic"
		}
		field("Updates", updates)
		return
	}
	field("Auto-start", "Enabled")
}

func (c setupCard) printModeNote(out io.Writer) {
	if c.mode == hostingModeDetached {
		_, _ = fmt.Fprintln(out, "\nNote: systemd user services are unavailable, so Memoh is running in detached mode.")
		if c.updatePolicy == updatePolicyDisabled {
			_, _ = fmt.Fprintln(out, "It does not auto-start after reboot, and automatic updates are disabled (MEMOH_NO_AUTO_UPDATE=1). After a restart, run memoh daemon start or use external orchestration.")
		} else {
			_, _ = fmt.Fprintln(out, "It does not auto-start after reboot; automatic updates are enabled (set MEMOH_NO_AUTO_UPDATE=1 to opt out). After a restart, run memoh daemon start or use external orchestration.")
		}
	}
}

func (c setupCard) printForegroundNotice(out io.Writer) {
	_, _ = fmt.Fprintf(out, "Registered workspace %s in %s.\n", displayValue(c.name), displayValue(c.dir))
	if c.tenantID != "" {
		_, _ = fmt.Fprintf(out, "Workspace ID: %s · Team: %s · Scope: %s\n",
			displayValue(c.workspaceID), displayValue(c.tenantID), scopeLabelForTeam(c.team))
	}
	_, _ = fmt.Fprintln(out, "Running in foreground standby mode (auto-start disabled, manual updates). Keep this process managed by your terminal or supervisor.")
	_, _ = fmt.Fprintln(out, "To bring this workspace online, run 'memoh config login --bind-workspace' in another terminal under the same OS account.")
}

func scopeLabelForTeam(team bool) string {
	if team {
		return scopeTenantValue
	}
	return scopeUserValue
}

// Keep wide characters and combining marks aligned without hiding any of the path.
func takeColumns(s string, limit int) (string, string, int) {
	used := 0
	for offset, r := range s {
		size := 1
		if unicode.Is(unicode.Mn, r) {
			size = 0
		} else if kind := width.LookupRune(r).Kind(); kind == width.EastAsianWide || kind == width.EastAsianFullwidth {
			size = 2
		}
		if used+size > limit {
			return s[:offset], s[offset:], used
		}
		used += size
	}
	return s, "", used
}

func (r registration) printDetails(out io.Writer) {
	if r.Workspace != "" {
		_, _ = fmt.Fprintf(out, "  Workspace   %s\n", r.Workspace)
	}
	_, _ = fmt.Fprintf(out, "  Server      %s\n", r.Server)
	if r.Connector != r.Server {
		_, _ = fmt.Fprintf(out, "  Connector   %s\n", r.Connector)
	}
	_, _ = fmt.Fprintf(out, "  Folder      %s\n", displayValue(r.Workdir))
}

func displayValue(s string) string {
	if !utf8.ValidString(s) || strings.Contains(s, "mc_enr_") || strings.Contains(s, "mc_wk_") ||
		strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return "[hidden]"
	}
	return s
}

// The issuer can override the requested name. Never guess it or print an
// untrusted label in place of an otherwise valid registration receipt.
func workspaceLabel(name, id string) string {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 120 || displayValue(name) != name {
		return id
	}
	return name
}

// The installed launcher might not be on PATH. Quote it for the same shell
// as the installer, and use only the validated local binding for unpairing.
func (i *installation) launcherCommand() string {
	if i == nil || i.launcher == "" || displayValue(i.launcher) != i.launcher {
		return cliAppName
	}
	if runtime.GOOS == windowsOS {
		return "& " + quoteShellValue(i.launcher)
	}
	return quoteShellValue(i.launcher)
}

func quoteShellValue(s string) string {
	if runtime.GOOS == windowsOS {
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (i *installation) legacyNoFilesError(r registration) error {
	return legacyNoFilesError(i.launcher, r)
}

func (i *installation) legacyNoFilesSummary() string {
	cmd := i.launcherCommand()
	return fmt.Sprintf(
		"This local registration disabled file access and cannot be activated. "+
			"Review the old workspace in Settings > Workspaces, run %s daemon unregister and %s unpair, then run setup with a new setup code.",
		cmd, cmd,
	)
}

func legacyNoFilesError(launcher string, r registration) error {
	cmd := (&installation{launcher: launcher}).launcherCommand()
	serverNote := "Settings > Workspaces"
	if r.Server != "" && displayValue(r.Server) == r.Server {
		serverNote = "Settings > Workspaces on " + r.Server
	}
	var hint string
	switch {
	case r.valid() && r.Workspace != "" && displayValue(r.Connector) == r.Connector && displayValue(r.Workspace) == r.Workspace:
		hint = fmt.Sprintf(
			"The existing registration was not changed. Finish any running work, revoke any old workspace binding in %s, then remove the local service and pairing before running setup with a new setup code:\n"+
				"  %s daemon unregister\n"+
				"  %s unpair --server %s --workspace %s",
			serverNote, cmd, cmd, quoteShellValue(r.Connector), r.Workspace,
		)
	case r.valid() && r.Workspace == "" && displayValue(r.Connector) == r.Connector:
		hint = fmt.Sprintf(
			"The existing registration was not changed. Check %s, then unregister any service and clear the pending pairing before running setup with a new setup code:\n"+
				"  %s daemon unregister\n"+
				"  %s unpair --server %s --pending",
			serverNote, cmd, cmd, quoteShellValue(r.Connector),
		)
	default:
		hint = fmt.Sprintf(
			"The existing registration was not changed. Finish any running work, review %s, run %s daemon unregister and %s unpair, then run setup with a new setup code.",
			serverNote, cmd, cmd,
		)
	}
	return clikit.ConfigWithHint("this local registration disabled file access and cannot be activated", hint)
}
