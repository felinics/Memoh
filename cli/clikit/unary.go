package clikit

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	fieldPageToken      = "page_token"
	fieldNextPageToken  = "next_page_token"
	fieldPrevPageToken  = "prev_page_token" //nolint:gosec // G101: Protobuf pagination field name, not a credential.
	fieldPageSize       = "page_size"
	fieldIdempotencyKey = "idempotency_key"

	flagData      = "data"
	flagPageSize  = "page-size"
	flagPageToken = "page-token"
	flagCursor    = "cursor"
	flagAll       = "all"
	flagMaxItems  = "max-items"
	flagDryRun    = "dry-run"
	maxAutoPages  = 1000
)

// UnaryOption customizes a command built by Unary.
type UnaryOption func(*unaryConfig)

// DryRunResult is the structured preview emitted when --dry-run is active on a Unary command.
type DryRunResult struct {
	// DryRun is always true.
	DryRun bool `json:"dry_run"`
	// Command is the full command path being previewed.
	Command string `json:"command"`
	// Request is the bound protojson request body.
	Request jsontext.Value `json:"request"`
}

type unaryConfig struct {
	args              []string
	optionalArgs      []string
	required          []string
	hidden            []string
	defaults          map[string]string
	prepare           []func(context.Context, *Invocation, proto.Message) error
	render            func(*Invocation, proto.Message) error
	before            func(context.Context, *Invocation) error
	aliases           []string
	long              string
	examples          []string
	annotations       Annotations
	disableDryRun     bool
	extraFlags        []FlagSpec
	autoIdempotency   bool
	idempotencyPrefix string
}

type unaryFieldFlag struct {
	fieldName string
	flagName  string
}

type unarySpec struct {
	req         protoreflect.MessageDescriptor
	res         protoreflect.MessageDescriptor
	cfg         *unaryConfig
	fieldFlags  []unaryFieldFlag
	flagSpecs   []FlagSpec
	argSpecs    []ArgSpec
	paged       bool
	pageSizeFD  protoreflect.FieldDescriptor
	listFieldFD protoreflect.FieldDescriptor
	dryRun      bool
}

type pageCallResult struct {
	res       proto.Message
	truncated bool
	limit     int
}

// Args maps required positional arguments, in order, onto request fields. A repeated field in
// the last position consumes all remaining arguments.
func Args(fields ...string) UnaryOption {
	return func(c *unaryConfig) { c.args = append(c.args, fields...) }
}

// OptionalArgs maps optional trailing positional arguments onto request fields.
func OptionalArgs(fields ...string) UnaryOption {
	return func(c *unaryConfig) { c.optionalArgs = append(c.optionalArgs, fields...) }
}

// Require marks request fields that must be populated before the RPC is sent.
func Require(fields ...string) UnaryOption {
	return func(c *unaryConfig) { c.required = append(c.required, fields...) }
}

// Hide stops request fields from being exposed as flags.
func Hide(fields ...string) UnaryOption {
	return func(c *unaryConfig) { c.hidden = append(c.hidden, fields...) }
}

// Default assigns a request field value applied before --data, flags, and positional arguments.
func Default(field, value string) UnaryOption {
	return func(c *unaryConfig) {
		if c.defaults == nil {
			c.defaults = map[string]string{}
		}
		c.defaults[field] = value
	}
}

// Aliases sets alternative names for the command.
func Aliases(names ...string) UnaryOption {
	return func(c *unaryConfig) { c.aliases = append(c.aliases, names...) }
}

// Long sets the command's long help text.
func Long(text string) UnaryOption {
	return func(c *unaryConfig) { c.long = text }
}

// Examples appends sample invocations displayed in help and schema output.
func Examples(examples ...string) UnaryOption {
	return func(c *unaryConfig) { c.examples = append(c.examples, examples...) }
}

// Annotate sets declarative behavioral annotations on the generated command.
func Annotate(a Annotations) UnaryOption {
	return func(c *unaryConfig) { c.annotations = a }
}

// ExtraFlagSpecs appends declarative custom flags to the generated command.
func ExtraFlagSpecs(specs ...FlagSpec) UnaryOption {
	return func(c *unaryConfig) { c.extraFlags = append(c.extraFlags, specs...) }
}

// OutputFileFlag adds a string flag for specifying a destination output file path.
func OutputFileFlag(flagName, desc string) UnaryOption {
	if desc == "" {
		desc = "destination file path"
	}
	return ExtraFlagSpecs(FlagSpec{
		Name:        flagName,
		Type:        FlagString,
		Description: desc,
	})
}

// AutoIdempotencyKey populates an unset idempotency_key string field on the request with a
// generated key prefixed by prefix before required-field validation and execution.
func AutoIdempotencyKey(prefix string) UnaryOption {
	return func(c *unaryConfig) {
		c.autoIdempotency = true
		c.idempotencyPrefix = prefix
	}
}

// Prepare registers a hook that mutates the typed request after flag binding and before sending.
func Prepare[M proto.Message](fn func(ctx context.Context, inv *Invocation, req M) error) UnaryOption {
	return func(c *unaryConfig) {
		c.prepare = append(c.prepare, func(ctx context.Context, inv *Invocation, m proto.Message) error {
			typed, ok := m.(M)
			if !ok {
				return fmt.Errorf("prepare hook: unexpected request type %T", m)
			}
			return fn(ctx, inv, typed)
		})
	}
}

// Render replaces default response rendering with a typed renderer.
func Render[M proto.Message](fn func(inv *Invocation, res M) error) UnaryOption {
	return func(c *unaryConfig) {
		c.render = func(inv *Invocation, m proto.Message) error {
			typed, ok := m.(M)
			if !ok {
				return fmt.Errorf("render hook: unexpected response type %T", m)
			}
			return fn(inv, typed)
		}
	}
}

// Unary builds an immutable, stateless leaf command for a unary RPC. Request fields are
// exposed as declarative kebab-case FlagSpecs, positional mappings become ArgSpecs, --data
// accepts protojson (inline, @file, or - for stdin), keyset-paginated RPCs gain --page-size,
// --page-token, --cursor, --all, and --max-items, and mutating RPCs gain --dry-run previews.
func Unary[C, R any, Req interface {
	*R
	proto.Message
}, Res proto.Message](
	name, short string,
	client func(ctx context.Context, inv *Invocation) (C, error),
	method func(C, context.Context, Req) (Res, error),
	opts ...UnaryOption,
) *Command {
	cfg := &unaryConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	var zeroRes Res
	reqDesc := Req(new(R)).ProtoReflect().Descriptor()
	resDesc := zeroRes.ProtoReflect().Descriptor()
	spec := newUnarySpec(reqDesc, resDesc, cfg)
	ann := cfg.annotations
	if spec.dryRun {
		ann.SupportsDryRun = true
	}
	return &Command{
		Name:               name,
		Aliases:            slices.Clone(cfg.aliases),
		Short:              short,
		Long:               cfg.long,
		Examples:           slices.Clone(cfg.examples),
		Flags:              spec.flagSpecs,
		Args:               spec.argSpecs,
		Annotations:        ann,
		Before:             cfg.before,
		RequestDescriptor:  reqDesc,
		ResponseDescriptor: resDesc,
		Run: func(ctx context.Context, inv *Invocation) error {
			return spec.run(ctx, inv, func() proto.Message { return Req(new(R)) }, func(ctx context.Context, inv *Invocation, req proto.Message) (proto.Message, error) {
				c, err := client(ctx, inv)
				if err != nil {
					return nil, err
				}
				typed, ok := req.(Req)
				if !ok {
					return nil, fmt.Errorf("unexpected request type %T", req)
				}
				return method(c, WithReadOnly(ctx, ann.ReadOnly), typed)
			})
		},
	}
}

// SetField parses value according to the named field's type and assigns it to m. Repeated
// fields accept comma-separated values and map fields accept key=value pairs.
func SetField(m proto.Message, name, value string) error {
	msg := m.ProtoReflect()
	fd := msg.Descriptor().Fields().ByName(protoreflect.Name(name))
	if fd == nil {
		return fmt.Errorf("%s has no field %q", msg.Descriptor().FullName(), name)
	}
	return assign(msg, fd, []string{value}, true)
}

// HasField reports whether the named field exists on m's descriptor.
func HasField(m proto.Message, name string) bool {
	return m.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(name)) != nil
}

// ParseEnum resolves an enum value by full name, short name (case-insensitive), or number.
func ParseEnum(ed protoreflect.EnumDescriptor, raw string) (protoreflect.EnumNumber, error) {
	want := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(raw), "-", "_"))
	values := ed.Values()
	if ev := values.ByName(protoreflect.Name(want)); ev != nil {
		return ev.Number(), nil
	}
	if ev := values.ByName(protoreflect.Name(enumPrefix(ed) + want)); ev != nil {
		return ev.Number(), nil
	}
	if n, err := strconv.ParseInt(want, 10, 32); err == nil {
		if ev := values.ByNumber(protoreflect.EnumNumber(n)); ev != nil {
			return ev.Number(), nil
		}
	}
	return 0, fmt.Errorf("unknown %s value %q", ed.Name(), raw)
}

// ParseTime parses an RFC 3339 timestamp, a YYYY-MM-DD date, or a signed Go duration relative
// to now (for example 72h or -24h).
func ParseTime(raw string, now time.Time) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts, nil
	}
	if ts, err := time.Parse(time.DateOnly, raw); err == nil {
		return ts, nil
	}
	if d, err := time.ParseDuration(raw); err == nil {
		return now.Add(d), nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q (want RFC 3339, YYYY-MM-DD, or a duration such as 72h)", raw)
}

// KebabCase converts a snake_case field name into a kebab-case flag name.
func KebabCase(name string) string {
	return strings.ReplaceAll(name, "_", "-")
}

func newUnarySpec(req, res protoreflect.MessageDescriptor, cfg *unaryConfig) *unarySpec {
	validateUnaryFieldNames(req, cfg)
	tokenFD := req.Fields().ByName(fieldPageToken)
	nextFD := res.Fields().ByName(fieldNextPageToken)
	paged := tokenFD != nil && nextFD != nil && tokenFD.Kind() == protoreflect.StringKind
	dryRun := cfg.annotations.SupportsDryRun || (!cfg.annotations.ReadOnly && !cfg.disableDryRun)
	if req.Fields().ByName("dry_run") != nil && !slices.Contains(cfg.hidden, "dry_run") {
		dryRun = false
	}
	s := &unarySpec{
		req:         req,
		res:         res,
		cfg:         cfg,
		paged:       paged,
		pageSizeFD:  req.Fields().ByName(fieldPageSize),
		listFieldFD: primaryRepeatedMessageField(res),
		dryRun:      dryRun,
	}
	s.argSpecs = s.buildArgSpecs()
	s.flagSpecs = s.buildFlagSpecs()
	return s
}

func validateUnaryFieldNames(req protoreflect.MessageDescriptor, cfg *unaryConfig) {
	for _, name := range slices.Concat(cfg.args, cfg.optionalArgs, cfg.required, cfg.hidden) {
		if req.Fields().ByName(protoreflect.Name(name)) == nil {
			panic(fmt.Sprintf("clikit: %s has no field %q", req.FullName(), name))
		}
	}
	for name := range cfg.defaults {
		if req.Fields().ByName(protoreflect.Name(name)) == nil {
			panic(fmt.Sprintf("clikit: %s has no field %q", req.FullName(), name))
		}
	}
}

func (s *unarySpec) buildArgSpecs() []ArgSpec {
	total := len(s.cfg.args) + len(s.cfg.optionalArgs)
	if total == 0 {
		return nil
	}
	out := make([]ArgSpec, 0, total)
	all := slices.Concat(s.cfg.args, s.cfg.optionalArgs)
	for i, name := range all {
		fd := s.req.Fields().ByName(protoreflect.Name(name))
		out = append(out, ArgSpec{
			Name:        name,
			Description: fieldHelp(fd),
			Required:    i < len(s.cfg.args),
			Variadic:    i == len(all)-1 && fd.IsList(),
			Type:        scalarFlagTypeForField(fd),
			Enum:        enumValuesForField(fd),
			protoEnum:   fd.Enum(),
		})
	}
	return out
}

func (s *unarySpec) buildFlagSpecs() []FlagSpec {
	seen := make(map[string]bool)
	var specs []FlagSpec
	addFlag := func(f FlagSpec) {
		if seen[f.Name] {
			return
		}
		seen[f.Name] = true
		specs = append(specs, f)
	}

	s.collectRequestFieldFlags(addFlag)
	addFlag(FlagSpec{
		Name:        flagData,
		Type:        FlagString,
		Description: "request body as protojson (inline, @file, or - for stdin)",
	})
	if s.paged {
		s.collectPagingFlags(addFlag)
	}
	if s.dryRun {
		addFlag(FlagSpec{
			Name:        flagDryRun,
			Type:        FlagBool,
			Description: "validate and preview the request without calling the server",
		})
	}
	for _, extra := range s.cfg.extraFlags {
		addFlag(extra)
	}
	return specs
}

func (s *unarySpec) collectRequestFieldFlags(addFlag func(FlagSpec)) {
	fields := s.req.Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		name := string(fd.Name())
		if slices.Contains(s.cfg.hidden, name) || !flaggable(fd) {
			continue
		}
		if s.paged && (name == fieldPageToken || (s.pageSizeFD != nil && fd == s.pageSizeFD)) {
			continue
		}
		flagName := KebabCase(name)
		s.fieldFlags = append(s.fieldFlags, unaryFieldFlag{fieldName: name, flagName: flagName})
		addFlag(FlagSpec{
			Name:        flagName,
			Type:        flagTypeForField(fd),
			Description: fieldHelp(fd),
			Repeatable:  fd.IsList() || fd.IsMap(),
			Enum:        enumValuesForField(fd),
			protoEnum:   fd.Enum(),
		})
	}
}

func (s *unarySpec) collectPagingFlags(addFlag func(FlagSpec)) {
	if s.pageSizeFD != nil {
		addFlag(FlagSpec{
			Name:        flagPageSize,
			Type:        FlagInt,
			Description: "maximum items per page",
		})
	}
	addFlag(FlagSpec{
		Name:        flagPageToken,
		Type:        FlagString,
		Description: "opaque cursor returned as next_page_token or prev_page_token",
	})
	addFlag(FlagSpec{
		Name:        flagCursor,
		Type:        FlagString,
		Description: "alias for --page-token",
	})
	addFlag(FlagSpec{
		Name:        flagAll,
		Type:        FlagBool,
		Description: "follow next_page_token until every page is fetched",
	})
	addFlag(FlagSpec{
		Name:        flagMaxItems,
		Type:        FlagInt,
		Description: "maximum total items to return (0 for unlimited)",
	})
}

func (s *unarySpec) run(
	ctx context.Context,
	inv *Invocation,
	newReq func() proto.Message,
	invoke func(context.Context, *Invocation, proto.Message) (proto.Message, error),
) error {
	req := newReq()
	if err := s.apply(inv, req); err != nil {
		return err
	}
	for _, hook := range s.cfg.prepare {
		if err := hook(ctx, inv, req); err != nil {
			return err
		}
	}
	if s.cfg.autoIdempotency {
		applyAutoIdempotencyKey(req, s.cfg.idempotencyPrefix)
	}
	if err := s.checkRequired(req); err != nil {
		return err
	}
	if s.dryRun && inv.Bool(flagDryRun) {
		return printDryRun(inv, req)
	}
	maxItems := inv.Int(flagMaxItems)
	if maxItems < 0 {
		return Usagef("--%s must be non-negative", flagMaxItems)
	}
	call := func(c context.Context, r proto.Message) (proto.Message, error) {
		return invoke(c, inv, r)
	}
	if s.paged && inv.Bool(flagAll) && inv.Format() == FormatJSONL && s.cfg.render == nil {
		return s.streamAllJSONL(ctx, inv, req, maxItems, call)
	}
	return s.callAndRender(ctx, inv, req, maxItems, call)
}

func (s *unarySpec) apply(inv *Invocation, req proto.Message) error {
	msg := req.ProtoReflect()
	for name, val := range s.cfg.defaults {
		if err := SetField(req, name, val); err != nil {
			return err
		}
	}
	if data := inv.String(flagData); data != "" {
		if err := mergeData(inv.Stdin, data, req); err != nil {
			return err
		}
	}
	for _, ff := range s.fieldFlags {
		vals := inv.FlagValues(ff.flagName)
		if len(vals) == 0 {
			continue
		}
		fd := msg.Descriptor().Fields().ByName(protoreflect.Name(ff.fieldName))
		if err := assign(msg, fd, vals, true); err != nil {
			return Usagef("--%s: %v", ff.flagName, err)
		}
	}
	if err := s.applyPositional(msg, inv.Args); err != nil {
		return err
	}
	return s.applyPaging(inv, msg)
}

func (s *unarySpec) applyPositional(msg protoreflect.Message, args []string) error {
	names := slices.Concat(s.cfg.args, s.cfg.optionalArgs)
	for i, name := range names {
		if i >= len(args) {
			break
		}
		fd := msg.Descriptor().Fields().ByName(protoreflect.Name(name))
		vals := []string{args[i]}
		if fd.IsList() && i == len(names)-1 {
			vals = args[i:]
		}
		if err := assign(msg, fd, vals, false); err != nil {
			return Usagef("argument <%s>: %v", name, err)
		}
	}
	return nil
}

func (s *unarySpec) applyPaging(inv *Invocation, msg protoreflect.Message) error {
	if !s.paged {
		return nil
	}
	pageSize := inv.Int(flagPageSize)
	if pageSize < 0 {
		return Usagef("--%s must be non-negative", flagPageSize)
	}
	if pageSize > 0 && s.pageSizeFD != nil {
		if err := setScalar(msg, s.pageSizeFD, strconv.Itoa(pageSize)); err != nil {
			return Usagef("--%s: %v", flagPageSize, err)
		}
	}
	token, err := resolvePageToken(inv)
	if err != nil {
		return err
	}
	if token != "" {
		msg.Set(msg.Descriptor().Fields().ByName(fieldPageToken), protoreflect.ValueOfString(token))
	}
	return nil
}

func resolvePageToken(inv *Invocation) (string, error) {
	pt := inv.String(flagPageToken)
	cur := inv.String(flagCursor)
	if inv.FlagSet(flagPageToken) && inv.FlagSet(flagCursor) && pt != cur {
		return "", UsageWithHint(
			"cannot combine --page-token and --cursor with different values",
			"pass only one of --page-token or --cursor",
		)
	}
	if pt != "" {
		return pt, nil
	}
	return cur, nil
}

func (s *unarySpec) checkRequired(req proto.Message) error {
	msg := req.ProtoReflect()
	for _, name := range s.cfg.required {
		fd := msg.Descriptor().Fields().ByName(protoreflect.Name(name))
		if !msg.Has(fd) {
			flagName := KebabCase(name)
			return UsageWithHint(
				fmt.Sprintf("--%s is required", flagName),
				fmt.Sprintf("provide --%s <value> or include %q in --data", flagName, name),
			)
		}
	}
	return nil
}

// The server anchors next_page_token to the last item it returns. Trimming an
// oversized page locally would skip the undisplayed items on the next request.
func (s *unarySpec) limitPageSize(msg protoreflect.Message, remaining int) {
	if remaining <= 0 || remaining > math.MaxInt32 || !s.paged || s.listFieldFD == nil {
		return
	}
	fd := s.pageSizeFD
	if fd == nil || fd.IsList() || fd.Kind() != protoreflect.Int32Kind {
		return
	}
	if size := msg.Get(fd).Int(); size == 0 || size > int64(remaining) {
		msg.Set(fd, protoreflect.ValueOfInt32(int32(remaining)))
	}
}

func (s *unarySpec) streamAllJSONL(
	ctx context.Context,
	inv *Invocation,
	req proto.Message,
	maxItems int,
	call func(context.Context, proto.Message) (proto.Message, error),
) error {
	msg := req.ProtoReflect()
	tokenFD := msg.Descriptor().Fields().ByName(fieldPageToken)
	nextFD := s.res.Fields().ByName(fieldNextPageToken)
	emitted := 0
	for range maxAutoPages {
		s.limitPageSize(msg, maxItems-emitted)
		page, err := call(ctx, req)
		if err != nil {
			return err
		}
		nextTok := page.ProtoReflect().Get(nextFD).String()
		stopped, err := s.emitJSONLPage(inv, page, maxItems, &emitted)
		if err != nil {
			return err
		}
		if stopped {
			warnTruncated(inv, maxItems, nextTok)
			return nil
		}
		if nextTok == "" {
			return nil
		}
		msg.Set(tokenFD, protoreflect.ValueOfString(nextTok))
	}
	warnTruncated(inv, emitted, msg.Get(tokenFD).String())
	return nil
}

func (s *unarySpec) emitJSONLPage(inv *Invocation, page proto.Message, maxItems int, emitted *int) (bool, error) {
	if s.listFieldFD == nil {
		if maxItems > 0 && *emitted >= maxItems {
			return true, nil
		}
		if err := inv.Printer.writeJSONLLine(page); err != nil {
			return false, err
		}
		*emitted++
		return maxItems > 0 && *emitted >= maxItems, nil
	}
	list := page.ProtoReflect().Get(s.listFieldFD).List()
	for i := range list.Len() {
		if maxItems > 0 && *emitted >= maxItems {
			return true, nil
		}
		if err := inv.Printer.writeJSONLLine(list.Get(i).Message().Interface()); err != nil {
			return false, err
		}
		*emitted++
	}
	if maxItems > 0 && *emitted >= maxItems {
		nextFD := page.ProtoReflect().Descriptor().Fields().ByName(fieldNextPageToken)
		if nextFD != nil && page.ProtoReflect().Get(nextFD).String() != "" {
			return true, nil
		}
	}
	return false, nil
}

func (s *unarySpec) callAndRender(
	ctx context.Context,
	inv *Invocation,
	req proto.Message,
	maxItems int,
	call func(context.Context, proto.Message) (proto.Message, error),
) error {
	pcr, err := s.fetchBuffered(ctx, inv, req, maxItems, call)
	if err != nil {
		return err
	}
	if s.cfg.render != nil {
		return s.cfg.render(inv, pcr.res)
	}
	if pcr.truncated {
		return renderTruncatedResponse(inv, pcr)
	}
	return inv.Print(pcr.res)
}

func (s *unarySpec) fetchBuffered(
	ctx context.Context,
	inv *Invocation,
	req proto.Message,
	maxItems int,
	call func(context.Context, proto.Message) (proto.Message, error),
) (pageCallResult, error) {
	s.limitPageSize(req.ProtoReflect(), maxItems)
	res, err := call(ctx, req)
	if err != nil {
		return pageCallResult{}, err
	}
	if !s.paged || !inv.Bool(flagAll) {
		truncated := s.trimList(res, maxItems)
		if !truncated && s.paged && maxItems > 0 && s.itemCount(res) == maxItems {
			nextFD := s.res.Fields().ByName(fieldNextPageToken)
			truncated = res.ProtoReflect().Get(nextFD).String() != ""
		}
		return pageCallResult{res: res, truncated: truncated, limit: maxItems}, nil
	}
	return s.fetchAllBuffered(ctx, req, res, maxItems, call)
}

func (s *unarySpec) fetchAllBuffered(
	ctx context.Context,
	req, res proto.Message,
	maxItems int,
	call func(context.Context, proto.Message) (proto.Message, error),
) (pageCallResult, error) {
	msg := req.ProtoReflect()
	tokenFD := msg.Descriptor().Fields().ByName(fieldPageToken)
	nextFD := res.ProtoReflect().Descriptor().Fields().ByName(fieldNextPageToken)
	prevFD := res.ProtoReflect().Descriptor().Fields().ByName(fieldPrevPageToken)
	for range maxAutoPages {
		token := res.ProtoReflect().Get(nextFD).String()
		if token == "" {
			break
		}
		if maxItems > 0 {
			remaining := maxItems - s.itemCount(res)
			if remaining <= 0 {
				break
			}
			s.limitPageSize(msg, remaining)
		}
		msg.Set(tokenFD, protoreflect.ValueOfString(token))
		page, err := call(ctx, req)
		if err != nil {
			return pageCallResult{}, err
		}
		res.ProtoReflect().Clear(nextFD)
		proto.Merge(res, page)
	}
	truncated := s.trimList(res, maxItems) || res.ProtoReflect().Get(nextFD).String() != ""
	if !truncated {
		res.ProtoReflect().Clear(nextFD)
		if prevFD != nil {
			res.ProtoReflect().Clear(prevFD)
		}
	}
	return pageCallResult{res: res, truncated: truncated, limit: maxItems}, nil
}

func (s *unarySpec) itemCount(res proto.Message) int {
	if s.listFieldFD == nil {
		return 0
	}
	return res.ProtoReflect().Get(s.listFieldFD).List().Len()
}

func (s *unarySpec) trimList(res proto.Message, maxItems int) bool {
	if maxItems <= 0 || s.listFieldFD == nil {
		return false
	}
	list := res.ProtoReflect().Mutable(s.listFieldFD).List()
	if list.Len() <= maxItems {
		return false
	}
	list.Truncate(maxItems)
	return true
}

func renderTruncatedResponse(inv *Invocation, pcr pageCallResult) error {
	nextTok := ""
	if fd := pcr.res.ProtoReflect().Descriptor().Fields().ByName(fieldNextPageToken); fd != nil {
		nextTok = pcr.res.ProtoReflect().Get(fd).String()
	}
	if inv.Format() == FormatJSON {
		raw, err := augmentTruncatedJSON(pcr.res)
		if err != nil {
			return err
		}
		return inv.Print(jsontext.Value(raw))
	}
	if err := inv.Print(pcr.res); err != nil {
		return err
	}
	warnTruncated(inv, pcr.limit, nextTok)
	return nil
}

func augmentTruncatedJSON(m proto.Message) ([]byte, error) {
	raw, err := marshalProtoRaw(m)
	if err != nil {
		return nil, err
	}
	var obj map[string]jsontext.Value
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	obj["truncated"] = jsontext.Value("true")
	return json.Marshal(obj, json.Deterministic(true))
}

func warnTruncated(inv *Invocation, limit int, nextToken string) {
	if nextToken != "" {
		inv.Infof("results truncated at %d item(s); pass --page-token %q to continue", limit, nextToken)
		return
	}
	inv.Infof("results truncated at %d item(s)", limit)
}

func printDryRun(inv *Invocation, req proto.Message) error {
	raw, err := marshalProtoRaw(req)
	if err != nil {
		return err
	}
	dr := DryRunResult{
		DryRun:  true,
		Command: inv.App.fullPath(inv.Path),
		Request: jsontext.Value(raw),
	}
	view := Fields{
		{Key: "dry_run", Value: boolTrue},
		{Key: "command", Value: dr.Command},
		{Key: "request", Value: string(raw)},
	}
	return inv.Print(Result{Data: dr, View: view})
}

func applyAutoIdempotencyKey(req proto.Message, prefix string) {
	msg := req.ProtoReflect()
	fd := msg.Descriptor().Fields().ByName(fieldIdempotencyKey)
	if fd == nil || fd.Kind() != protoreflect.StringKind || fd.IsList() || fd.IsMap() {
		return
	}
	if msg.Get(fd).String() != "" {
		return
	}
	msg.Set(fd, protoreflect.ValueOfString(NewIdempotencyKey(prefix)))
}

func flagTypeForField(fd protoreflect.FieldDescriptor) FlagType {
	if fd.IsMap() {
		return FlagStringMap
	}
	if fd.IsList() {
		return FlagStringList
	}
	return scalarFlagTypeForField(fd)
}

func scalarFlagTypeForField(fd protoreflect.FieldDescriptor) FlagType {
	switch fd.Kind() {
	case protoreflect.BoolKind:
		return FlagBool
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return FlagInt
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return FlagInt64
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		return FlagFloat
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return wellKnownFlagType(fd.Message())
	default:
		return FlagString
	}
}

func wellKnownFlagType(md protoreflect.MessageDescriptor) FlagType {
	switch md.FullName() {
	case wktTimestamp:
		return FlagTimestamp
	case wktDuration:
		return FlagDuration
	default:
		if inner := md.Fields().ByName("value"); inner != nil {
			return scalarFlagTypeForField(inner)
		}
		return FlagString
	}
}

func fieldHelp(fd protoreflect.FieldDescriptor) string {
	switch {
	case fd.IsMap():
		return "key=value entries for " + string(fd.Name()) + " (repeatable)"
	case fd.IsList():
		return string(fd.Name()) + " (repeatable or comma-separated)"
	case fd.Kind() == protoreflect.EnumKind:
		return string(fd.Name())
	case fd.Message() != nil && fd.Message().FullName() == wktTimestamp:
		return string(fd.Name()) + " (RFC 3339, YYYY-MM-DD, or relative duration such as 72h / -24h)"
	case fd.Message() != nil && fd.Message().FullName() == wktDuration:
		return string(fd.Name()) + " (duration such as 90m or 720h)"
	default:
		return string(fd.Name())
	}
}

func flaggable(fd protoreflect.FieldDescriptor) bool {
	if fd.IsMap() {
		return fd.MapKey().Kind() == protoreflect.StringKind && fd.MapValue().Message() == nil
	}
	if fd.Message() != nil {
		return !fd.IsList() && isWellKnownScalar(fd.Message())
	}
	return true
}

func mergeData(stdin io.Reader, data string, req proto.Message) error {
	var raw []byte
	var err error
	switch {
	case data == "-":
		raw, err = io.ReadAll(stdin)
	case strings.HasPrefix(data, "@"):
		raw, err = os.ReadFile(strings.TrimPrefix(data, "@"))
	default:
		raw = []byte(data)
	}
	if err != nil {
		return Usagef("--%s: %v", flagData, err)
	}
	tmp := req.ProtoReflect().New().Interface()
	if err := protojson.Unmarshal(raw, tmp); err != nil {
		return Usagef("--%s: %v", flagData, err)
	}
	proto.Merge(req, tmp)
	return nil
}

func assign(msg protoreflect.Message, fd protoreflect.FieldDescriptor, values []string, split bool) error {
	switch {
	case fd.IsMap():
		mp := msg.Mutable(fd).Map()
		for _, raw := range expand(values, split) {
			k, v, ok := strings.Cut(raw, "=")
			if !ok {
				return fmt.Errorf("want key=value, got %q", raw)
			}
			val, err := parseScalar(fd.MapValue(), v)
			if err != nil {
				return fmt.Errorf("map key %q: %w", k, err)
			}
			mp.Set(protoreflect.ValueOfString(k).MapKey(), val)
		}
		return nil
	case fd.IsList():
		list := msg.Mutable(fd).List()
		for _, raw := range expand(values, split) {
			val, err := parseScalar(fd, raw)
			if err != nil {
				return err
			}
			list.Append(val)
		}
		return nil
	default:
		return setScalar(msg, fd, values[len(values)-1])
	}
}

func expand(values []string, split bool) []string {
	if !split {
		return values
	}
	var out []string
	for _, v := range values {
		out = append(out, SplitCSV(v)...)
	}
	return out
}

func setScalar(msg protoreflect.Message, fd protoreflect.FieldDescriptor, raw string) error {
	val, err := parseScalar(fd, raw)
	if err != nil {
		return err
	}
	msg.Set(fd, val)
	return nil
}

func parseScalar(fd protoreflect.FieldDescriptor, raw string) (protoreflect.Value, error) {
	switch fd.Kind() {
	case protoreflect.StringKind:
		return protoreflect.ValueOfString(raw), nil
	case protoreflect.BytesKind:
		return protoreflect.ValueOfBytes([]byte(raw)), nil
	case protoreflect.BoolKind:
		v, err := parseBoolValue(raw)
		return protoreflect.ValueOfBool(v), err
	case protoreflect.EnumKind:
		n, err := ParseEnum(fd.Enum(), raw)
		return protoreflect.ValueOfEnum(n), err
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return parseWellKnown(fd.Message(), raw)
	default:
		return parseNumericScalar(fd.Kind(), raw)
	}
}

func parseNumericScalar(kind protoreflect.Kind, raw string) (protoreflect.Value, error) {
	switch kind {
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		v, err := strconv.ParseInt(raw, 10, 32)
		return protoreflect.ValueOfInt32(int32(v)), err
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		v, err := strconv.ParseInt(raw, 10, 64)
		return protoreflect.ValueOfInt64(v), err
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		v, err := strconv.ParseUint(raw, 10, 32)
		return protoreflect.ValueOfUint32(uint32(v)), err
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		v, err := strconv.ParseUint(raw, 10, 64)
		return protoreflect.ValueOfUint64(v), err
	case protoreflect.FloatKind:
		v, err := strconv.ParseFloat(raw, 32)
		return protoreflect.ValueOfFloat32(float32(v)), err
	case protoreflect.DoubleKind:
		v, err := strconv.ParseFloat(raw, 64)
		return protoreflect.ValueOfFloat64(v), err
	default:
		return protoreflect.Value{}, fmt.Errorf("unsupported field kind %s", kind)
	}
}

func parseWellKnown(md protoreflect.MessageDescriptor, raw string) (protoreflect.Value, error) {
	switch md.FullName() {
	case wktTimestamp:
		ts, err := ParseTime(raw, time.Now())
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfMessage(timestamppb.New(ts).ProtoReflect()), nil
	case wktDuration:
		d, err := time.ParseDuration(raw)
		if err != nil {
			return protoreflect.Value{}, err
		}
		return protoreflect.ValueOfMessage(durationpb.New(d).ProtoReflect()), nil
	default:
		inner := md.Fields().ByName("value")
		if inner == nil {
			return protoreflect.Value{}, fmt.Errorf("unsupported message %s", md.FullName())
		}
		val, err := parseScalar(inner, raw)
		if err != nil {
			return protoreflect.Value{}, err
		}
		wrapper := dynamicNew(md)
		wrapper.Set(inner, val)
		return protoreflect.ValueOfMessage(wrapper), nil
	}
}

func dynamicNew(md protoreflect.MessageDescriptor) protoreflect.Message {
	if mt, err := protoregistry.GlobalTypes.FindMessageByName(md.FullName()); err == nil {
		return mt.New()
	}
	return dynamicpb.NewMessage(md)
}
