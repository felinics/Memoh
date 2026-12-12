package clikit

import (
	"context"
	"flag"
	"fmt"
	"io"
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
	fieldPageToken     = "page_token"
	fieldNextPageToken = "next_page_token"
	fieldPrevPageToken = "prev_page_token" //nolint:gosec // G101: Protobuf pagination field name, not a credential.
	fieldPageSize      = "page_size"
	flagData           = "data"
	maxAutoPages       = 1000
)

// UnaryOption customizes a command built by Unary.
type UnaryOption func(*unaryConfig)

type unaryConfig struct {
	args         []string
	optionalArgs []string
	required     []string
	hidden       []string
	defaults     map[string]string
	prepare      []func(context.Context, *Invocation, proto.Message) error
	render       func(*Invocation, proto.Message) error
	aliases      []string
	long         string
	extraFlags   []func(*flag.FlagSet)
}

type binder struct {
	req        protoreflect.MessageDescriptor
	res        protoreflect.MessageDescriptor
	cfg        *unaryConfig
	values     map[string]*fieldValue
	order      []string
	data       string
	paged      bool
	pageSizeFD protoreflect.FieldDescriptor
	pageSize   int
	pageToken  string
	all        bool
}

type fieldValue struct {
	values []string
	isBool bool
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

// Default assigns a request field value applied before flags and positional arguments.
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

// ExtraFlags registers additional custom flags on the command.
func ExtraFlags(fn func(fs *flag.FlagSet)) UnaryOption {
	return func(c *unaryConfig) { c.extraFlags = append(c.extraFlags, fn) }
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

// Unary builds a leaf command for a unary RPC. Request fields are exposed as kebab-case flags
// (scalars, enums, repeated scalars, string maps, timestamps, and durations), --data accepts a
// protojson request body (inline, @file, or - for stdin), and keyset-paginated RPCs gain
// --page-size, --page-token, and --all.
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
		opt(cfg)
	}
	var zeroRes Res
	reqDesc := Req(new(R)).ProtoReflect().Descriptor()
	b := newBinder(reqDesc, zeroRes.ProtoReflect().Descriptor(), cfg)
	return &Command{
		Name:    name,
		Aliases: cfg.aliases,
		Short:   short,
		Long:    cfg.long,
		Usage:   b.usage(),
		Flags:   b.register,
		Args:    b.argsRule(),
		Run: func(ctx context.Context, inv *Invocation) error {
			req := Req(new(R))
			if err := b.apply(inv, req); err != nil {
				return err
			}
			for _, hook := range cfg.prepare {
				if err := hook(ctx, inv, req); err != nil {
					return err
				}
			}
			if err := b.checkRequired(req); err != nil {
				return err
			}
			c, err := client(ctx, inv)
			if err != nil {
				return err
			}
			call := func(ctx context.Context, r proto.Message) (proto.Message, error) {
				typed, ok := r.(Req)
				if !ok {
					return nil, fmt.Errorf("unexpected request type %T", r)
				}
				return method(c, ctx, typed)
			}
			res, err := b.call(ctx, req, call)
			if err != nil {
				return err
			}
			if cfg.render != nil {
				return cfg.render(inv, res)
			}
			return inv.Print(res)
		},
	}
}

func newBinder(req, res protoreflect.MessageDescriptor, cfg *unaryConfig) *binder {
	b := &binder{req: req, res: res, cfg: cfg, values: map[string]*fieldValue{}}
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
	tokenFD := req.Fields().ByName(fieldPageToken)
	nextFD := res.Fields().ByName(fieldNextPageToken)
	b.pageSizeFD = req.Fields().ByName(fieldPageSize)
	b.paged = tokenFD != nil && nextFD != nil && tokenFD.Kind() == protoreflect.StringKind
	return b
}

func (b *binder) usage() string {
	parts := make([]string, 0, len(b.cfg.args)+len(b.cfg.optionalArgs))
	for _, name := range b.cfg.args {
		parts = append(parts, "<"+name+">")
	}
	for _, name := range b.cfg.optionalArgs {
		parts = append(parts, "["+name+"]")
	}
	return strings.Join(parts, " ")
}

func (b *binder) argsRule() func([]string) error {
	lo := len(b.cfg.args)
	hi := lo + len(b.cfg.optionalArgs)
	if last := b.lastPositional(); last != nil && last.IsList() {
		hi = -1
	}
	return RangeArgs(lo, hi)
}

func (b *binder) lastPositional() protoreflect.FieldDescriptor {
	all := slices.Concat(b.cfg.args, b.cfg.optionalArgs)
	if len(all) == 0 {
		return nil
	}
	return b.req.Fields().ByName(protoreflect.Name(all[len(all)-1]))
}

func (b *binder) register(fs *flag.FlagSet) {
	b.reset()
	b.registerFieldFlags(fs)
	if fs.Lookup(flagData) == nil {
		fs.StringVar(&b.data, flagData, "", "request body as protojson (inline, @file, or - for stdin)")
	}
	if b.paged {
		b.registerPagingFlags(fs)
	}
	for _, extra := range b.cfg.extraFlags {
		extra(fs)
	}
}

func (b *binder) reset() {
	b.data = ""
	b.pageSize = 0
	b.pageToken = ""
	b.all = false
	for _, v := range b.values {
		v.values = nil
	}
}

func (b *binder) registerFieldFlags(fs *flag.FlagSet) {
	fields := b.req.Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		name := string(fd.Name())
		if slices.Contains(b.cfg.hidden, name) || !flaggable(fd) {
			continue
		}
		if b.paged && (name == fieldPageToken || (b.pageSizeFD != nil && fd == b.pageSizeFD)) {
			continue
		}
		flagName := KebabCase(name)
		if fs.Lookup(flagName) != nil {
			continue
		}
		v, ok := b.values[name]
		if !ok {
			v = &fieldValue{isBool: fd.Kind() == protoreflect.BoolKind && !fd.IsList()}
			b.values[name] = v
			b.order = append(b.order, name)
		}
		fs.Var(v, flagName, fieldHelp(fd))
	}
}

func (b *binder) registerPagingFlags(fs *flag.FlagSet) {
	if b.pageSizeFD != nil && fs.Lookup("page-size") == nil {
		fs.IntVar(&b.pageSize, "page-size", 0, "maximum items per page")
	}
	if fs.Lookup("page-token") == nil {
		fs.StringVar(&b.pageToken, "page-token", "", "opaque cursor returned as next_page_token or prev_page_token")
	}
	if fs.Lookup("cursor") == nil {
		fs.StringVar(&b.pageToken, "cursor", "", "alias for --page-token")
	}
	if fs.Lookup("all") == nil {
		fs.BoolVar(&b.all, "all", false, "follow next_page_token until every page is fetched")
	}
}

func fieldHelp(fd protoreflect.FieldDescriptor) string {
	switch {
	case fd.IsMap():
		return "key=value entries for " + string(fd.Name()) + " (repeatable)"
	case fd.IsList():
		return string(fd.Name()) + " (repeatable or comma-separated)"
	case fd.Kind() == protoreflect.EnumKind:
		names := make([]string, 0, fd.Enum().Values().Len())
		for i := range fd.Enum().Values().Len() {
			ev := fd.Enum().Values().Get(i)
			if ev.Number() != 0 {
				names = append(names, strings.ToLower(EnumShortName(fd.Enum(), ev.Number())))
			}
		}
		return string(fd.Name()) + ": " + strings.Join(names, "|")
	case fd.Message() != nil && fd.Message().FullName() == wktTimestamp:
		return string(fd.Name()) + " (RFC 3339 or relative duration such as 72h / -24h)"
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

func (b *binder) apply(inv *Invocation, req proto.Message) error {
	msg := req.ProtoReflect()
	if b.data != "" {
		if err := mergeData(inv.Stdin, b.data, req); err != nil {
			return err
		}
	}
	for name, val := range b.cfg.defaults {
		if err := SetField(req, name, val); err != nil {
			return err
		}
	}
	for _, name := range b.order {
		v := b.values[name]
		if len(v.values) == 0 {
			continue
		}
		fd := msg.Descriptor().Fields().ByName(protoreflect.Name(name))
		if err := assign(msg, fd, v.values, true); err != nil {
			return Usagef("--%s: %v", KebabCase(name), err)
		}
	}
	if err := b.applyPositional(msg, inv.Args); err != nil {
		return err
	}
	return b.applyPaging(msg)
}

func (b *binder) applyPositional(msg protoreflect.Message, args []string) error {
	names := slices.Concat(b.cfg.args, b.cfg.optionalArgs)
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

func (b *binder) applyPaging(msg protoreflect.Message) error {
	if !b.paged {
		return nil
	}
	if b.pageSize < 0 {
		return Usagef("--page-size must be non-negative")
	}
	if b.pageSize > 0 && b.pageSizeFD != nil {
		if err := setScalar(msg, b.pageSizeFD, strconv.Itoa(b.pageSize)); err != nil {
			return Usagef("--page-size: %v", err)
		}
	}
	if b.pageToken != "" {
		msg.Set(msg.Descriptor().Fields().ByName(fieldPageToken), protoreflect.ValueOfString(b.pageToken))
	}
	return nil
}

func (b *binder) checkRequired(req proto.Message) error {
	msg := req.ProtoReflect()
	for _, name := range b.cfg.required {
		fd := msg.Descriptor().Fields().ByName(protoreflect.Name(name))
		if !msg.Has(fd) {
			return Usagef("--%s is required", KebabCase(name))
		}
	}
	return nil
}

func (b *binder) call(ctx context.Context, req proto.Message, call func(context.Context, proto.Message) (proto.Message, error)) (proto.Message, error) {
	res, err := call(ctx, req)
	if err != nil || !b.paged || !b.all {
		return res, err
	}
	msg := req.ProtoReflect()
	tokenFD := msg.Descriptor().Fields().ByName(fieldPageToken)
	nextFD := res.ProtoReflect().Descriptor().Fields().ByName(fieldNextPageToken)
	prevFD := res.ProtoReflect().Descriptor().Fields().ByName(fieldPrevPageToken)
	for range maxAutoPages {
		token := res.ProtoReflect().Get(nextFD).String()
		if token == "" {
			break
		}
		msg.Set(tokenFD, protoreflect.ValueOfString(token))
		page, err := call(ctx, req)
		if err != nil {
			return nil, err
		}
		res.ProtoReflect().Clear(nextFD)
		proto.Merge(res, page)
	}
	res.ProtoReflect().Clear(nextFD)
	if prevFD != nil {
		res.ProtoReflect().Clear(prevFD)
	}
	return res, nil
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
		return Usagef("--data: %v", err)
	}
	tmp := req.ProtoReflect().New().Interface()
	if err := protojson.Unmarshal(raw, tmp); err != nil {
		return Usagef("--data: %v", err)
	}
	proto.Merge(req, tmp)
	return nil
}

func (v *fieldValue) String() string { return strings.Join(v.values, ",") }

func (v *fieldValue) Set(s string) error {
	v.values = append(v.values, s)
	return nil
}

func (v *fieldValue) IsBoolFlag() bool { return v.isBool }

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

// FieldIsSet reports whether the named field exists and is populated on m.
func FieldIsSet(m proto.Message, name string) bool {
	msg := m.ProtoReflect()
	fd := msg.Descriptor().Fields().ByName(protoreflect.Name(name))
	return fd != nil && msg.Has(fd)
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
			mp.Set(protoreflect.ValueOfString(k).MapKey(), protoreflect.ValueOfString(v))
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
		for part := range strings.SplitSeq(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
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
		v, err := strconv.ParseBool(raw)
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

func dynamicNew(md protoreflect.MessageDescriptor) protoreflect.Message {
	if mt, err := protoregistry.GlobalTypes.FindMessageByName(md.FullName()); err == nil {
		return mt.New()
	}
	return dynamicpb.NewMessage(md)
}

// KebabCase converts a snake_case field name into a kebab-case flag name.
func KebabCase(name string) string {
	return strings.ReplaceAll(name, "_", "-")
}
