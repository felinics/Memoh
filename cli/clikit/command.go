package clikit

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	cmdHelp   = "help"
	cmdSchema = "schema"
)

// Command is an immutable node in a command tree. Group nodes carry Subcommands; leaf nodes
// carry Run. Do not mutate fields after passing the tree to App.Execute or App.Run.
type Command struct {
	// Name is the token users type to select the command.
	Name string
	// Aliases are alternative tokens accepted for Name.
	Aliases []string
	// Short is a one-line summary shown in parent help listings.
	Short string
	// Long is an optional multi-line description shown in the command's own help.
	Long string
	// Usage overrides the positional argument synopsis; when empty it is derived from Args.
	Usage string
	// Examples lists sample invocations displayed in help output.
	Examples []string
	// Flags declares command-specific flags.
	Flags []FlagSpec
	// Args declares positional arguments accepted by the command.
	Args []ArgSpec
	// ValidateArgs optionally performs additional validation on positional arguments.
	ValidateArgs func(args []string) error
	// Annotations records behavioral metadata for help, schemas, and automation.
	Annotations Annotations
	// Before runs along the resolved command path before Run.
	Before func(ctx context.Context, inv *Invocation) error
	// Run executes a leaf command.
	Run func(ctx context.Context, inv *Invocation) error
	// Subcommands are the child commands of a group node.
	Subcommands []*Command
	// Hidden omits the command from help listings and default schema indexes.
	Hidden bool
	// RequestDescriptor holds the Protobuf request descriptor for RPC-backed commands.
	RequestDescriptor protoreflect.MessageDescriptor
	// ResponseDescriptor holds the Protobuf response descriptor for RPC-backed commands.
	ResponseDescriptor protoreflect.MessageDescriptor
}

// Invocation carries the isolated per-execution state of one command run.
type Invocation struct {
	// App is the running application.
	App *App
	// Command is the selected leaf command.
	Command *Command
	// Path is the sequence of command names from the root to Command.
	Path []string
	// Args are the positional arguments left after flag parsing.
	Args []string
	// NoInput reports whether interactive prompts are disabled for this invocation.
	NoInput bool
	// Stdin is the input stream.
	Stdin io.Reader
	// Stdout is the primary output stream.
	Stdout io.Writer
	// Stderr is the diagnostic output stream.
	Stderr io.Writer
	// Printer renders results in the selected output format.
	Printer *Printer

	flags  *parsedFlags
	metaMu sync.Mutex
	meta   ResponseMeta
	valsMu sync.RWMutex
	vals   map[any]any
}

// App is an immutable command line application built from a command tree. A single *App
// instance is safe to execute concurrently from multiple goroutines.
type App struct {
	// Name is the binary name used in help, version, and schema output.
	Name string
	// Version is printed by --version and reported in schema output when non-empty.
	Version string
	// Root is the root command; its Subcommands are the top-level commands.
	Root *Command
	// GlobalFlags declares application-specific global flags available on every command.
	GlobalFlags []FlagSpec
	// OutputEnv names an environment variable providing the default --output value.
	OutputEnv string
	// NoInputEnv names an optional environment variable that disables prompts when truthy.
	NoInputEnv string
	// Before runs after flag parsing and before command-level Before hooks and Run.
	Before func(ctx context.Context, inv *Invocation) error
	// Stdin is the input stream; defaults to os.Stdin.
	Stdin io.Reader
	// Stdout is the primary output stream; defaults to os.Stdout.
	Stdout io.Writer
	// Stderr is the diagnostic output stream; defaults to os.Stderr.
	Stderr io.Writer
	// Getenv looks up environment variables; defaults to os.Getenv.
	Getenv func(string) string
}

type resolvedCommand struct {
	path          []string
	chain         []*Command
	rest          []string
	helpRequested bool
}

// NewApp returns an App with an empty root command.
func NewApp(name, short string) *App {
	return &App{Name: name, Root: &Command{Name: name, Short: short}}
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

// Add appends child commands during tree construction and returns c for chaining.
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

// Synopsis returns Usage when explicitly set, or derives one from Args.
func (c *Command) Synopsis() string {
	if s := strings.TrimSpace(c.Usage); s != "" {
		return s
	}
	if len(c.Args) == 0 {
		return ""
	}
	parts := make([]string, 0, len(c.Args))
	for _, arg := range c.Args {
		suffix := ""
		if arg.Variadic {
			suffix = "..."
		}
		if arg.Required {
			parts = append(parts, "<"+arg.Name+suffix+">")
		} else {
			parts = append(parts, "["+arg.Name+suffix+"]")
		}
	}
	return strings.Join(parts, " ")
}

// Getenv reads an environment variable through the application's lookup function.
func (inv *Invocation) Getenv(key string) string { return inv.App.getenv(key) }

// Print renders v to stdout in the selected output format.
func (inv *Invocation) Print(v any) error { return inv.Printer.Print(v) }

// Format returns the resolved output format for this invocation.
func (inv *Invocation) Format() Format {
	if inv.Printer == nil {
		return FormatTable
	}
	return inv.Printer.Format
}

// JSON reports whether a JSON-based output format (json or jsonl) is active.
func (inv *Invocation) JSON() bool {
	f := inv.Format()
	return f == FormatJSON || f == FormatJSONL
}

// Infof writes a human-oriented progress line to stderr.
func (inv *Invocation) Infof(format string, args ...any) {
	_, _ = fmt.Fprintf(inv.Stderr, format+"\n", args...)
}

// String returns the parsed string value of the named flag.
func (inv *Invocation) String(name string) string { return inv.flags.stringVal(name) }

// Bool returns the parsed boolean value of the named flag.
func (inv *Invocation) Bool(name string) bool { return inv.flags.boolVal(name) }

// Int returns the parsed integer value of the named flag.
func (inv *Invocation) Int(name string) int { return inv.flags.intVal(name) }

// Int64 returns the parsed 64-bit integer value of the named flag.
func (inv *Invocation) Int64(name string) int64 { return inv.flags.int64Val(name) }

// Float returns the parsed floating point value of the named flag.
func (inv *Invocation) Float(name string) float64 { return inv.flags.floatVal(name) }

// Duration returns the parsed time.Duration value of the named flag.
func (inv *Invocation) Duration(name string) time.Duration { return inv.flags.durationVal(name) }

// Timestamp returns the parsed time.Time value of the named flag.
func (inv *Invocation) Timestamp(name string) time.Time { return inv.flags.timestampVal(name) }

// Strings returns a copy of the parsed string slice value of the named flag.
func (inv *Invocation) Strings(name string) []string { return inv.flags.stringsVal(name) }

// StringMap returns a copy of the parsed key/value map of the named flag.
func (inv *Invocation) StringMap(name string) map[string]string { return inv.flags.stringMapVal(name) }

// FlagValues returns a copy of the raw values recorded for the named flag.
func (inv *Invocation) FlagValues(name string) []string { return inv.flags.rawVals(name) }

// FlagSet reports whether the named flag was explicitly provided on the command line.
func (inv *Invocation) FlagSet(name string) bool { return inv.flags.flagSet(name) }

// RecordResponseMeta records correlation metadata from an HTTP or RPC response on this invocation.
func (inv *Invocation) RecordResponseMeta(meta ResponseMeta) {
	inv.metaMu.Lock()
	inv.meta = meta
	inv.metaMu.Unlock()
}

// LastResponseMeta returns the most recent response metadata recorded on this invocation.
func (inv *Invocation) LastResponseMeta() ResponseMeta {
	inv.metaMu.Lock()
	defer inv.metaMu.Unlock()
	return inv.meta
}

// SetValue stores a per-invocation value under key for sharing across Before hooks and Run.
func (inv *Invocation) SetValue(key, val any) {
	inv.valsMu.Lock()
	if inv.vals == nil {
		inv.vals = make(map[any]any)
	}
	inv.vals[key] = val
	inv.valsMu.Unlock()
}

// Value retrieves a per-invocation value previously stored via SetValue.
func (inv *Invocation) Value(key any) (any, bool) {
	inv.valsMu.RLock()
	defer inv.valsMu.RUnlock()
	if inv.vals == nil {
		return nil, false
	}
	val, ok := inv.vals[key]
	return val, ok
}

// Prompt writes label to stderr and reads a line from stdin, failing fast when NoInput is true.
func (inv *Invocation) Prompt(label string) (string, error) {
	if inv.NoInput {
		return "", UsageWithHint(
			fmt.Sprintf("interactive input required for %q, but non-interactive mode is active", strings.TrimSpace(label)),
			"provide the value via a flag, argument, or environment variable",
		)
	}
	return Prompt(inv.Stdin, inv.Stderr, label)
}

// PromptSecret reads a secret line without terminal echo, failing fast when NoInput is true.
func (inv *Invocation) PromptSecret(ctx context.Context, label string) (string, error) {
	if inv.NoInput {
		return "", UsageWithHint(
			fmt.Sprintf("interactive secret input required for %q, but non-interactive mode is active", strings.TrimSpace(label)),
			"provide the secret via --stdin, a flag, or an environment variable",
		)
	}
	return PromptSecret(ctx, inv.Stdin, inv.Stderr, label)
}

// NewRPC constructs an RPC client that automatically records response metadata on inv.
func (inv *Invocation) NewRPC(cfg ClientConfig) (*RPC, error) {
	prev := cfg.ResponseRecorder
	cfg.ResponseRecorder = func(meta ResponseMeta) {
		inv.RecordResponseMeta(meta)
		if prev != nil {
			prev(meta)
		}
	}
	return NewRPC(cfg)
}

// Run executes args (excluding the program name), writes any error to stderr in the resolved
// output format, and returns the process exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	prescan := prescanOutputMode(args, a.OutputEnv, a.getenv, IsTerminal(a.stdout()))
	inv, err := a.execute(ctx, args, prescan)
	if err == nil {
		return ExitOK
	}
	format := prescan.format
	compact := prescan.compact
	var meta ResponseMeta
	if inv != nil {
		meta = inv.LastResponseMeta()
		if inv.Printer != nil {
			format = inv.Printer.Format
			compact = inv.Printer.Compact
		}
	}
	writeError(a.stderr(), err, meta, format, compact)
	return ExitCode(err)
}

// Execute runs args (excluding the program name) and returns any command error.
func (a *App) Execute(ctx context.Context, args []string) error {
	prescan := prescanOutputMode(args, a.OutputEnv, a.getenv, IsTerminal(a.stdout()))
	_, err := a.execute(ctx, args, prescan)
	return err
}

func (a *App) execute(ctx context.Context, args []string, prescan prescanOutput) (*Invocation, error) {
	if a.Root == nil {
		return nil, Configf("application has no root command")
	}
	if containsNUL(args) {
		return nil, UsageWithHint("command arguments must not contain NUL bytes", "remove embedded NUL characters from arguments")
	}
	res, err := a.resolve(args)
	if err != nil {
		return nil, err
	}
	cmd := res.chain[len(res.chain)-1]
	cmdFlags := collectChainFlags(res.chain)
	globalFlags := a.allGlobalFlags()
	table := newFlagTable(slices.Concat(cmdFlags, globalFlags))

	pf, positional, err := parseFlags(table, res.rest, a.getenv)
	if err != nil {
		return nil, err
	}
	handled, err := a.handleSpecialModes(res, cmd, cmdFlags, globalFlags, pf, prescan)
	if handled || err != nil {
		return nil, err
	}
	if cmd.Run == nil {
		return nil, a.missingSubcommandError(res, cmd, cmdFlags, globalFlags, positional, prescan)
	}
	if reqErr := checkRequiredFlags(pf); reqErr != nil {
		return nil, reqErr
	}
	if argErr := validatePositionalArgs(cmd, positional); argErr != nil {
		return nil, argErr
	}
	inv, err := a.buildInvocation(res.path, cmd, positional, pf)
	if err != nil {
		return nil, err
	}
	return inv, a.runChain(ctx, res.chain, inv)
}

func (a *App) handleSpecialModes(
	res resolvedCommand,
	cmd *Command,
	cmdFlags, globalFlags []FlagSpec,
	pf *parsedFlags,
	prescan prescanOutput,
) (bool, error) {
	if res.helpRequested || pf.boolVal(flagHelp) {
		a.printHelp(a.stdout(), res.path, cmd, cmdFlags, globalFlags)
		return true, nil
	}
	if a.Version != "" && pf.boolVal(flagVersion) {
		return true, a.printVersion(pf, prescan)
	}
	if pf.boolVal(flagDescribe) {
		return true, a.printDescribe(res.path, pf)
	}
	return false, nil
}

func (a *App) missingSubcommandError(
	res resolvedCommand,
	cmd *Command,
	cmdFlags, globalFlags []FlagSpec,
	positional []string,
	prescan prescanOutput,
) error {
	full := a.fullPath(res.path)
	if len(positional) > 0 {
		return a.unknownSubcommandError(cmd, full, positional[0])
	}
	if prescan.format == FormatTable {
		a.printHelp(a.stderr(), res.path, cmd, cmdFlags, globalFlags)
	}
	return UsageWithHint(
		"a subcommand is required",
		fmt.Sprintf("run %q to list available commands", full+" --help"),
	)
}

func (a *App) buildInvocation(path []string, cmd *Command, positional []string, pf *parsedFlags) (*Invocation, error) {
	format, err := a.resolveOutputFormat(pf)
	if err != nil {
		return nil, err
	}
	stdout := a.stdout()
	stdin := a.stdin()
	compact := pf.boolVal(flagCompact) || format == FormatJSONL
	fields := SplitCSV(pf.stringVal(flagFields))
	noInput := pf.boolVal(flagNoInput)
	if !pf.flagSet(flagNoInput) {
		if (a.NoInputEnv != "" && isTruthyEnv(a.getenv(a.NoInputEnv))) ||
			isTruthyEnv(a.getenv("CI")) ||
			!IsTerminal(stdin) {
			noInput = true
		}
	}
	return &Invocation{
		App:     a,
		Command: cmd,
		Path:    path,
		Args:    positional,
		NoInput: noInput,
		Stdin:   stdin,
		Stdout:  stdout,
		Stderr:  a.stderr(),
		Printer: &Printer{
			W:       stdout,
			Format:  format,
			Color:   ColorEnabled(stdout, a.getenv),
			Compact: compact,
			Fields:  fields,
		},
		flags: pf,
	}, nil
}

func (a *App) runChain(ctx context.Context, chain []*Command, inv *Invocation) error {
	if a.Before != nil {
		if err := a.Before(ctx, inv); err != nil {
			return err
		}
	}
	for _, node := range chain {
		if node.Before != nil {
			if err := node.Before(ctx, inv); err != nil {
				return err
			}
		}
	}
	return inv.Command.Run(ctx, inv)
}

func (a *App) resolve(args []string) (resolvedCommand, error) {
	cur := a.Root
	res := resolvedCommand{chain: []*Command{cur}}
	knownFlags := newFlagTable(slices.Concat(a.allGlobalFlags(), cur.Flags))

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			res.rest = append(res.rest, args[i:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			res.rest = append(res.rest, arg)
			if knownFlags.tokenTakesValue(arg) && i+1 < len(args) {
				i++
				res.rest = append(res.rest, args[i])
			}
			continue
		}
		next, isHelp, descend, err := a.stepSubcommand(cur, res.path, arg)
		if err != nil {
			return resolvedCommand{}, err
		}
		if isHelp {
			res.helpRequested = true
			continue
		}
		if !descend {
			res.rest = append(res.rest, args[i:]...)
			break
		}
		cur = next
		res.chain = append(res.chain, next)
		res.path = append(res.path, next.Name)
		if len(next.Flags) > 0 {
			knownFlags = newFlagTable(slices.Concat(knownFlags.specs, next.Flags))
		}
	}
	return res, nil
}

func (a *App) stepSubcommand(cur *Command, path []string, token string) (*Command, bool, bool, error) {
	subs := a.effectiveSubcommands(cur)
	if len(subs) == 0 {
		return nil, false, false, nil
	}
	if cur.Run == nil && token == cmdHelp && findInSlice(subs, cmdHelp) == nil {
		return nil, true, false, nil
	}
	if next := findInSlice(subs, token); next != nil {
		return next, false, true, nil
	}
	if cur.Run != nil {
		return nil, false, false, nil
	}
	return nil, false, false, a.unknownSubcommandError(cur, a.fullPath(path), token)
}

func (a *App) unknownSubcommandError(parent *Command, fullPath, token string) error {
	subs := a.effectiveSubcommands(parent)
	cands := make([]string, 0, len(subs)+1)
	for _, sub := range subs {
		if sub.Hidden {
			continue
		}
		cands = append(cands, sub.Name)
		cands = append(cands, sub.Aliases...)
	}
	if parent.Run == nil && findInSlice(subs, cmdHelp) == nil {
		cands = append(cands, cmdHelp)
	}
	msg := fmt.Sprintf("unknown command %q for %q", token, fullPath)
	if best := suggestClosest(token, cands); best != "" {
		return UsageWithHint(msg, fmt.Sprintf("did you mean %q?", best))
	}
	return UsageWithHint(msg, fmt.Sprintf("run %q to see available commands", fullPath+" --help"))
}

func (a *App) effectiveSubcommands(cmd *Command) []*Command {
	if cmd == nil {
		return nil
	}
	if cmd != a.Root || cmd.Find(cmdSchema) != nil {
		return cmd.Subcommands
	}
	out := make([]*Command, 0, len(cmd.Subcommands)+1)
	out = append(out, cmd.Subcommands...)
	out = append(out, a.builtInSchemaCommand())
	return out
}

func (a *App) builtInGlobalFlags() []FlagSpec {
	flags := []FlagSpec{
		{
			Name:        flagOutput,
			Short:       shortOutput,
			Type:        FlagString,
			Default:     string(FormatTable),
			Enum:        []string{string(FormatTable), string(FormatJSON), string(FormatJSONL), string(FormatAuto)},
			EnvVar:      a.OutputEnv,
			Description: "Output format",
		},
		{
			Name:        flagJSON,
			Type:        FlagBool,
			Description: "Shorthand for --output json",
		},
		{
			Name:        flagCompact,
			Type:        FlagBool,
			Description: "Emit single-line compact JSON",
		},
		{
			Name:        flagFields,
			Type:        FlagString,
			Description: "Comma-separated field paths to include in output",
		},
		{
			Name:        flagNoInput,
			Type:        FlagBool,
			EnvVar:      a.NoInputEnv,
			Description: "Disable interactive prompts",
		},
		{
			Name:        flagDescribe,
			Type:        FlagBool,
			Description: "Output JSON Schema 2020-12 description of this command",
		},
		{
			Name:        flagHelp,
			Short:       shortHelp,
			Type:        FlagBool,
			Description: "Show help for this command",
		},
	}
	if a.Version != "" {
		flags = append(flags, FlagSpec{
			Name:        flagVersion,
			Type:        FlagBool,
			Description: "Print version information and exit",
		})
	}
	return flags
}

func (a *App) allGlobalFlags() []FlagSpec {
	var rootFlags []FlagSpec
	if a.Root != nil {
		rootFlags = a.Root.Flags
	}
	return slices.Concat(a.GlobalFlags, rootFlags, a.builtInGlobalFlags())
}

func (a *App) resolveOutputFormat(pf *parsedFlags) (Format, error) {
	if pf.boolVal(flagJSON) {
		return FormatJSON, nil
	}
	raw := strings.ToLower(strings.TrimSpace(pf.stringVal(flagOutput)))
	switch Format(raw) {
	case "", FormatTable:
		return FormatTable, nil
	case FormatJSON:
		return FormatJSON, nil
	case FormatJSONL:
		return FormatJSONL, nil
	case FormatAuto:
		if IsTerminal(a.stdout()) {
			return FormatTable, nil
		}
		return FormatJSON, nil
	default:
		return FormatTable, UsageWithHint(
			fmt.Sprintf("invalid --output %q", raw),
			"allowed values: table, json, jsonl, auto",
		)
	}
}

func (a *App) printVersion(pf *parsedFlags, prescan prescanOutput) error {
	format, err := a.resolveOutputFormat(pf)
	if err != nil {
		format = prescan.format
	}
	if format == FormatJSON || format == FormatJSONL {
		payload := map[string]string{"name": a.Name, "version": a.Version}
		if pf.boolVal(flagCompact) || format == FormatJSONL {
			return WriteCompactJSON(a.stdout(), payload)
		}
		return WriteJSON(a.stdout(), payload)
	}
	_, err = fmt.Fprintf(a.stdout(), "%s %s\n", a.Name, a.Version)
	return err
}

func (a *App) printDescribe(path []string, pf *parsedFlags) error {
	doc, err := BuildCommandSchema(a, path)
	if err != nil {
		return err
	}
	compact := pf.boolVal(flagCompact) || strings.EqualFold(pf.stringVal(flagOutput), string(FormatJSONL))
	p := &Printer{
		W:       a.stdout(),
		Format:  FormatJSON,
		Compact: compact,
		Fields:  SplitCSV(pf.stringVal(flagFields)),
	}
	return p.Print(doc)
}

func (a *App) printHelp(w io.Writer, path []string, cmd *Command, cmdFlags, globalFlags []FlagSpec) {
	full := a.fullPath(path)
	if cmd.Short != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", cmd.Short)
	}
	if cmd.Long != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", strings.TrimSpace(cmd.Long))
	}
	a.writeHelpUsageAndSubs(w, full, cmd)
	writeHelpArgs(w, cmd.Args)
	writeHelpFlagSection(w, "Command Flags", cmdFlags)
	writeHelpFlagSection(w, "Global Flags", globalFlags)
	writeHelpExamples(w, cmd.Examples)
}

func (a *App) writeHelpUsageAndSubs(w io.Writer, full string, cmd *Command) {
	subs := a.effectiveSubcommands(cmd)
	switch {
	case cmd.Run != nil && len(subs) == 0:
		syn := cmd.Synopsis()
		if syn != "" {
			_, _ = fmt.Fprintf(w, "Usage:\n  %s [flags] %s\n", full, syn)
		} else {
			_, _ = fmt.Fprintf(w, "Usage:\n  %s [flags]\n", full)
		}
	default:
		_, _ = fmt.Fprintf(w, "Usage:\n  %s <command> [flags]\n\nCommands:\n", full)
		writeCommandList(w, subs)
	}
}

func (a *App) fullPath(path []string) string {
	return strings.Join(append([]string{a.Name}, path...), " ")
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

func collectChainFlags(chain []*Command) []FlagSpec {
	var out []FlagSpec
	for i := 1; i < len(chain); i++ {
		out = append(out, chain[i].Flags...)
	}
	return out
}

func findInSlice(cmds []*Command, name string) *Command {
	for _, sub := range cmds {
		if sub.Name == name || slices.Contains(sub.Aliases, name) {
			return sub
		}
	}
	return nil
}

func validatePositionalArgs(cmd *Command, positional []string) error {
	if len(cmd.Args) == 0 {
		if cmd.ValidateArgs != nil {
			return cmd.ValidateArgs(positional)
		}
		return NoArgs(positional)
	}
	if err := validateArgSpecs(cmd.Args, positional); err != nil {
		return err
	}
	if cmd.ValidateArgs != nil {
		return cmd.ValidateArgs(positional)
	}
	return nil
}

func validateArgSpecs(specs []ArgSpec, positional []string) error {
	minArgs := 0
	for _, s := range specs {
		if s.Required {
			minArgs++
		}
	}
	variadic := specs[len(specs)-1].Variadic
	if len(positional) < minArgs {
		missing := specs[len(positional)]
		return UsageWithHint(
			fmt.Sprintf("expected at least %d argument(s), got %d", minArgs, len(positional)),
			fmt.Sprintf("provide <%s>", missing.Name),
		)
	}
	if !variadic && len(positional) > len(specs) {
		return Usagef("expected at most %d argument(s), got %d", len(specs), len(positional))
	}
	for i, raw := range positional {
		specIdx := min(i, len(specs)-1)
		if err := validateScalarArgValue(specs[specIdx], raw); err != nil {
			return err
		}
	}
	return nil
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

func writeHelpArgs(w io.Writer, args []ArgSpec) {
	if len(args) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "\nArguments:\n")
	width := 0
	labels := make([]string, len(args))
	for i, arg := range args {
		label := arg.Name
		if arg.Variadic {
			label += "..."
		}
		labels[i] = label
		width = max(width, len(label))
	}
	for i, arg := range args {
		meta := formatArgHelpMeta(arg)
		_, _ = fmt.Fprintf(w, "  %-*s  %s\n", width, labels[i], meta)
	}
}

func formatArgHelpMeta(arg ArgSpec) string {
	var parts []string
	if arg.Description != "" {
		parts = append(parts, arg.Description)
	}
	if len(arg.Enum) > 0 {
		parts = append(parts, fmt.Sprintf("[choices: %s]", strings.Join(arg.Enum, "|")))
	}
	if arg.Required {
		parts = append(parts, "(required)")
	}
	return strings.Join(parts, " ")
}

func writeHelpFlagSection(w io.Writer, title string, specs []FlagSpec) {
	visible := make([]FlagSpec, 0, len(specs))
	for _, s := range specs {
		if !s.Hidden {
			visible = append(visible, s)
		}
	}
	if len(visible) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "\n%s:\n", title)
	labels := make([]string, len(visible))
	width := 0
	for i, s := range visible {
		labels[i] = formatFlagLabel(s)
		width = max(width, len(labels[i]))
	}
	for i, s := range visible {
		_, _ = fmt.Fprintf(w, "  %-*s  %s\n", width, labels[i], formatFlagHelpMeta(s))
	}
}

func formatFlagLabel(s FlagSpec) string {
	var b strings.Builder
	if s.Short != "" {
		b.WriteString("-")
		b.WriteString(s.Short)
		b.WriteString(", ")
	}
	b.WriteString("--")
	b.WriteString(s.Name)
	if t := s.EffectiveType(); t != FlagBool {
		b.WriteString(" <")
		b.WriteString(string(t))
		b.WriteString(">")
	}
	return b.String()
}

func formatFlagHelpMeta(s FlagSpec) string {
	var parts []string
	if s.Description != "" {
		parts = append(parts, s.Description)
	}
	if len(s.Enum) > 0 {
		parts = append(parts, fmt.Sprintf("[choices: %s]", strings.Join(s.Enum, "|")))
	}
	if s.EnvVar != "" {
		parts = append(parts, fmt.Sprintf("[env: %s]", s.EnvVar))
	}
	if s.Default != "" {
		parts = append(parts, fmt.Sprintf("(default: %s)", s.Default))
	}
	if s.Required {
		parts = append(parts, "(required)")
	}
	return strings.Join(parts, " ")
}

func writeHelpExamples(w io.Writer, examples []string) {
	if len(examples) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "\nExamples:\n")
	for _, ex := range examples {
		_, _ = fmt.Fprintf(w, "  %s\n", ex)
	}
}
