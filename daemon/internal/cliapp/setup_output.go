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
	name, dir, account    string
	team, noFiles, online bool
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
	status, color := "◌ Connecting", "33"
	if c.online {
		status, color = "● Online", "32"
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
	if c.noFiles {
		field("File tools", "Disabled")
	}
	field("Auto-start", "Enabled")
	line(blank)
	_, _ = fmt.Fprintf(out, "  ╰%s╯\n", edge)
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
	files := "Enabled"
	if r.NoFiles {
		files = "Disabled"
	}
	_, _ = fmt.Fprintf(out, "  Folder      %s\n  File tools  %s\n", displayValue(r.Workdir), files)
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
	if displayValue(i.launcher) != i.launcher {
		return "memoh"
	}
	if runtime.GOOS == "windows" {
		return "& '" + strings.ReplaceAll(i.launcher, "'", "''") + "'"
	}
	return "'" + strings.ReplaceAll(i.launcher, "'", `'\''`) + "'"
}

func (i *installation) switchHint(r registration) string {
	cmd := i.launcherCommand()
	return fmt.Sprintf("to switch servers, finish any running work, then remove the local pairing:\n"+
		"  %s daemon unregister\n  %s unpair --server '%s' --workspace %s\n"+
		"Then run a new setup command. This does not revoke the old credential on the server.",
		cmd, cmd, r.Connector, r.Workspace)
}
