package clikit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	cmdHelp   = "help"
	cmdSchema = "schema"

	// DiscoveryStateOK reports that remote catalog discovery succeeded.
	DiscoveryStateOK DiscoveryState = "ok"
	// DiscoveryStateUnauthenticated reports that discovery failed because credentials are missing or rejected.
	DiscoveryStateUnauthenticated DiscoveryState = "unauthenticated"
	// DiscoveryStateOffline reports that the backend could not be reached for discovery.
	DiscoveryStateOffline DiscoveryState = "offline"
	// DiscoveryStateBackendError reports that the backend returned an unexpected discovery failure.
	DiscoveryStateBackendError DiscoveryState = "backend_error"
	// DiscoveryStatePermissionDenied reports that the caller lacks permission to discover the catalog.
	DiscoveryStatePermissionDenied DiscoveryState = "permission_denied"

	discoveredKindLeaf      = "leaf"
	discoveredKindMCPServer = "mcp_server"
	discoveredKindMCPTool   = "mcp_tool"
	maxAlignedFormWidth     = 56

	tokShortHelp    = "-" + shortHelp
	tokLongHelp     = "--" + flagHelp
	tokLongDescribe = "--" + flagDescribe
)

// DiscoveryState classifies the outcome of a per-invocation remote command catalog lookup.
type DiscoveryState string

// DiscoveredEntry describes one authorized remote command or dynamic MCP surface returned by CatalogDiscoverer.
type DiscoveredEntry struct {
	// Path holds the canonical command path tokens relative to the root binary.
	Path []string
	// Group names the display section for organizing root help output.
	Group string
	// Kind classifies the entry as "leaf", "mcp_server", or "mcp_tool".
	Kind string
	// Summary is a concise one-line description of the command or surface.
	Summary string
	// Forms lists complete command invocation synopses for help display.
	Forms []string
	// Detail holds optional extended help text shown for leaf or detailed help.
	Detail string
}

// DiscoveryResult holds the state, optional status message, and entries returned by CatalogDiscoverer.
type DiscoveryResult struct {
	// State classifies whether discovery succeeded or why remote commands are unavailable.
	State DiscoveryState
	// Message holds an optional human-readable explanation for non-OK states or empty results.
	Message string
	// Entries lists the authorized remote command entries in display order.
	Entries []DiscoveredEntry
}

// CatalogDiscoverer resolves authorized remote commands for one invocation and optional command path.
type CatalogDiscoverer func(ctx context.Context, inv *Invocation, path []string) (DiscoveryResult, error)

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
	// HelpArgs handles help for positional arguments without executing Before or Run.
	// With no arguments, help always shows the static command description.
	HelpArgs func(ctx context.Context, inv *Invocation) error
	// Subcommands are the child commands of a group node.
	Subcommands []*Command
	// LocalOnly marks a command or group that is always available locally without remote discovery.
	LocalOnly bool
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
	// DisableDefaultGlobalFlags keeps only -h/--help and removes the built-in schema command.
	DisableDefaultGlobalFlags bool
	// Strict requires the command path before flags and shows help for bare groups.
	// Short flags cannot be clustered or take attached values: use -n 1, not -n1
	// or -n=1. Long flags still accept --name=value. Duplicate scalar flags,
	// negated switches, nonliteral booleans, padded integers and empty list items
	// are rejected. Positional arguments still follow Command.Args and ValidateArgs,
	// not the strict flag rules.
	Strict bool
	// OutputEnv names an environment variable providing the default --output value.
	OutputEnv string
	// NoInputEnv names an optional environment variable that disables prompts when truthy.
	NoInputEnv string
	// Before runs after flag parsing and before command-level Before hooks and Run.
	Before func(ctx context.Context, inv *Invocation) error
	// Discover optionally resolves authorized remote commands per invocation for help, schema, and suggestions.
	Discover CatalogDiscoverer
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
	rawPath       []string
	chain         []*Command
	rest          []string
	helpRequested bool
	dynamicPath   bool
	unknownParent *Command
	unknownToken  string
}

type localHelpEntry struct {
	form    string
	summary string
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

// Int32 returns the named integer flag, or zero if unset or outside the signed 32-bit range.
func (inv *Invocation) Int32(name string) int32 {
	n := inv.Int64(name)
	if n < math.MinInt32 || n > math.MaxInt32 {
		return 0
	}
	return int32(n)
}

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

// GlobalFlagArgs returns CLI tokens reconstructing every explicitly set global flag on inv,
// excluding one-shot meta flags (--help, --version, --describe).
func (inv *Invocation) GlobalFlagArgs() []string {
	if inv == nil || inv.App == nil || inv.flags == nil {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	for _, spec := range inv.App.allGlobalFlags() {
		if spec.Name == flagHelp || spec.Name == flagVersion || spec.Name == flagDescribe {
			continue
		}
		if _, dup := seen[spec.Name]; dup || !inv.FlagSet(spec.Name) {
			continue
		}
		seen[spec.Name] = struct{}{}
		if spec.EffectiveType() == FlagBool {
			if inv.Bool(spec.Name) {
				out = append(out, "--"+spec.Name)
			} else {
				out = append(out, "--"+spec.Name+"=false")
			}
			continue
		}
		for _, val := range inv.FlagValues(spec.Name) {
			out = append(out, "--"+spec.Name+"="+val)
		}
	}
	return out
}

// ExecuteHelp runs help for path while preserving explicitly passed global flags and response metadata.
func (inv *Invocation) ExecuteHelp(ctx context.Context, path []string) error {
	if inv == nil || inv.App == nil {
		return Configf("application is unavailable")
	}
	globalArgs := inv.GlobalFlagArgs()
	args := make([]string, 0, len(globalArgs)+1+len(path))
	args = append(args, globalArgs...)
	args = append(args, cmdHelp)
	args = append(args, path...)
	inner, err := inv.App.execute(ctx, args, inv.App.prescan(args))
	if inner != nil {
		if meta := inner.LastResponseMeta(); meta != (ResponseMeta{}) {
			inv.RecordResponseMeta(meta)
		}
	}
	return err
}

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
	prescan := a.prescan(args)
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
	_, err := a.execute(ctx, args, a.prescan(args))
	return err
}

// DiscoverCatalog queries the configured CatalogDiscoverer for path and normalizes its state.
func (a *App) DiscoverCatalog(ctx context.Context, inv *Invocation, path []string) (DiscoveryResult, error) {
	if a == nil || a.Discover == nil {
		return DiscoveryResult{State: DiscoveryStateOffline, Message: "remote command catalog discovery is not configured"}, nil
	}
	return a.discoverCatalog(ctx, inv, path)
}

// DiscoveryError maps a non-OK discovery outcome or error into a structured CLI error.
func DiscoveryError(res DiscoveryResult, err error) error {
	return discoveryError(res, err)
}

func (a *App) prescan(args []string) prescanOutput {
	if a.DisableDefaultGlobalFlags {
		return prescanOutput{format: FormatTable}
	}
	return prescanOutputMode(args, a.OutputEnv, a.getenv, IsTerminal(a.stdout()))
}

func (a *App) execute(ctx context.Context, args []string, prescan prescanOutput) (*Invocation, error) {
	if a.Root == nil {
		return nil, Configf("application has no root command")
	}
	if containsNUL(args) {
		return nil, UsageWithHint("command arguments must not contain NUL bytes", "remove embedded NUL characters from arguments")
	}
	if a.Discover != nil {
		return a.executeWithDiscovery(ctx, args, prescan)
	}
	res, err := a.resolve(args)
	if err != nil {
		return nil, err
	}
	cmd := res.chain[len(res.chain)-1]
	cmdFlags := collectChainFlags(res.chain)
	globalFlags := a.allGlobalFlags()
	table := newFlagTable(slices.Concat(cmdFlags, globalFlags))

	pf, positional, err := parseFlags(table, res.rest, a.getenv, a.Strict)
	if err != nil {
		return nil, err
	}
	if cmd.HelpArgs != nil && len(positional) > 0 && (res.helpRequested || pf.boolVal(flagHelp)) {
		return a.argumentHelp(ctx, res, cmd, positional, pf)
	}
	handled, err := a.handleSpecialModes(res, cmd, cmdFlags, globalFlags, pf, prescan)
	if handled || err != nil {
		return nil, err
	}
	if cmd.Run == nil {
		return nil, a.missingSubcommandError(res, cmd, cmdFlags, globalFlags, positional, prescan)
	}
	return a.executeLeaf(ctx, res, cmd, positional, pf)
}

func (a *App) argumentHelp(ctx context.Context, res resolvedCommand, cmd *Command, positional []string, pf *parsedFlags) (*Invocation, error) {
	if err := validatePositionalArgs(cmd, positional, a.Strict); err != nil {
		return nil, err
	}
	inv, err := a.buildInvocation(res.path, cmd, positional, pf)
	if err != nil {
		return nil, err
	}
	return inv, cmd.HelpArgs(ctx, inv)
}

func (a *App) handleSpecialModes(
	res resolvedCommand,
	cmd *Command,
	cmdFlags, globalFlags []FlagSpec,
	pf *parsedFlags,
	prescan prescanOutput,
) (bool, error) {
	if res.helpRequested || pf.boolVal(flagHelp) || (a.Strict && cmd.Run == nil && len(res.rest) == 0) {
		err := a.printHelp(a.stdout(), res.path, cmd, cmdFlags, globalFlags)
		if a.Strict {
			return true, err
		}
		return true, nil
	}
	if a.DisableDefaultGlobalFlags {
		return false, nil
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
		_ = a.printHelp(a.stderr(), res.path, cmd, cmdFlags, globalFlags)
	}
	return UsageWithHint(
		"a subcommand is required",
		fmt.Sprintf("run %q to list available commands", full+" --help"),
	)
}

func (a *App) buildInvocation(path []string, cmd *Command, positional []string, pf *parsedFlags) (*Invocation, error) {
	inv := &Invocation{
		App: a, Command: cmd, Path: path, Args: positional, flags: pf,
		Stdin: a.stdin(), Stdout: a.stdout(), Stderr: a.stderr(),
		Printer: &Printer{W: a.stdout(), Format: FormatTable},
	}
	if a.DisableDefaultGlobalFlags {
		inv.NoInput = true
		return inv, nil
	}
	format, err := a.resolveOutputFormat(pf)
	if err != nil {
		return nil, err
	}
	inv.Printer.Format = format
	inv.Printer.Color = ColorEnabled(inv.Stdout, a.getenv)
	inv.Printer.Compact = pf.boolVal(flagCompact) || format == FormatJSONL
	inv.Printer.Fields = SplitCSV(pf.stringVal(flagFields))
	inv.NoInput = pf.boolVal(flagNoInput)
	if !pf.flagSet(flagNoInput) {
		inv.NoInput = (a.NoInputEnv != "" && isTruthyEnv(a.getenv(a.NoInputEnv))) ||
			isTruthyEnv(a.getenv("CI")) || !IsTerminal(inv.Stdin)
	}
	return inv, nil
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
	knownFlags := newFlagTable(a.allGlobalFlags())

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if a.Strict && (cur.Run != nil || strings.HasPrefix(arg, "-")) {
			res.rest = args[i:]
			return res, a.checkStrictTail(cur, res)
		}
		if arg == "--" {
			res.rest = append(res.rest, args[i:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			i = res.collectFlag(knownFlags, args, i)
			continue
		}
		next, isHelp, descend, err := a.stepSubcommand(cur, res, arg)
		if err != nil {
			return res, err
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
		if !a.Strict && len(next.Flags) > 0 {
			knownFlags = newFlagTable(slices.Concat(knownFlags.specs, next.Flags))
		}
	}
	return res, nil
}

// Keep an interleaved flag and its value together so a value cannot select a subcommand.
func (res *resolvedCommand) collectFlag(table *flagTable, args []string, i int) int {
	res.rest = append(res.rest, args[i])
	if table.tokenTakesValue(args[i]) && i+1 < len(args) {
		i++
		res.rest = append(res.rest, args[i])
	}
	return i
}

func (a *App) checkStrictTail(cmd *Command, res resolvedCommand) error {
	first := res.rest[0]
	if res.helpRequested || (cmd.Run == nil && first != "-h" && first != "--help") {
		return a.unknownSubcommandError(cmd, a.fullPath(res.path), first)
	}
	return nil
}

func (a *App) stepSubcommand(cur *Command, res resolvedCommand, token string) (*Command, bool, bool, error) {
	subs := a.effectiveSubcommands(cur)
	if len(subs) == 0 {
		return nil, false, false, nil
	}
	if next := findInSlice(subs, token); next != nil {
		return next, false, true, nil
	}
	if cur.Run == nil && token == cmdHelp && (!a.Strict || (cur == a.Root && !res.helpRequested)) {
		return nil, true, false, nil
	}
	if cur.Run != nil {
		return nil, false, false, nil
	}
	return nil, false, false, a.unknownSubcommandError(cur, a.fullPath(res.path), token)
}

func (a *App) unknownSubcommandError(parent *Command, fullPath, token string) error {
	if a.Strict {
		return Usagef("unknown command for %q", fullPath)
	}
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
	if a.DisableDefaultGlobalFlags || cmd != a.Root || cmd.Find(cmdSchema) != nil {
		return cmd.Subcommands
	}
	out := make([]*Command, 0, len(cmd.Subcommands)+1)
	out = append(out, cmd.Subcommands...)
	out = append(out, a.builtInSchemaCommand())
	return out
}

func (a *App) builtInGlobalFlags() []FlagSpec {
	help := FlagSpec{Name: flagHelp, Short: shortHelp, Type: FlagBool, Description: "Show help for this command"}
	if a.DisableDefaultGlobalFlags {
		return []FlagSpec{help}
	}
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
		help,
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

func (a *App) printHelp(dst io.Writer, path []string, cmd *Command, cmdFlags, globalFlags []FlagSpec) error {
	w := new(strings.Builder)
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
	_, err := io.WriteString(dst, w.String())
	return err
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

func validatePositionalArgs(cmd *Command, positional []string, strict bool) error {
	if len(cmd.Args) == 0 {
		if cmd.ValidateArgs != nil {
			return cmd.ValidateArgs(positional)
		}
		if strict && len(positional) != 0 {
			return Usagef("unexpected positional argument")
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
		switch {
		case s.ValueName != "":
			b.WriteString(" " + s.ValueName)
		case t == FlagExplicitBool:
			b.WriteString(" true|false")
		default:
			b.WriteString(" <" + string(t) + ">")
		}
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

func (a *App) executeWithDiscovery(ctx context.Context, args []string, prescan prescanOutput) (*Invocation, error) {
	res := a.resolveForDiscovery(args)
	globalFlags := a.allGlobalFlags()
	if res.unknownToken != "" {
		pf := parseKnownGlobalFlags(globalFlags, res.rest, a.getenv, a.Strict)
		inv, _ := a.buildInvocation(res.path, res.unknownParent, nil, pf)
		return inv, a.unknownDiscoveredSubcommandError(ctx, inv, res.unknownParent, res.path, res.unknownToken)
	}
	var cmd *Command
	var cmdFlags []FlagSpec
	if !res.dynamicPath {
		cmd = res.chain[len(res.chain)-1]
		cmdFlags = collectChainFlags(res.chain)
	}
	table := newFlagTable(slices.Concat(cmdFlags, globalFlags))
	pf, positional, err := parseFlags(table, res.rest, a.getenv, a.Strict)
	if err != nil {
		return nil, err
	}
	isLocal := !res.dynamicPath && isLocalChain(res.chain)
	if isLocal && cmd.HelpArgs != nil && len(positional) > 0 && (res.helpRequested || pf.boolVal(flagHelp)) {
		return a.argumentHelp(ctx, res, cmd, positional, pf)
	}
	inv, handled, err := a.handleDiscoveryModes(ctx, res, cmd, isLocal, cmdFlags, globalFlags, pf, positional, prescan)
	if handled || err != nil {
		return inv, err
	}
	if cmd == nil || cmd.Run == nil {
		return a.missingDiscoveredSubcommandError(ctx, res, cmd, isLocal, cmdFlags, globalFlags, pf, positional, prescan)
	}
	return a.executeLeaf(ctx, res, cmd, positional, pf)
}

func (a *App) executeLeaf(
	ctx context.Context,
	res resolvedCommand,
	cmd *Command,
	positional []string,
	pf *parsedFlags,
) (*Invocation, error) {
	if reqErr := checkRequiredFlags(pf); reqErr != nil {
		return nil, reqErr
	}
	if argErr := validatePositionalArgs(cmd, positional, a.Strict); argErr != nil {
		return nil, argErr
	}
	inv, err := a.buildInvocation(res.path, cmd, positional, pf)
	if err != nil {
		return nil, err
	}
	return inv, a.runChain(ctx, res.chain, inv)
}

func (a *App) resolveForDiscovery(args []string) resolvedCommand {
	cur := a.Root
	res := resolvedCommand{chain: []*Command{cur}}
	knownFlags := newFlagTable(a.allGlobalFlags())
	for i := 0; i < len(args); i++ {
		stop, nextIdx := a.stepDiscoveryToken(&cur, &res, &knownFlags, args, i, args[i])
		if stop {
			break
		}
		i = nextIdx
	}
	return res
}

func (a *App) stepDiscoveryToken(
	cur **Command,
	res *resolvedCommand,
	knownFlags **flagTable,
	args []string,
	i int,
	arg string,
) (bool, int) {
	if a.Strict && *cur != nil && ((*cur).Run != nil || strings.HasPrefix(arg, "-")) {
		return a.handleStrictDiscoveryTail(*cur, res, args, i, arg), i
	}
	if arg == "--" {
		res.rest = append(res.rest, args[i:]...)
		return true, i
	}
	if strings.HasPrefix(arg, "-") && arg != "-" {
		return false, res.collectFlag(*knownFlags, args, i)
	}
	if *cur == nil {
		res.path = append(res.path, arg)
		res.rawPath = append(res.rawPath, arg)
		return false, i
	}
	return a.stepLocalOrDynamicSubcommand(cur, res, knownFlags, args, i, arg), i
}

func (a *App) handleStrictDiscoveryTail(cur *Command, res *resolvedCommand, args []string, i int, arg string) bool {
	res.rest = args[i:]
	if res.helpRequested || (cur.Run == nil && arg != tokShortHelp && arg != tokLongHelp) {
		res.unknownParent = cur
		res.unknownToken = arg
	}
	return true
}

func (a *App) stepLocalOrDynamicSubcommand(
	cur **Command,
	res *resolvedCommand,
	knownFlags **flagTable,
	args []string,
	i int,
	arg string,
) bool {
	subs := a.effectiveSubcommands(*cur)
	if next := findInSlice(subs, arg); next != nil {
		*cur = next
		res.chain = append(res.chain, next)
		res.path = append(res.path, next.Name)
		res.rawPath = append(res.rawPath, arg)
		if !a.Strict && len(next.Flags) > 0 {
			*knownFlags = newFlagTable(slices.Concat((*knownFlags).specs, next.Flags))
		}
		return false
	}
	if (*cur).Run == nil && arg == cmdHelp && (!a.Strict || (*cur == a.Root && !res.helpRequested)) {
		res.helpRequested = true
		return false
	}
	if (*cur).Run != nil {
		if res.helpRequested && !isLocalChain(res.chain) {
			enterDynamicPath(cur, res, arg)
			return false
		}
		res.rest = append(res.rest, args[i:]...)
		return true
	}
	if !isLocalChain(res.chain) && (res.helpRequested || hasDiscoverableSpecialFlag(*knownFlags, args[i+1:], a.DisableDefaultGlobalFlags)) {
		enterDynamicPath(cur, res, arg)
		return false
	}
	res.unknownParent = *cur
	res.unknownToken = arg
	res.rest = append(res.rest, args[i+1:]...)
	return true
}

func enterDynamicPath(cur **Command, res *resolvedCommand, arg string) {
	*cur = nil
	res.dynamicPath = true
	res.path = append(res.path, arg)
	res.rawPath = append(res.rawPath, arg)
}

func (a *App) handleDiscoveryModes(
	ctx context.Context,
	res resolvedCommand,
	cmd *Command,
	isLocal bool,
	cmdFlags, globalFlags []FlagSpec,
	pf *parsedFlags,
	positional []string,
	prescan prescanOutput,
) (*Invocation, bool, error) {
	if res.helpRequested || pf.boolVal(flagHelp) {
		return a.handleExplicitDiscoveryHelp(ctx, res, cmd, isLocal, cmdFlags, globalFlags, pf, positional)
	}
	if inv, handled, err := a.handleDiscoveryDefaultFlags(ctx, res, cmd, pf, positional, prescan); handled {
		return inv, true, err
	}
	if len(res.path) == 0 && len(positional) == 0 {
		return a.handleDiscoveryRootHelp(ctx, pf, globalFlags)
	}
	if a.Strict && cmd != nil && cmd.Run == nil && len(res.rest) == 0 {
		return a.handleExplicitDiscoveryHelp(ctx, res, cmd, isLocal, cmdFlags, globalFlags, pf, nil)
	}
	return nil, false, nil
}

func (a *App) handleDiscoveryDefaultFlags(
	ctx context.Context,
	res resolvedCommand,
	cmd *Command,
	pf *parsedFlags,
	positional []string,
	prescan prescanOutput,
) (*Invocation, bool, error) {
	if a.DisableDefaultGlobalFlags {
		return nil, false, nil
	}
	if a.Version != "" && pf.boolVal(flagVersion) {
		return nil, true, a.printVersion(pf, prescan)
	}
	if pf.boolVal(flagDescribe) {
		inv, err := a.buildInvocation(res.path, cmd, positional, pf)
		if err != nil {
			return nil, true, err
		}
		targetPath, targetRawPath := discoveryTargetPath(res, cmd, positional)
		return inv, true, a.printDiscoveredDescribe(ctx, inv, targetPath, targetRawPath, pf)
	}
	return nil, false, nil
}

func (a *App) handleDiscoveryRootHelp(ctx context.Context, pf *parsedFlags, globalFlags []FlagSpec) (*Invocation, bool, error) {
	inv, err := a.buildInvocation(nil, a.Root, nil, pf)
	if err != nil {
		return nil, true, err
	}
	err = a.printDiscoveredRootHelp(ctx, inv, a.stdout(), globalFlags)
	return inv, true, helpWriteErr(a.Strict, err)
}

func (a *App) handleExplicitDiscoveryHelp(
	ctx context.Context,
	res resolvedCommand,
	cmd *Command,
	isLocal bool,
	cmdFlags, globalFlags []FlagSpec,
	pf *parsedFlags,
	positional []string,
) (*Invocation, bool, error) {
	if len(res.path) == 0 {
		return a.handleDiscoveryRootHelp(ctx, pf, globalFlags)
	}
	if isLocal {
		err := a.printLocalHelp(a.stdout(), res.path, cmd, cmdFlags, globalFlags)
		return nil, true, helpWriteErr(a.Strict, err)
	}
	inv, err := a.buildInvocation(res.path, cmd, nil, pf)
	if err != nil {
		return nil, true, err
	}
	targetPath, targetRawPath := discoveryTargetPath(res, cmd, positional)
	return inv, true, a.printDiscoveredPathHelp(ctx, inv, a.stdout(), targetPath, targetRawPath, globalFlags)
}

func discoveryTargetPath(res resolvedCommand, cmd *Command, positional []string) ([]string, []string) {
	if cmd != nil && cmd.HelpArgs != nil && len(positional) > 0 {
		return append(slices.Clone(res.path), positional...), append(slices.Clone(res.rawPath), positional...)
	}
	return res.path, res.rawPath
}

func (a *App) missingDiscoveredSubcommandError(
	ctx context.Context,
	res resolvedCommand,
	cmd *Command,
	isLocal bool,
	cmdFlags, globalFlags []FlagSpec,
	pf *parsedFlags,
	positional []string,
	prescan prescanOutput,
) (*Invocation, error) {
	inv, err := a.buildInvocation(res.path, cmd, positional, pf)
	if err != nil {
		return nil, err
	}
	if len(positional) > 0 {
		return inv, a.unknownDiscoveredSubcommandError(ctx, inv, cmd, res.path, positional[0])
	}
	full := a.fullPath(res.path)
	if isLocal {
		if prescan.format == FormatTable {
			_ = a.printLocalHelp(a.stderr(), res.path, cmd, cmdFlags, globalFlags)
		}
		return inv, UsageWithHint("a subcommand is required", fmt.Sprintf("run %q to list available commands", full+" --help"))
	}
	discRes, discErr := a.discoverCatalog(ctx, inv, res.path)
	if discErr != nil || discRes.State != DiscoveryStateOK {
		return inv, discoveryError(discRes, discErr)
	}
	scoped := filterDiscoveredEntries(discRes.Entries, res.path)
	if len(scoped) == 0 {
		return inv, a.unknownDiscoveredPathError(res.path, res.rawPath)
	}
	if prescan.format == FormatTable {
		_ = a.writeDiscoveredPathHelp(a.stderr(), res.path, scoped, globalFlags)
	}
	return inv, UsageWithHint("a subcommand is required", fmt.Sprintf("run %q to list available commands", full+" --help"))
}

func (a *App) discoverCatalog(ctx context.Context, inv *Invocation, path []string) (DiscoveryResult, error) {
	var queryPath []string
	if len(path) > 0 {
		queryPath = slices.Clone(path)
	}
	res, err := a.Discover(ctx, inv, queryPath)
	return normalizeDiscoveryResult(res, err), err
}

func (a *App) printDiscoveredRootHelp(ctx context.Context, inv *Invocation, dst io.Writer, globalFlags []FlagSpec) error {
	discRes, _ := a.discoverCatalog(ctx, inv, nil)
	w := new(strings.Builder)
	if a.Root.Short != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", a.Root.Short)
	}
	if a.Root.Long != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", strings.TrimSpace(a.Root.Long))
	}
	_, _ = fmt.Fprintf(w, "Usage:\n  %s <command> [flags]\n", a.Name)
	a.writeDiscoveredRootSection(w, discRes)
	a.writeLocalRootSection(w)
	writeHelpFlagSection(w, "Global Flags", globalFlags)
	writeHelpExamples(w, a.Root.Examples)
	_, err := io.WriteString(dst, w.String())
	return err
}

func (a *App) writeDiscoveredRootSection(w *strings.Builder, res DiscoveryResult) {
	if res.State != DiscoveryStateOK {
		label, fallback := discoveryStatusBanner(res.State)
		msg := strings.TrimSpace(res.Message)
		if msg == "" {
			msg = fallback
		}
		_, _ = fmt.Fprintf(w, "\nRemote Commands (%s):\n  %s\n", label, msg)
		return
	}
	if len(res.Entries) == 0 {
		msg := strings.TrimSpace(res.Message)
		if msg == "" {
			msg = "(none authorized)"
		}
		_, _ = fmt.Fprintf(w, "\nRemote Commands:\n  %s\n", msg)
		return
	}
	_, _ = fmt.Fprintf(w, "\nRemote Commands:\n")
	writeGroupedDiscoveredEntries(w, a, res.Entries)
}

func (a *App) writeLocalRootSection(w *strings.Builder) {
	entries := a.collectLocalRootHelpEntries()
	if len(entries) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "\nLocal Commands:\n")
	writeAlignedLocalEntries(w, "  ", entries)
}

func (a *App) printLocalHelp(dst io.Writer, path []string, cmd *Command, cmdFlags, globalFlags []FlagSpec) error {
	w := new(strings.Builder)
	full := a.fullPath(path)
	if cmd.Short != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", cmd.Short)
	}
	if cmd.Long != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", strings.TrimSpace(cmd.Long))
	}
	a.writeLocalHelpUsageAndSubs(w, full, path, cmd)
	writeHelpArgs(w, cmd.Args)
	writeHelpFlagSection(w, "Command Flags", cmdFlags)
	writeHelpFlagSection(w, "Global Flags", globalFlags)
	writeHelpExamples(w, cmd.Examples)
	_, err := io.WriteString(dst, w.String())
	return err
}

func (a *App) writeLocalHelpUsageAndSubs(w io.Writer, full string, path []string, cmd *Command) {
	subs := visibleLocalSubcommands(a.effectiveSubcommands(cmd))
	if len(subs) > 0 {
		_, _ = fmt.Fprintf(w, "Usage:\n  %s <command> [flags]\n\nCommands:\n", full)
		entries := make([]localHelpEntry, 0, len(subs))
		for _, sub := range subs {
			subPath := append(slices.Clone(path), sub.Name)
			entries = append(entries, localHelpEntry{
				form:    a.formatLocalCommandForm(subPath, sub),
				summary: sub.Short,
			})
		}
		writeAlignedLocalEntries(w, "  ", entries)
		return
	}
	form := a.formatLocalCommandForm(path, cmd)
	if len(cmd.Flags) == 0 {
		_, _ = fmt.Fprintf(w, "Usage:\n  %s [flags]\n", form)
		return
	}
	_, _ = fmt.Fprintf(w, "Usage:\n  %s\n", form)
}

func (a *App) printDiscoveredPathHelp(
	ctx context.Context,
	inv *Invocation,
	dst io.Writer,
	path, rawPath []string,
	globalFlags []FlagSpec,
) error {
	discRes, discErr := a.discoverCatalog(ctx, inv, path)
	if discErr != nil || discRes.State != DiscoveryStateOK {
		return discoveryError(discRes, discErr)
	}
	scoped := filterDiscoveredEntries(discRes.Entries, path)
	if len(scoped) == 0 {
		return a.unknownDiscoveredPathError(path, rawPath)
	}
	err := a.writeDiscoveredPathHelp(dst, path, scoped, globalFlags)
	return helpWriteErr(a.Strict, err)
}

func (a *App) writeDiscoveredPathHelp(
	dst io.Writer,
	path []string,
	scoped []DiscoveredEntry,
	globalFlags []FlagSpec,
) error {
	w := new(strings.Builder)
	exact, children := splitExactAndChildEntries(scoped, path)
	if exact != nil && (len(children) == 0 || exact.Kind == discoveredKindLeaf || exact.Kind == discoveredKindMCPTool) {
		a.writeDiscoveredLeafHelp(w, *exact, globalFlags)
	} else {
		a.writeDiscoveredGroupHelp(w, path, exact, children, globalFlags)
	}
	_, err := io.WriteString(dst, w.String())
	return err
}

func (a *App) writeDiscoveredLeafHelp(w *strings.Builder, entry DiscoveredEntry, globalFlags []FlagSpec) {
	if entry.Summary != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", entry.Summary)
	}
	forms := entryForms(a, entry)
	_, _ = fmt.Fprintf(w, "Usage:\n")
	for _, form := range forms {
		_, _ = fmt.Fprintf(w, "  %s\n", form)
	}
	if detail := strings.TrimSpace(entry.Detail); detail != "" {
		_, _ = fmt.Fprintf(w, "\n%s\n", detail)
	}
	writeHelpFlagSection(w, "Global Flags", globalFlags)
}

func (a *App) writeDiscoveredGroupHelp(
	w *strings.Builder,
	path []string,
	exact *DiscoveredEntry,
	children []DiscoveredEntry,
	globalFlags []FlagSpec,
) {
	full := a.fullPath(path)
	if exact != nil && exact.Summary != "" {
		_, _ = fmt.Fprintf(w, "%s\n\n", exact.Summary)
	}
	_, _ = fmt.Fprintf(w, "Usage:\n")
	if exact != nil && len(exact.Forms) > 0 {
		for _, form := range exact.Forms {
			_, _ = fmt.Fprintf(w, "  %s\n", form)
		}
	} else {
		_, _ = fmt.Fprintf(w, "  %s <command> [flags]\n", full)
	}
	if exact != nil {
		if detail := strings.TrimSpace(exact.Detail); detail != "" {
			_, _ = fmt.Fprintf(w, "\n%s\n", detail)
		}
	}
	if len(children) > 0 {
		_, _ = fmt.Fprintf(w, "\nCommands:\n")
		writeDiscoveredEntryLines(w, "  ", a, children)
	}
	writeHelpFlagSection(w, "Global Flags", globalFlags)
}

func (a *App) unknownDiscoveredSubcommandError(
	ctx context.Context,
	inv *Invocation,
	parent *Command,
	parentPath []string,
	token string,
) error {
	full := a.fullPath(parentPath)
	if a.Strict {
		return Usagef("unknown command for %q", full)
	}
	cands := a.discoveredSuggestionCandidates(ctx, inv, parent, parentPath)
	msg := fmt.Sprintf("unknown command %q for %q", token, full)
	if best := suggestClosest(token, cands); best != "" {
		return UsageWithHint(msg, fmt.Sprintf("did you mean %q?", best))
	}
	return UsageWithHint(msg, fmt.Sprintf("run %q to see available commands", full+" --help"))
}

func (a *App) unknownDiscoveredPathError(path, rawPath []string) error {
	display := rawPath
	if len(display) != len(path) || len(display) == 0 {
		display = path
	}
	parentPath := display[:len(display)-1]
	token := display[len(display)-1]
	full := a.fullPath(parentPath)
	if a.Strict {
		return Usagef("unknown command for %q", full)
	}
	msg := fmt.Sprintf("unknown command %q for %q", token, full)
	return UsageWithHint(msg, fmt.Sprintf("run %q to see available commands", full+" --help"))
}

func (a *App) discoveredSuggestionCandidates(
	ctx context.Context,
	inv *Invocation,
	parent *Command,
	parentPath []string,
) []string {
	seen := make(map[string]struct{})
	var cands []string
	addCand := func(tok string) {
		if tok == "" || hasSeenToken(seen, tok) {
			return
		}
		seen[tok] = struct{}{}
		cands = append(cands, tok)
	}
	localParent := parent != nil && parent != a.Root && isLocalCommandPath(a, parentPath)
	a.collectLocalSuggestionCandidates(parent, localParent, addCand)
	if localParent || inv == nil {
		return cands
	}
	a.collectRemoteSuggestionCandidates(ctx, inv, parentPath, addCand)
	return cands
}

func hasSeenToken(seen map[string]struct{}, tok string) bool {
	_, ok := seen[tok]
	return ok
}

func (a *App) collectLocalSuggestionCandidates(parent *Command, localParent bool, addCand func(string)) {
	if parent == nil {
		return
	}
	subs := a.effectiveSubcommands(parent)
	for _, sub := range subs {
		if sub.Hidden || (!localParent && !hasLocalVisibleCommand(sub)) {
			continue
		}
		addCand(sub.Name)
		for _, alias := range sub.Aliases {
			addCand(alias)
		}
	}
	if parent == a.Root && findInSlice(subs, cmdHelp) == nil {
		addCand(cmdHelp)
	}
}

func (a *App) collectRemoteSuggestionCandidates(
	ctx context.Context,
	inv *Invocation,
	parentPath []string,
	addCand func(string),
) {
	discRes, discErr := a.discoverCatalog(ctx, inv, parentPath)
	if discErr != nil || discRes.State != DiscoveryStateOK {
		return
	}
	for _, entry := range filterDiscoveredEntries(discRes.Entries, parentPath) {
		if len(entry.Path) > len(parentPath) {
			addCand(entry.Path[len(parentPath)])
		}
	}
}

func (a *App) collectLocalRootHelpEntries() []localHelpEntry {
	var entries []localHelpEntry
	subs := a.effectiveSubcommands(a.Root)
	if findInSlice(subs, cmdHelp) == nil {
		entries = append(entries, localHelpEntry{
			form:    a.Name + " help [command...]",
			summary: "Show help for a command",
		})
	}
	a.walkLocalHelpEntries(a.Root, nil, false, &entries)
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].form < entries[j].form
	})
	return entries
}

func (a *App) walkLocalHelpEntries(parent *Command, prefix []string, ancestorLocal bool, out *[]localHelpEntry) {
	for _, sub := range a.effectiveSubcommands(parent) {
		if sub.Hidden {
			continue
		}
		subLocal := ancestorLocal || sub.LocalOnly
		path := append(slices.Clone(prefix), sub.Name)
		visSubs := visibleLocalSubcommands(a.effectiveSubcommands(sub))
		if subLocal && len(visSubs) == 0 {
			*out = append(*out, localHelpEntry{
				form:    a.formatLocalCommandForm(path, sub),
				summary: sub.Short,
			})
			continue
		}
		if len(visSubs) > 0 {
			a.walkLocalHelpEntries(sub, path, subLocal, out)
		}
	}
}

func (a *App) formatLocalCommandForm(path []string, cmd *Command) string {
	var b strings.Builder
	b.WriteString(a.fullPath(path))
	if syn := cmd.Synopsis(); syn != "" {
		b.WriteByte(' ')
		b.WriteString(syn)
	}
	for _, spec := range cmd.Flags {
		if spec.Hidden {
			continue
		}
		b.WriteByte(' ')
		label := formatFlagForm(spec)
		if spec.Required {
			b.WriteString(label)
		} else {
			b.WriteByte('[')
			b.WriteString(label)
			b.WriteByte(']')
		}
	}
	return b.String()
}

func formatFlagForm(s FlagSpec) string {
	var b strings.Builder
	b.WriteString("--")
	b.WriteString(s.Name)
	if t := s.EffectiveType(); t != FlagBool {
		switch {
		case s.ValueName != "":
			b.WriteString(" " + s.ValueName)
		case t == FlagExplicitBool:
			b.WriteString(" true|false")
		default:
			b.WriteString(" <" + string(t) + ">")
		}
	}
	return b.String()
}

func visibleLocalSubcommands(cmds []*Command) []*Command {
	out := make([]*Command, 0, len(cmds))
	for _, sub := range cmds {
		if !sub.Hidden {
			out = append(out, sub)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func isLocalChain(chain []*Command) bool {
	for i := 1; i < len(chain); i++ {
		if chain[i] != nil && chain[i].LocalOnly {
			return true
		}
	}
	return false
}

func isLocalCommandPath(app *App, path []string) bool {
	if len(path) == 0 || app == nil || app.Root == nil {
		return false
	}
	cur := app.Root
	for _, tok := range path {
		next := findInSlice(app.effectiveSubcommands(cur), tok)
		if next == nil {
			return false
		}
		if next.LocalOnly {
			return true
		}
		cur = next
	}
	return false
}

func hasLocalVisibleCommand(cmd *Command) bool {
	if cmd == nil || cmd.Hidden {
		return false
	}
	if cmd.LocalOnly {
		return true
	}
	return slices.ContainsFunc(cmd.Subcommands, hasLocalVisibleCommand)
}

func hasDiscoverableSpecialFlag(table *flagTable, rest []string, disableDefaults bool) bool {
	for i := 0; i < len(rest); i++ {
		tok := rest[i]
		if tok == "--" {
			return false
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		if isHelpFlagToken(tok) || (!disableDefaults && isDescribeFlagToken(tok)) {
			return true
		}
		if table.tokenTakesValue(tok) && i+1 < len(rest) {
			i++
		}
	}
	return false
}

func isHelpFlagToken(tok string) bool {
	if tok == tokShortHelp || tok == tokLongHelp {
		return true
	}
	if val, ok := strings.CutPrefix(tok, tokLongHelp+"="); ok {
		b, err := parseBoolValue(val)
		return err == nil && b
	}
	return false
}

func isDescribeFlagToken(tok string) bool {
	if tok == tokLongDescribe {
		return true
	}
	if val, ok := strings.CutPrefix(tok, tokLongDescribe+"="); ok {
		b, err := parseBoolValue(val)
		return err == nil && b
	}
	return false
}

func parseKnownGlobalFlags(specs []FlagSpec, args []string, getenv func(string) string, strict bool) *parsedFlags {
	table := newFlagTable(specs)
	pf := newParsedFlags(table.specs, strict)
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		if nextIdx, ok := parseOneKnownFlag(table, pf, args, i); ok {
			i = nextIdx
		}
	}
	_ = applyEnvAndDefaults(pf, getenv)
	return pf
}

func parseOneKnownFlag(table *flagTable, pf *parsedFlags, args []string, idx int) (int, bool) {
	tok := args[idx]
	if strings.HasPrefix(tok, "--") {
		name, _, _ := strings.Cut(tok[2:], "=")
		if _, ok := table.byName[name]; !ok {
			if target, isNeg := strings.CutPrefix(name, "no-"); !isNeg {
				return idx, false
			} else if spec, exists := table.byName[target]; !exists || spec.EffectiveType() != FlagBool {
				return idx, false
			}
		}
		nextIdx, err := parseLongFlag(table, pf, args, idx)
		return nextIdx, err == nil
	}
	body := tok[1:]
	if len(body) == 0 {
		return idx, false
	}
	if _, ok := table.byShort[body[:1]]; !ok {
		return idx, false
	}
	nextIdx, err := parseShortFlag(table, pf, args, idx)
	return nextIdx, err == nil
}

func normalizeDiscoveryResult(res DiscoveryResult, err error) DiscoveryResult {
	if err != nil {
		if res.State == "" || res.State == DiscoveryStateOK {
			res.State = inferDiscoveryState(err)
		}
		if strings.TrimSpace(res.Message) == "" {
			res.Message = err.Error()
		}
		return res
	}
	if res.State == "" {
		res.State = DiscoveryStateOK
	}
	return res
}

func inferDiscoveryState(err error) DiscoveryState {
	if _, ok := errors.AsType[*ConfigError](err); ok {
		return DiscoveryStateUnauthenticated
	}
	if ce, ok := errors.AsType[*connect.Error](err); ok {
		switch ce.Code() {
		case connect.CodeUnauthenticated:
			return DiscoveryStateUnauthenticated
		case connect.CodePermissionDenied:
			return DiscoveryStatePermissionDenied
		case connect.CodeUnavailable, connect.CodeDeadlineExceeded:
			return DiscoveryStateOffline
		default:
			return DiscoveryStateBackendError
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return DiscoveryStateOffline
	}
	return DiscoveryStateBackendError
}

func discoveryError(res DiscoveryResult, err error) error {
	if err != nil && isStructuredCLIError(err) {
		return err
	}
	msg := strings.TrimSpace(res.Message)
	switch res.State {
	case DiscoveryStateUnauthenticated:
		if msg == "" {
			msg = "authentication required to discover remote commands"
		}
		return connect.NewError(connect.CodeUnauthenticated, msg)
	case DiscoveryStatePermissionDenied:
		if msg == "" {
			msg = "permission denied while discovering remote commands"
		}
		return connect.NewError(connect.CodePermissionDenied, msg)
	case DiscoveryStateOffline:
		if msg == "" {
			msg = "backend is unreachable; cannot discover remote commands"
		}
		return connect.NewError(connect.CodeUnavailable, msg)
	case DiscoveryStateBackendError:
		if msg == "" {
			msg = "backend failed while discovering remote commands"
		}
		return connect.NewError(connect.CodeInternal, msg)
	default:
		if msg == "" {
			msg = "unable to discover remote commands"
		}
		return connect.NewError(connect.CodeUnavailable, msg)
	}
}

func isStructuredCLIError(err error) bool {
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return true
	}
	if _, ok := errors.AsType[*ConfigError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*UsageError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*ExitError](err); ok {
		return true
	}
	return false
}

func discoveryStatusBanner(state DiscoveryState) (string, string) {
	switch state {
	case DiscoveryStateUnauthenticated:
		return "unauthenticated", "Not signed in. Sign in to discover authorized remote commands."
	case DiscoveryStateOffline:
		return "offline", "Backend unreachable. Check network connectivity and server address to discover remote commands."
	case DiscoveryStateBackendError:
		return "backend error", "Backend failed to return the remote command catalog."
	case DiscoveryStatePermissionDenied:
		return "permission denied", "Current credentials do not have permission to discover remote commands."
	default:
		return "unavailable", "Remote command catalog is currently unavailable."
	}
}

func filterDiscoveredEntries(entries []DiscoveredEntry, prefix []string) []DiscoveredEntry {
	if len(entries) == 0 {
		return nil
	}
	out := make([]DiscoveredEntry, 0, len(entries))
	for _, e := range entries {
		if len(e.Path) >= len(prefix) && slices.Equal(e.Path[:len(prefix)], prefix) {
			out = append(out, e)
		}
	}
	return out
}

func splitExactAndChildEntries(entries []DiscoveredEntry, path []string) (*DiscoveredEntry, []DiscoveredEntry) {
	var exact *DiscoveredEntry
	var children []DiscoveredEntry
	for i := range entries {
		if slices.Equal(entries[i].Path, path) {
			if exact == nil {
				cp := entries[i]
				exact = &cp
			}
			continue
		}
		children = append(children, entries[i])
	}
	return exact, children
}

func writeGroupedDiscoveredEntries(w *strings.Builder, app *App, entries []DiscoveredEntry) {
	var order []string
	groups := make(map[string][]DiscoveredEntry)
	for _, entry := range entries {
		g := strings.TrimSpace(entry.Group)
		if g == "" && len(entry.Path) > 0 {
			g = entry.Path[0]
		}
		if g == "" {
			g = "commands"
		}
		if _, ok := groups[g]; !ok {
			order = append(order, g)
		}
		groups[g] = append(groups[g], entry)
	}
	for _, g := range order {
		_, _ = fmt.Fprintf(w, "\n  %s:\n", g)
		writeDiscoveredEntryLines(w, "    ", app, groups[g])
	}
}

func writeDiscoveredEntryLines(w *strings.Builder, indent string, app *App, entries []DiscoveredEntry) {
	rows := make([]localHelpEntry, 0, len(entries))
	for _, entry := range entries {
		forms := entryForms(app, entry)
		for i, form := range forms {
			summary := ""
			if i == 0 {
				summary = entry.Summary
			}
			rows = append(rows, localHelpEntry{form: form, summary: summary})
		}
	}
	writeAlignedLocalEntries(w, indent, rows)
}

func entryForms(app *App, entry DiscoveredEntry) []string {
	var out []string
	for _, raw := range entry.Forms {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		out = []string{app.fullPath(entry.Path)}
	}
	return out
}

func writeAlignedLocalEntries(w io.Writer, indent string, entries []localHelpEntry) {
	width := 0
	for _, e := range entries {
		if e.summary != "" && len(e.form) <= maxAlignedFormWidth {
			width = max(width, len(e.form))
		}
	}
	for _, e := range entries {
		switch {
		case e.summary == "":
			_, _ = fmt.Fprintf(w, "%s%s\n", indent, e.form)
		case len(e.form) <= maxAlignedFormWidth && width > 0:
			_, _ = fmt.Fprintf(w, "%s%-*s  %s\n", indent, width, e.form, e.summary)
		default:
			_, _ = fmt.Fprintf(w, "%s%s  %s\n", indent, e.form, e.summary)
		}
	}
}

func helpWriteErr(strict bool, err error) error {
	if strict {
		return err
	}
	return nil
}
