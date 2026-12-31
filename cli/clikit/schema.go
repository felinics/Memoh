package clikit

import (
	"context"
	"slices"
	"sort"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	// JSONSchemaDraft202012 is the JSON Schema 2020-12 dialect URI emitted by schema introspection.
	JSONSchemaDraft202012 = "https://json-schema.org/draft/2020-12/schema"

	maxProtoSchemaDepth = 6
	jsonTypeObject      = "object"
	jsonTypeArray       = "array"
	jsonTypeString      = "string"
	jsonTypeInteger     = "integer"
	jsonTypeNumber      = "number"
	jsonTypeBoolean     = "boolean"
)

// SchemaIndex is the lightweight command catalog returned by the built-in schema command.
type SchemaIndex struct {
	// Name is the application name.
	Name string `json:"name"`
	// Version is the application version, when configured.
	Version string `json:"version,omitempty"`
	// DiscoveryState reports the remote catalog discovery state when dynamic discovery is enabled.
	DiscoveryState DiscoveryState `json:"discovery_state,omitempty"`
	// DiscoveryMessage provides an optional explanation when remote discovery did not return commands.
	DiscoveryMessage string `json:"discovery_message,omitempty"`
	// Commands lists visible commands in deterministic path order.
	Commands []SchemaCommandSummary `json:"commands"`
}

// SchemaCommandSummary is a compact command entry in SchemaIndex or CommandSchema.Subcommands.
type SchemaCommandSummary struct {
	// Path is the space-delimited command path relative to the root command.
	Path string `json:"path"`
	// Aliases lists alternative names accepted for the command.
	Aliases []string `json:"aliases,omitempty"`
	// Short is the one-line command summary.
	Short string `json:"short,omitempty"`
	// IsGroup reports whether the command contains subcommands.
	IsGroup bool `json:"is_group,omitzero"`
	// Annotations records behavioral metadata for the command.
	Annotations Annotations `json:"annotations"`
}

// JSONSchema represents a JSON Schema 2020-12 object or property descriptor.
type JSONSchema struct {
	// Schema is the optional dialect URI on root schemas.
	Schema string `json:"$schema,omitempty"`
	// Type is the JSON Schema primitive or structural type (object, array, string, integer, number, boolean).
	Type string `json:"type,omitempty"`
	// Format is an optional JSON Schema format hint (for example date-time or duration).
	Format string `json:"format,omitempty"`
	// Description explains the schema element.
	Description string `json:"description,omitempty"`
	// Default records the default value, when set.
	Default string `json:"default,omitempty"`
	// Enum lists allowed string values, when restricted.
	Enum []string `json:"enum,omitempty"`
	// Properties maps property names to child schemas for object types.
	Properties map[string]*JSONSchema `json:"properties,omitempty"`
	// Required lists mandatory property names for object types.
	Required []string `json:"required,omitempty"`
	// Items describes element values for array types.
	Items *JSONSchema `json:"items,omitempty"`
	// AdditionalProperties describes map values for string-keyed objects.
	AdditionalProperties *JSONSchema `json:"additionalProperties,omitempty"`
}

// CommandSchema is the complete machine-readable specification of a single command, conforming
// to JSON Schema 2020-12 for its input contract alongside CLI metadata and Protobuf schemas.
type CommandSchema struct {
	// Schema is the JSON Schema 2020-12 dialect URI.
	Schema string `json:"$schema"`
	// Type is always "object".
	Type string `json:"type"`
	// Name is the command name.
	Name string `json:"name"`
	// Path lists the command path tokens relative to the root command.
	Path []string `json:"path"`
	// Aliases lists alternative names accepted for this command.
	Aliases []string `json:"aliases,omitempty"`
	// Short is the one-line command summary.
	Short string `json:"short,omitempty"`
	// Long is the extended command description.
	Long string `json:"long,omitempty"`
	// Usage is the positional argument synopsis.
	Usage string `json:"usage,omitempty"`
	// Examples lists sample invocations.
	Examples []string `json:"examples,omitempty"`
	// Annotations records behavioral properties of the command.
	Annotations Annotations `json:"annotations"`
	// Properties maps every visible positional argument, command flag, and global flag to its JSON Schema.
	Properties map[string]*JSONSchema `json:"properties,omitempty"`
	// Required lists mandatory positional arguments and required flags.
	Required []string `json:"required,omitempty"`
	// Subcommands lists direct visible child commands when this command is a group.
	Subcommands []SchemaCommandSummary `json:"subcommands,omitempty"`
	// Args lists declarative positional argument specifications.
	Args []ArgSpec `json:"args,omitempty"`
	// Flags lists visible declarative command-specific flags.
	Flags []FlagSpec `json:"flags,omitempty"`
	// GlobalFlags lists visible declarative global flags.
	GlobalFlags []FlagSpec `json:"global_flags,omitempty"`
	// RequestSchema is the JSON Schema derived from RequestDescriptor when available.
	RequestSchema *JSONSchema `json:"request_schema,omitempty"`
	// ResponseSchema is the JSON Schema derived from ResponseDescriptor when available.
	ResponseSchema *JSONSchema `json:"response_schema,omitempty"`
	// OutputFormats lists supported --output format tokens.
	OutputFormats []string `json:"output_formats"`
	// ExitCodes documents the process exit code contract.
	ExitCodes []ExitCodeDoc `json:"exit_codes"`
}

// BuildSchemaIndex constructs the lightweight command index for app.
func BuildSchemaIndex(app *App) SchemaIndex {
	idx := SchemaIndex{
		Name:     app.Name,
		Version:  app.Version,
		Commands: []SchemaCommandSummary{},
	}
	if app.Root == nil {
		return idx
	}
	walkSchemaCommands(app, app.Root, nil, &idx.Commands)
	sort.Slice(idx.Commands, func(i, j int) bool {
		return idx.Commands[i].Path < idx.Commands[j].Path
	})
	return idx
}

// BuildCommandSchema builds the full CommandSchema for the command at path (empty path selects root).
func BuildCommandSchema(app *App, path []string) (*CommandSchema, error) {
	if app == nil || app.Root == nil {
		return nil, Configf("application has no root command")
	}
	chain, resolvedPath, err := lookupEffectiveChain(app, path)
	if err != nil {
		return nil, err
	}
	cmd := chain[len(chain)-1]
	cmdFlags := filterVisibleFlags(collectChainFlags(chain))
	globalFlags := filterVisibleFlags(app.allGlobalFlags())
	props, req := buildInputProperties(cmd.Args, cmdFlags, globalFlags)

	doc := &CommandSchema{
		Schema:        JSONSchemaDraft202012,
		Type:          jsonTypeObject,
		Name:          cmd.Name,
		Path:          resolvedPath,
		Aliases:       slices.Clone(cmd.Aliases),
		Short:         cmd.Short,
		Long:          cmd.Long,
		Usage:         cmd.Synopsis(),
		Examples:      slices.Clone(cmd.Examples),
		Annotations:   cmd.Annotations,
		Properties:    props,
		Required:      req,
		Subcommands:   buildDirectSummaries(app, cmd, resolvedPath),
		Args:          slices.Clone(cmd.Args),
		Flags:         cmdFlags,
		GlobalFlags:   globalFlags,
		OutputFormats: []string{string(FormatTable), string(FormatJSON), string(FormatJSONL), string(FormatAuto)},
		ExitCodes:     ExitCodeDocs(),
	}
	if cmd.RequestDescriptor != nil {
		doc.RequestSchema = protoMessageToSchema(cmd.RequestDescriptor, 0, map[protoreflect.FullName]bool{})
	}
	if cmd.ResponseDescriptor != nil {
		doc.ResponseSchema = protoMessageToSchema(cmd.ResponseDescriptor, 0, map[protoreflect.FullName]bool{})
	}
	return doc, nil
}

func (a *App) builtInSchemaCommand() *Command {
	return &Command{
		Name:      cmdSchema,
		Short:     "Inspect machine-readable command index and JSON Schema definitions",
		Long:      "Without arguments, prints a lightweight JSON index of all commands. Pass a command path to inspect its full JSON Schema 2020-12 contract.",
		LocalOnly: true,
		Args: []ArgSpec{
			{
				Name:        "command",
				Description: "Command path to inspect",
				Variadic:    true,
			},
		},
		Annotations: Annotations{
			ReadOnly:   true,
			Idempotent: true,
		},
		Examples: []string{
			a.Name + " schema",
			a.Name + " schema --compact",
		},
		Run: func(ctx context.Context, inv *Invocation) error {
			p := &Printer{
				W:       inv.Stdout,
				Format:  FormatJSON,
				Compact: inv.Printer.Compact,
				Fields:  inv.Printer.Fields,
			}
			if a.Discover != nil {
				if len(inv.Args) == 0 {
					return p.Print(a.buildDiscoveredSchemaIndex(ctx, inv))
				}
				doc, err := a.buildDiscoveredCommandSchema(ctx, inv, inv.Args, inv.Args)
				if err != nil {
					return err
				}
				return p.Print(doc)
			}
			if len(inv.Args) == 0 {
				return p.Print(BuildSchemaIndex(a))
			}
			doc, err := BuildCommandSchema(a, inv.Args)
			if err != nil {
				return err
			}
			return p.Print(doc)
		},
	}
}

func (a *App) printDiscoveredDescribe(ctx context.Context, inv *Invocation, path, rawPath []string, pf *parsedFlags) error {
	doc, err := a.buildDiscoveredCommandSchema(ctx, inv, path, rawPath)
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

func (a *App) buildDiscoveredSchemaIndex(ctx context.Context, inv *Invocation) SchemaIndex {
	discRes, _ := a.discoverCatalog(ctx, inv, nil)
	idx := SchemaIndex{
		Name:             a.Name,
		Version:          a.Version,
		DiscoveryState:   discRes.State,
		DiscoveryMessage: strings.TrimSpace(discRes.Message),
		Commands:         []SchemaCommandSummary{},
	}
	if a.Root == nil {
		return idx
	}
	byPath := make(map[string]SchemaCommandSummary)
	a.collectLocalSchemaCommands(a.Root, nil, false, byPath)
	if discRes.State == DiscoveryStateOK {
		a.collectDiscoveredSchemaCommands(discRes.Entries, byPath)
	}
	idx.Commands = make([]SchemaCommandSummary, 0, len(byPath))
	for _, summary := range byPath {
		idx.Commands = append(idx.Commands, summary)
	}
	sort.Slice(idx.Commands, func(i, j int) bool {
		return idx.Commands[i].Path < idx.Commands[j].Path
	})
	return idx
}

func (a *App) collectLocalSchemaCommands(
	parent *Command,
	prefix []string,
	ancestorLocal bool,
	byPath map[string]SchemaCommandSummary,
) {
	for _, sub := range a.effectiveSubcommands(parent) {
		if sub.Hidden {
			continue
		}
		subLocal := ancestorLocal || sub.LocalOnly
		if !subLocal && !hasLocalVisibleCommand(sub) {
			continue
		}
		path := append(slices.Clone(prefix), sub.Name)
		subs := a.effectiveSubcommands(sub)
		byPath[strings.Join(path, " ")] = SchemaCommandSummary{
			Path:        strings.Join(path, " "),
			Aliases:     slices.Clone(sub.Aliases),
			Short:       sub.Short,
			IsGroup:     len(subs) > 0 && sub.Run == nil,
			Annotations: sub.Annotations,
		}
		if len(subs) > 0 {
			a.collectLocalSchemaCommands(sub, path, subLocal, byPath)
		}
	}
}

func (a *App) collectDiscoveredSchemaCommands(entries []DiscoveredEntry, byPath map[string]SchemaCommandSummary) {
	for _, entry := range entries {
		if len(entry.Path) == 0 {
			continue
		}
		for depth := 1; depth < len(entry.Path); depth++ {
			prefix := entry.Path[:depth]
			key := strings.Join(prefix, " ")
			if _, exists := byPath[key]; exists {
				continue
			}
			byPath[key] = a.schemaSummaryForDiscoveredGroup(prefix)
		}
		key := strings.Join(entry.Path, " ")
		byPath[key] = a.schemaSummaryForDiscoveredEntry(entry)
	}
}

func (a *App) schemaSummaryForDiscoveredGroup(path []string) SchemaCommandSummary {
	summary := SchemaCommandSummary{
		Path:    strings.Join(path, " "),
		IsGroup: true,
	}
	if local := a.lookupLocalNode(path); local != nil {
		summary.Aliases = slices.Clone(local.Aliases)
		summary.Short = local.Short
		summary.Annotations = local.Annotations
	}
	return summary
}

func (a *App) schemaSummaryForDiscoveredEntry(entry DiscoveredEntry) SchemaCommandSummary {
	summary := SchemaCommandSummary{
		Path:    strings.Join(entry.Path, " "),
		Short:   entry.Summary,
		IsGroup: entry.Kind == discoveredKindMCPServer,
	}
	if local := a.lookupLocalNode(entry.Path); local != nil {
		summary.Aliases = slices.Clone(local.Aliases)
		if summary.Short == "" {
			summary.Short = local.Short
		}
		summary.Annotations = local.Annotations
	}
	return summary
}

func (a *App) buildDiscoveredCommandSchema(
	ctx context.Context,
	inv *Invocation,
	path, rawPath []string,
) (*CommandSchema, error) {
	if a.Root == nil {
		return nil, Configf("application has no root command")
	}
	if len(path) == 0 {
		return a.buildDiscoveredRootSchema(ctx, inv)
	}
	canonicalPath, localChain := a.canonicalizeKnownPath(path)
	if len(localChain) > 1 && isLocalChain(localChain) {
		return BuildCommandSchema(a, canonicalPath)
	}
	discRes, discErr := a.discoverCatalog(ctx, inv, canonicalPath)
	if discErr != nil || discRes.State != DiscoveryStateOK {
		return nil, discoveryError(discRes, discErr)
	}
	scoped := filterDiscoveredEntries(discRes.Entries, canonicalPath)
	if len(scoped) == 0 {
		return nil, a.unknownDiscoveredPathError(canonicalPath, rawPath)
	}
	return a.composeDiscoveredCommandSchema(canonicalPath, localChain, scoped), nil
}

func (a *App) buildDiscoveredRootSchema(ctx context.Context, inv *Invocation) (*CommandSchema, error) {
	doc, err := BuildCommandSchema(a, nil)
	if err != nil {
		return nil, err
	}
	discRes, _ := a.discoverCatalog(ctx, inv, nil)
	byPath := make(map[string]SchemaCommandSummary)
	for _, sub := range a.effectiveSubcommands(a.Root) {
		if !hasLocalVisibleCommand(sub) {
			continue
		}
		byPath[sub.Name] = SchemaCommandSummary{
			Path:        sub.Name,
			Aliases:     slices.Clone(sub.Aliases),
			Short:       sub.Short,
			IsGroup:     len(a.effectiveSubcommands(sub)) > 0 && sub.Run == nil,
			Annotations: sub.Annotations,
		}
	}
	if discRes.State == DiscoveryStateOK {
		a.addDirectDiscoveredSummaries(nil, discRes.Entries, byPath)
	}
	doc.Subcommands = sortedSummaryMapValues(byPath)
	return doc, nil
}

func (a *App) composeDiscoveredCommandSchema(
	path []string,
	localChain []*Command,
	scoped []DiscoveredEntry,
) *CommandSchema {
	exact, children := splitExactAndChildEntries(scoped, path)
	globalFlags := filterVisibleFlags(a.allGlobalFlags())
	childMap := make(map[string]SchemaCommandSummary)
	a.addDirectDiscoveredSummaries(path, children, childMap)
	subcommands := sortedSummaryMapValues(childMap)

	if len(localChain) == len(path)+1 {
		cmd := localChain[len(localChain)-1]
		cmdFlags := filterVisibleFlags(collectChainFlags(localChain))
		props, req := buildInputProperties(cmd.Args, cmdFlags, globalFlags)
		doc := &CommandSchema{
			Schema:        JSONSchemaDraft202012,
			Type:          jsonTypeObject,
			Name:          cmd.Name,
			Path:          slices.Clone(path),
			Aliases:       slices.Clone(cmd.Aliases),
			Short:         firstNonEmpty(cmd.Short, entrySummary(exact)),
			Long:          firstNonEmpty(cmd.Long, entryDetail(exact)),
			Usage:         firstNonEmpty(cmd.Synopsis(), firstEntryForm(exact)),
			Examples:      slices.Clone(cmd.Examples),
			Annotations:   cmd.Annotations,
			Properties:    props,
			Required:      req,
			Subcommands:   subcommands,
			Args:          slices.Clone(cmd.Args),
			Flags:         cmdFlags,
			GlobalFlags:   globalFlags,
			OutputFormats: []string{string(FormatTable), string(FormatJSON), string(FormatJSONL), string(FormatAuto)},
			ExitCodes:     ExitCodeDocs(),
		}
		if cmd.RequestDescriptor != nil {
			doc.RequestSchema = protoMessageToSchema(cmd.RequestDescriptor, 0, map[protoreflect.FullName]bool{})
		}
		if cmd.ResponseDescriptor != nil {
			doc.ResponseSchema = protoMessageToSchema(cmd.ResponseDescriptor, 0, map[protoreflect.FullName]bool{})
		}
		return doc
	}

	props, req := buildInputProperties(nil, nil, globalFlags)
	return &CommandSchema{
		Schema:        JSONSchemaDraft202012,
		Type:          jsonTypeObject,
		Name:          path[len(path)-1],
		Path:          slices.Clone(path),
		Short:         entrySummary(exact),
		Long:          entryDetail(exact),
		Usage:         firstEntryForm(exact),
		Properties:    props,
		Required:      req,
		Subcommands:   subcommands,
		GlobalFlags:   globalFlags,
		OutputFormats: []string{string(FormatTable), string(FormatJSON), string(FormatJSONL), string(FormatAuto)},
		ExitCodes:     ExitCodeDocs(),
	}
}

func (a *App) addDirectDiscoveredSummaries(
	prefix []string,
	entries []DiscoveredEntry,
	byPath map[string]SchemaCommandSummary,
) {
	nextDepth := len(prefix) + 1
	for _, entry := range entries {
		if len(entry.Path) < nextDepth {
			continue
		}
		childPath := entry.Path[:nextDepth]
		key := strings.Join(childPath, " ")
		if len(entry.Path) == nextDepth {
			byPath[key] = a.schemaSummaryForDiscoveredEntry(entry)
			continue
		}
		if _, exists := byPath[key]; !exists {
			byPath[key] = a.schemaSummaryForDiscoveredGroup(childPath)
		}
	}
}

func (a *App) canonicalizeKnownPath(path []string) ([]string, []*Command) {
	cur := a.Root
	chain := []*Command{cur}
	canonical := make([]string, 0, len(path))
	for i, tok := range path {
		next := findInSlice(a.effectiveSubcommands(cur), tok)
		if next == nil {
			canonical = append(canonical, path[i:]...)
			return canonical, nil
		}
		cur = next
		chain = append(chain, next)
		canonical = append(canonical, next.Name)
	}
	return canonical, chain
}

func (a *App) lookupLocalNode(path []string) *Command {
	cur := a.Root
	for _, tok := range path {
		next := findInSlice(a.effectiveSubcommands(cur), tok)
		if next == nil {
			return nil
		}
		cur = next
	}
	return cur
}

func sortedSummaryMapValues(byPath map[string]SchemaCommandSummary) []SchemaCommandSummary {
	if len(byPath) == 0 {
		return nil
	}
	out := make([]SchemaCommandSummary, 0, len(byPath))
	for _, summary := range byPath {
		out = append(out, summary)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func entrySummary(e *DiscoveredEntry) string {
	if e == nil {
		return ""
	}
	return e.Summary
}

func entryDetail(e *DiscoveredEntry) string {
	if e == nil {
		return ""
	}
	return e.Detail
}

func firstEntryForm(e *DiscoveredEntry) string {
	if e == nil || len(e.Forms) == 0 {
		return ""
	}
	return strings.TrimSpace(e.Forms[0])
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func walkSchemaCommands(app *App, parent *Command, prefix []string, out *[]SchemaCommandSummary) {
	for _, sub := range app.effectiveSubcommands(parent) {
		if sub.Hidden {
			continue
		}
		path := append(slices.Clone(prefix), sub.Name)
		subs := app.effectiveSubcommands(sub)
		*out = append(*out, SchemaCommandSummary{
			Path:        strings.Join(path, " "),
			Aliases:     slices.Clone(sub.Aliases),
			Short:       sub.Short,
			IsGroup:     len(subs) > 0 && sub.Run == nil,
			Annotations: sub.Annotations,
		})
		if len(subs) > 0 {
			walkSchemaCommands(app, sub, path, out)
		}
	}
}

func lookupEffectiveChain(app *App, path []string) ([]*Command, []string, error) {
	cur := app.Root
	chain := []*Command{cur}
	resolved := make([]string, 0, len(path))
	for _, tok := range path {
		subs := app.effectiveSubcommands(cur)
		next := findInSlice(subs, tok)
		if next == nil {
			return nil, nil, app.unknownSubcommandError(cur, app.fullPath(resolved), tok)
		}
		cur = next
		chain = append(chain, next)
		resolved = append(resolved, next.Name)
	}
	return chain, resolved, nil
}

func buildDirectSummaries(app *App, cmd *Command, prefix []string) []SchemaCommandSummary {
	subs := app.effectiveSubcommands(cmd)
	if len(subs) == 0 {
		return nil
	}
	var out []SchemaCommandSummary
	for _, sub := range subs {
		if sub.Hidden {
			continue
		}
		path := append(slices.Clone(prefix), sub.Name)
		out = append(out, SchemaCommandSummary{
			Path:        strings.Join(path, " "),
			Aliases:     slices.Clone(sub.Aliases),
			Short:       sub.Short,
			IsGroup:     len(app.effectiveSubcommands(sub)) > 0 && sub.Run == nil,
			Annotations: sub.Annotations,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func filterVisibleFlags(specs []FlagSpec) []FlagSpec {
	var out []FlagSpec
	for _, s := range specs {
		if !s.Hidden {
			out = append(out, s)
		}
	}
	return out
}

func buildInputProperties(args []ArgSpec, cmdFlags, globalFlags []FlagSpec) (map[string]*JSONSchema, []string) {
	props := make(map[string]*JSONSchema, len(args)+len(cmdFlags)+len(globalFlags))
	reqSet := make(map[string]bool)
	for _, arg := range args {
		props[arg.Name] = argSpecToJSONSchema(arg)
		if arg.Required {
			reqSet[arg.Name] = true
		}
	}
	for _, f := range cmdFlags {
		if _, exists := props[f.Name]; !exists {
			props[f.Name] = flagSpecToJSONSchema(f)
		}
		if f.Required {
			reqSet[f.Name] = true
		}
	}
	for _, f := range globalFlags {
		if _, exists := props[f.Name]; !exists {
			props[f.Name] = flagSpecToJSONSchema(f)
		}
		if f.Required {
			reqSet[f.Name] = true
		}
	}
	required := make([]string, 0, len(reqSet))
	for name := range reqSet {
		required = append(required, name)
	}
	slices.Sort(required)
	return props, required
}

func argSpecToJSONSchema(arg ArgSpec) *JSONSchema {
	elem := scalarTypeSchema(arg.EffectiveType(), arg.Description, "", arg.Enum)
	if arg.Variadic {
		return &JSONSchema{
			Type:        jsonTypeArray,
			Description: arg.Description,
			Items:       elem,
		}
	}
	return elem
}

func flagSpecToJSONSchema(f FlagSpec) *JSONSchema {
	t := f.EffectiveType()
	switch t {
	case FlagStringList:
		return &JSONSchema{
			Type:        jsonTypeArray,
			Description: f.Description,
			Default:     f.Default,
			Items:       &JSONSchema{Type: jsonTypeString, Enum: slices.Clone(f.Enum)},
		}
	case FlagStringMap:
		return &JSONSchema{
			Type:                 jsonTypeObject,
			Description:          f.Description,
			AdditionalProperties: &JSONSchema{Type: jsonTypeString},
		}
	default:
		s := scalarTypeSchema(t, f.Description, f.Default, f.Enum)
		if f.Repeatable {
			return &JSONSchema{
				Type:        jsonTypeArray,
				Description: f.Description,
				Items:       s,
			}
		}
		return s
	}
}

func scalarTypeSchema(t FlagType, desc, def string, enum []string) *JSONSchema {
	s := &JSONSchema{
		Description: desc,
		Default:     def,
		Enum:        slices.Clone(enum),
	}
	switch t {
	case FlagBool, FlagExplicitBool:
		s.Type = jsonTypeBoolean
	case FlagInt, FlagInt32, FlagInt64:
		s.Type = jsonTypeInteger
	case FlagFloat:
		s.Type = jsonTypeNumber
	case FlagDuration:
		s.Type = jsonTypeString
		s.Format = "duration"
	case FlagTimestamp:
		s.Type = jsonTypeString
		s.Format = "date-time"
	case FlagString, FlagStringList, FlagStringMap:
		s.Type = jsonTypeString
	default:
		s.Type = jsonTypeString
	}
	return s
}

func protoMessageToSchema(md protoreflect.MessageDescriptor, depth int, seen map[protoreflect.FullName]bool) *JSONSchema {
	if md == nil {
		return nil
	}
	if depth >= maxProtoSchemaDepth || seen[md.FullName()] {
		return &JSONSchema{Type: jsonTypeObject, Description: string(md.FullName())}
	}
	seen[md.FullName()] = true
	defer delete(seen, md.FullName())

	fds := md.Fields()
	props := make(map[string]*JSONSchema, fds.Len())
	for i := range fds.Len() {
		fd := fds.Get(i)
		props[string(fd.Name())] = protoFieldToSchema(fd, depth+1, seen)
	}
	return &JSONSchema{
		Schema:     conditionalRootDialect(depth),
		Type:       jsonTypeObject,
		Properties: props,
	}
}

func conditionalRootDialect(depth int) string {
	if depth == 0 {
		return JSONSchemaDraft202012
	}
	return ""
}

func protoFieldToSchema(fd protoreflect.FieldDescriptor, depth int, seen map[protoreflect.FullName]bool) *JSONSchema {
	if fd.IsMap() {
		return &JSONSchema{
			Type:                 jsonTypeObject,
			AdditionalProperties: protoScalarToSchema(fd.MapValue(), depth, seen),
		}
	}
	elem := protoScalarToSchema(fd, depth, seen)
	if fd.IsList() {
		return &JSONSchema{Type: jsonTypeArray, Items: elem}
	}
	return elem
}

func protoScalarToSchema(fd protoreflect.FieldDescriptor, depth int, seen map[protoreflect.FullName]bool) *JSONSchema {
	switch fd.Kind() {
	case protoreflect.BoolKind:
		return &JSONSchema{Type: jsonTypeBoolean}
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return &JSONSchema{Type: jsonTypeInteger}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		// protojson encodes 64-bit integers as base-10 strings.
		return &JSONSchema{Type: jsonTypeString, Format: "int64"}
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return &JSONSchema{Type: jsonTypeNumber}
	case protoreflect.BytesKind:
		return &JSONSchema{Type: jsonTypeString, Format: "byte"}
	case protoreflect.EnumKind:
		return &JSONSchema{Type: jsonTypeString, Enum: protoEnumNames(fd)}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return protoMessageKindToSchema(fd.Message(), depth, seen)
	default:
		return &JSONSchema{Type: jsonTypeString}
	}
}

func protoMessageKindToSchema(md protoreflect.MessageDescriptor, depth int, seen map[protoreflect.FullName]bool) *JSONSchema {
	switch md.FullName() {
	case wktTimestamp:
		return &JSONSchema{Type: jsonTypeString, Format: "date-time"}
	case wktDuration:
		return &JSONSchema{Type: jsonTypeString, Format: "duration"}
	default:
		if isWellKnownScalar(md) {
			if inner := md.Fields().ByName("value"); inner != nil {
				return protoScalarToSchema(inner, depth, seen)
			}
		}
		return protoMessageToSchema(md, depth, seen)
	}
}

func protoEnumNames(fd protoreflect.FieldDescriptor) []string {
	if fd.Kind() != protoreflect.EnumKind {
		return nil
	}
	ed := fd.Enum()
	vals := ed.Values()
	names := make([]string, 0, vals.Len())
	for i := range vals.Len() {
		ev := vals.Get(i)
		if ev.Number() != 0 {
			names = append(names, string(ev.Name()))
		}
	}
	if len(names) == 0 {
		for i := range vals.Len() {
			names = append(names, string(vals.Get(i).Name()))
		}
	}
	return names
}

func enumValuesForField(fd protoreflect.FieldDescriptor) []string {
	if fd.Kind() != protoreflect.EnumKind {
		return nil
	}
	ed := fd.Enum()
	vals := ed.Values()
	names := make([]string, 0, vals.Len())
	for i := range vals.Len() {
		ev := vals.Get(i)
		if ev.Number() != 0 {
			names = append(names, strings.ToLower(EnumShortName(ed, ev.Number())))
		}
	}
	return names
}
