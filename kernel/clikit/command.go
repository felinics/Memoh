package clikit

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
)

var errHelpShown = errors.New("help shown")

// Command is a node in a command tree. Group nodes carry Subcommands; leaf nodes carry Run.
type Command struct {
	// Name is the token users type to select the command.
	Name string
	// Aliases are alternative tokens accepted for Name.
	Aliases []string
	// Short is a one-line summary shown in parent help listings.
	Short string
	// Usage describes positional arguments, for example "<id> [name]".
	Usage string
	// Long is an optional multi-line description shown in the command's own help.
	Long string
	// Flags registers command-specific flags on the leaf flag set.
	Flags func(fs *flag.FlagSet)
	// Args validates positional arguments; nil accepts any arguments.
	Args func(args []string) error
	// Run executes a leaf command.
	Run func(ctx context.Context, inv *Invocation) error
	// Subcommands are the child commands of a group node.
	Subcommands []*Command
	// Hidden omits the command from help listings.
	Hidden bool
}

// Invocation carries the resolved state of one command execution.
type Invocation struct {
	// App is the running application.
	App *App
	// Command is the selected leaf command.
	Command *Command
	// Path is the sequence of command names from the root to Command.
	Path []string
	// Args are the positional arguments left after flag parsing.
	Args []string
	// Flags is the parsed leaf flag set, including global flags.
	Flags *flag.FlagSet
	// Stdin is the input stream.
	Stdin io.Reader
	// Stdout is the primary output stream.
	Stdout io.Writer
	// Stderr is the diagnostic output stream.
	Stderr io.Writer
	// Printer renders results in the selected output format.
	Printer *Printer
}

// App is a command line application built from a command tree.
type App struct {
	// Name is the binary name used in help output.
	Name string
	// Version is printed by the version flag when non-empty.
	Version string
	// Root is the root command; its Subcommands are the top-level commands.
	Root *Command
	// Globals registers flags available on every command.
	Globals func(fs *flag.FlagSet)
	// Before runs after flag parsing and before the selected leaf command.
	Before func(ctx context.Context, inv *Invocation) error
	// ResponseMeta returns correlation metadata from the most recent RPC, used in error output.
	ResponseMeta func() ResponseMeta
	// Stdin is the input stream; defaults to os.Stdin.
	Stdin io.Reader
	// Stdout is the output stream; defaults to os.Stdout.
	Stdout io.Writer
	// Stderr is the diagnostic stream; defaults to os.Stderr.
	Stderr io.Writer
	// Getenv looks up environment variables; defaults to os.Getenv.
	Getenv func(string) string
	// Output holds the global output format selection.
	Output OutputOptions

	showVersion bool
}

// Add appends child commands and returns c for chaining.
func (c *Command) Add(children ...*Command) *Command {
	c.Subcommands = append(c.Subcommands, children...)
	return c
}

// Find returns the direct child selected by name or alias.
func (c *Command) Find(name string) *Command {
	for _, sub := range c.Subcommands {
		if sub.Name == name || slices.Contains(sub.Aliases, name) {
			return sub
		}
	}
	return nil
}

// Lookup resolves a path of command names starting at c.
func (c *Command) Lookup(path ...string) *Command {
	cur := c
	for _, name := range path {
		if cur = cur.Find(name); cur == nil {
			return nil
		}
	}
	return cur
}

// NoArgs rejects any positional argument.
func NoArgs(args []string) error {
	if len(args) > 0 {
		return Usagef("unexpected argument %q", args[0])
	}
	return nil
}

// ExactArgs requires exactly n positional arguments.
func ExactArgs(n int) func([]string) error {
	return RangeArgs(n, n)
}

// RangeArgs requires between lo and hi positional arguments (hi < 0 means unbounded).
func RangeArgs(lo, hi int) func([]string) error {
	return func(args []string) error {
		if len(args) < lo {
			return Usagef("expected at least %d argument(s), got %d", lo, len(args))
		}
		if hi >= 0 && len(args) > hi {
			return Usagef("expected at most %d argument(s), got %d", hi, len(args))
		}
		return nil
	}
}

// Getenv reads an environment variable through the application's lookup function.
func (inv *Invocation) Getenv(key string) string { return inv.App.getenv(key) }

// Print renders v to stdout in the selected output format.
func (inv *Invocation) Print(v any) error { return inv.Printer.Print(v) }

// JSON reports whether JSON output was selected.
func (inv *Invocation) JSON() bool { return inv.Printer.Format == FormatJSON }

// Infof writes a human-oriented progress line to stderr.
func (inv *Invocation) Infof(format string, args ...any) {
	_, _ = fmt.Fprintf(inv.Stderr, format+"\n", args...)
}

// FlagSet reports whether the named flag was explicitly provided.
func (inv *Invocation) FlagSet(name string) bool {
	set := false
	inv.Flags.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

// NewApp returns an App with an empty root command.
func NewApp(name, short string) *App {
	return &App{Name: name, Root: &Command{Name: name, Short: short}}
}

// Run executes args (excluding the program name), writes any error to stderr, and returns the
// process exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	err := a.Execute(ctx, args)
	if err == nil {
		return ExitOK
	}
	if errors.Is(err, errHelpShown) {
		return ExitOK
	}
	var meta ResponseMeta
	if a.ResponseMeta != nil {
		meta = a.ResponseMeta()
	}
	format, _ := a.Output.Resolve()
	WriteError(a.stderr(), err, meta, format)
	return ExitCode(err)
}

// Execute runs args (excluding the program name) and returns the command error.
func (a *App) Execute(ctx context.Context, args []string) error {
	path, cmd, rest, err := a.resolve(args)
	if err != nil {
		return err
	}
	fs := a.newFlagSet(path, cmd)
	positional, err := parseInterleaved(fs, rest)
	if errors.Is(err, flag.ErrHelp) {
		a.printHelp(a.stdout(), path, cmd, fs)
		return errHelpShown
	}
	if err != nil {
		return &UsageError{Message: err.Error()}
	}
	if a.showVersion {
		_, _ = fmt.Fprintf(a.stdout(), "%s %s\n", a.Name, a.Version)
		return nil
	}
	if cmd.Run == nil {
		if len(positional) > 0 {
			return Usagef("unknown command %q for %q", positional[0], strings.Join(append([]string{a.Name}, path...), " "))
		}
		a.printHelp(a.stderr(), path, cmd, fs)
		return &ExitError{Code: ExitUsage, Err: errors.New("a subcommand is required")}
	}
	if cmd.Args != nil {
		if argErr := cmd.Args(positional); argErr != nil {
			return argErr
		}
	}
	format, err := a.Output.Resolve()
	if err != nil {
		return err
	}
	inv := &Invocation{
		App: a, Command: cmd, Path: path, Args: positional, Flags: fs,
		Stdin: a.stdin(), Stdout: a.stdout(), Stderr: a.stderr(),
		Printer: &Printer{W: a.stdout(), Format: format, Color: ColorEnabled(a.stdout(), a.getenv)},
	}
	if a.Before != nil {
		if beforeErr := a.Before(ctx, inv); beforeErr != nil {
			return beforeErr
		}
	}
	return cmd.Run(ctx, inv)
}

// resolve walks args to select the target command, returning the remaining flag and
// positional tokens.
func (a *App) resolve(args []string) ([]string, *Command, []string, error) {
	cur := a.Root
	var path []string
	var rest []string
	probe := a.newFlagSet(nil, cur)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			rest = append(rest, arg)
			if flagTakesValue(probe, arg) && i+1 < len(args) {
				i++
				rest = append(rest, args[i])
			}
			continue
		}
		if len(cur.Subcommands) > 0 && cur.Run == nil {
			if arg == "help" && cur.Find("help") == nil {
				rest = append(rest, "-h")
				continue
			}
			next := cur.Find(arg)
			if next == nil {
				return nil, nil, nil, Usagef("unknown command %q for %q", arg, strings.Join(append([]string{a.Name}, path...), " "))
			}
			cur = next
			path = append(path, next.Name)
			if next.Flags != nil {
				next.Flags(probe)
			}
			continue
		}
		rest = append(rest, args[i:]...)
		break
	}
	return path, cur, rest, nil
}

func flagTakesValue(fs *flag.FlagSet, arg string) bool {
	name := strings.TrimLeft(arg, "-")
	if strings.Contains(name, "=") {
		return false
	}
	f := fs.Lookup(name)
	if f == nil {
		return false
	}
	if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
		return false
	}
	return true
}

func (a *App) newFlagSet(path []string, cmd *Command) *flag.FlagSet {
	fs := flag.NewFlagSet(strings.Join(append([]string{a.Name}, path...), " "), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	a.Output.Register(fs)
	if a.Version != "" {
		fs.BoolVar(&a.showVersion, "version", false, "print the version and exit")
	}
	if a.Globals != nil {
		a.Globals(fs)
	}
	if cmd != nil && cmd.Flags != nil && cmd.Run != nil {
		cmd.Flags(fs)
	}
	return fs
}

// parseInterleaved parses flags that may appear before, between, or after positional arguments.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return positional, nil
		}
		consumed := len(args) - len(rest)
		if consumed > 0 && args[consumed-1] == "--" {
			return append(positional, rest...), nil
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

func (a *App) printHelp(w io.Writer, path []string, cmd *Command, fs *flag.FlagSet) {
	full := strings.Join(append([]string{a.Name}, path...), " ")
	if cmd.Short != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", cmd.Short)
	}
	if cmd.Long != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", strings.TrimSpace(cmd.Long))
	}
	switch {
	case cmd.Run != nil:
		_, _ = fmt.Fprintf(w, "Usage:\n  %s [flags] %s\n", full, cmd.Usage)
	default:
		_, _ = fmt.Fprintf(w, "Usage:\n  %s <command> [flags]\n\nCommands:\n", full)
		writeCommandList(w, cmd.Subcommands)
	}
	_, _ = fmt.Fprintf(w, "\nFlags:\n")
	fs.SetOutput(w)
	fs.PrintDefaults()
	fs.SetOutput(io.Discard)
}

func writeCommandList(w io.Writer, cmds []*Command) {
	visible := make([]*Command, 0, len(cmds))
	width := 0
	for _, sub := range cmds {
		if sub.Hidden {
			continue
		}
		visible = append(visible, sub)
		width = max(width, len(sub.Name))
	}
	sort.SliceStable(visible, func(i, j int) bool { return visible[i].Name < visible[j].Name })
	for _, sub := range visible {
		_, _ = fmt.Fprintf(w, "  %-*s  %s\n", width, sub.Name, sub.Short)
	}
}

func (a *App) stdin() io.Reader {
	if a.Stdin != nil {
		return a.Stdin
	}
	return os.Stdin
}

func (a *App) stdout() io.Writer {
	if a.Stdout != nil {
		return a.Stdout
	}
	return os.Stdout
}

func (a *App) stderr() io.Writer {
	if a.Stderr != nil {
		return a.Stderr
	}
	return os.Stderr
}

func (a *App) getenv(key string) string {
	if a.Getenv != nil {
		return a.Getenv(key)
	}
	return os.Getenv(key)
}
