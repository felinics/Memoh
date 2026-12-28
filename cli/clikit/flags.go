package clikit

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	flagOutput   = "output"
	flagJSON     = "json"
	flagCompact  = "compact"
	flagFields   = "fields"
	flagNoInput  = "no-input"
	flagDescribe = "describe"
	flagHelp     = "help"
	flagVersion  = "version"

	shortOutput = "o"
	shortHelp   = "h"

	boolTrue  = "true"
	boolFalse = "false"
)

// parsedFlags holds immutable per-invocation parsed flag values and metadata.
type parsedFlags struct {
	strict     bool
	specs      []FlagSpec
	setOnCLI   map[string]bool
	rawValues  map[string][]string
	strings    map[string]string
	bools      map[string]bool
	ints       map[string]int
	int64s     map[string]int64
	floats     map[string]float64
	durations  map[string]time.Duration
	timestamps map[string]time.Time
	lists      map[string][]string
	maps       map[string]map[string]string
}

type flagTable struct {
	specs   []FlagSpec
	byName  map[string]FlagSpec
	byShort map[string]FlagSpec
}

type prescanOutput struct {
	format   Format
	compact  bool
	explicit bool
}

type prescanState struct {
	rawFmt   string
	jsonFlag bool
	compact  bool
}

func newFlagTable(specs []FlagSpec) *flagTable {
	t := &flagTable{
		specs:   make([]FlagSpec, 0, len(specs)),
		byName:  make(map[string]FlagSpec, len(specs)),
		byShort: make(map[string]FlagSpec, len(specs)),
	}
	for _, s := range specs {
		if _, exists := t.byName[s.Name]; exists {
			continue
		}
		t.specs = append(t.specs, s)
		t.byName[s.Name] = s
		if s.Short != "" {
			t.byShort[s.Short] = s
		}
	}
	return t
}

func newParsedFlags(specs []FlagSpec, strict bool) *parsedFlags {
	return &parsedFlags{
		strict:     strict,
		specs:      specs,
		setOnCLI:   make(map[string]bool),
		rawValues:  make(map[string][]string),
		strings:    make(map[string]string),
		bools:      make(map[string]bool),
		ints:       make(map[string]int),
		int64s:     make(map[string]int64),
		floats:     make(map[string]float64),
		durations:  make(map[string]time.Duration),
		timestamps: make(map[string]time.Time),
		lists:      make(map[string][]string),
		maps:       make(map[string]map[string]string),
	}
}

func (t *flagTable) visibleFlagCandidates() []string {
	cands := make([]string, 0, len(t.specs))
	for _, s := range t.specs {
		if s.Hidden {
			continue
		}
		cands = append(cands, s.Name)
		if s.EffectiveType() == FlagBool && !strings.HasPrefix(s.Name, "no-") {
			cands = append(cands, "no-"+s.Name)
		}
	}
	return cands
}

func (t *flagTable) tokenTakesValue(arg string) bool {
	if strings.HasPrefix(arg, "--") {
		name := arg[2:]
		if strings.Contains(name, "=") || name == "" {
			return false
		}
		if s, ok := t.byName[name]; ok {
			return s.EffectiveType() != FlagBool
		}
		return false
	}
	if len(arg) == 2 && arg[0] == '-' {
		if s, ok := t.byShort[arg[1:2]]; ok {
			return s.EffectiveType() != FlagBool
		}
	}
	return false
}

// containsNUL reports whether any token contains an embedded NUL byte.
func containsNUL(args []string) bool {
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return true
		}
	}
	return false
}

// prescanOutputMode inspects raw args and outputEnv before full parsing so that parse or
// resolution errors still emit JSON envelopes when machine output was requested.
func prescanOutputMode(args []string, outputEnv string, getenv func(string) string, isTTY bool) prescanOutput {
	var state prescanState
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break
		}
		i = prescanToken(&state, args, i)
	}
	return resolvePrescanned(state.rawFmt, state.jsonFlag, state.compact, outputEnv, getenv, isTTY)
}

func prescanToken(s *prescanState, args []string, idx int) int {
	arg := args[idx]
	switch arg {
	case "--json", "--json=true":
		s.jsonFlag = true
	case "--no-json", "--json=false":
		s.jsonFlag = false
	case "--compact", "--compact=true":
		s.compact = true
	case "--no-compact", "--compact=false":
		s.compact = false
	case "--output", "-o":
		if idx+1 < len(args) {
			idx++
			s.rawFmt = args[idx]
		}
	default:
		if v, ok := cutOutputValue(arg); ok {
			s.rawFmt = v
		}
	}
	return idx
}

func cutOutputValue(arg string) (string, bool) {
	if v, ok := strings.CutPrefix(arg, "--output="); ok {
		return v, true
	}
	if v, ok := strings.CutPrefix(arg, "-o="); ok {
		return v, true
	}
	if len(arg) > 2 && strings.HasPrefix(arg, "-o") {
		return arg[2:], true
	}
	return "", false
}

func resolvePrescanned(rawFmt string, jsonFlag, compact bool, outputEnv string, getenv func(string) string, isTTY bool) prescanOutput {
	if jsonFlag {
		return prescanOutput{format: FormatJSON, compact: compact, explicit: true}
	}
	if rawFmt == "" && outputEnv != "" && getenv != nil {
		rawFmt = strings.TrimSpace(getenv(outputEnv))
	}
	switch Format(strings.ToLower(strings.TrimSpace(rawFmt))) {
	case FormatJSON:
		return prescanOutput{format: FormatJSON, compact: compact, explicit: true}
	case FormatJSONL:
		return prescanOutput{format: FormatJSONL, compact: true, explicit: true}
	case FormatAuto:
		if isTTY {
			return prescanOutput{format: FormatTable, compact: compact, explicit: true}
		}
		return prescanOutput{format: FormatJSON, compact: compact, explicit: true}
	default:
		return prescanOutput{format: FormatTable, compact: compact}
	}
}

// parseFlags parses interleaved POSIX-style flags against table, populating defaults and env
// fallbacks without validating Required flags (so --help/--describe work freely).
func parseFlags(table *flagTable, args []string, getenv func(string) string, strict bool) (*parsedFlags, []string, error) {
	pf := newParsedFlags(table.specs, strict)
	positional, err := scanFlagTokens(table, pf, args)
	if err != nil {
		return nil, nil, err
	}
	if err := applyEnvAndDefaults(pf, getenv); err != nil {
		return nil, nil, err
	}
	return pf, positional, nil
}

func scanFlagTokens(table *flagTable, pf *parsedFlags, args []string) ([]string, error) {
	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if pf.strict && (arg == "-h" || arg == "--help") {
			pf.bools[flagHelp] = true
			break
		}
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		nextIdx, err := parseOneFlagToken(table, pf, args, i)
		if err != nil {
			return nil, err
		}
		i = nextIdx
	}
	return positional, nil
}

func parseOneFlagToken(table *flagTable, pf *parsedFlags, args []string, idx int) (int, error) {
	arg := args[idx]
	if strings.HasPrefix(arg, "--") {
		return parseLongFlag(table, pf, args, idx)
	}
	return parseShortFlag(table, pf, args, idx)
}

func parseLongFlag(table *flagTable, pf *parsedFlags, args []string, idx int) (int, error) {
	body := args[idx][2:]
	name, inlineVal, hasEq := strings.Cut(body, "=")
	if name == "" {
		if pf.strict {
			return idx, Usagef("invalid empty flag")
		}
		return idx, Usagef("invalid empty flag %q", args[idx])
	}
	if spec, ok := table.byName[name]; ok {
		return assignLongValue(pf, spec, inlineVal, hasEq, args, idx)
	}
	if pf.strict {
		if !validLongFlagToken(name) {
			return idx, Usagef("invalid long flag name")
		}
		return idx, Usagef("unknown flag --%s", name)
	}
	if target, isNeg := strings.CutPrefix(name, "no-"); isNeg {
		if spec, ok := table.byName[target]; ok && spec.EffectiveType() == FlagBool {
			return assignNegatedBool(pf, spec, name, inlineVal, hasEq, idx)
		}
	}
	return idx, unknownFlagError("--"+name, name, table)
}

// Only echo conventional flag names. A malformed token may contain a value.
func validLongFlagToken(name string) bool {
	for i, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && (r == '-' || r >= '0' && r <= '9')) {
			continue
		}
		return false
	}
	return name != ""
}

func assignLongValue(pf *parsedFlags, spec FlagSpec, inlineVal string, hasEq bool, args []string, idx int) (int, error) {
	if spec.EffectiveType() == FlagBool {
		val := boolTrue
		if hasEq {
			val = inlineVal
		}
		if err := pf.record(spec, val, true); err != nil {
			return idx, err
		}
		return idx, nil
	}
	if hasEq {
		if err := pf.record(spec, inlineVal, true); err != nil {
			return idx, err
		}
		return idx, nil
	}
	if idx+1 >= len(args) {
		return idx, UsageWithHint(
			fmt.Sprintf("flag --%s requires a value", spec.Name),
			fmt.Sprintf("pass --%s <value>", spec.Name),
		)
	}
	if err := pf.record(spec, args[idx+1], true); err != nil {
		return idx, err
	}
	return idx + 1, nil
}

func assignNegatedBool(pf *parsedFlags, spec FlagSpec, rawName, inlineVal string, hasEq bool, idx int) (int, error) {
	if hasEq {
		return idx, UsageWithHint(
			fmt.Sprintf("negated boolean flag --%s does not accept a value %q", rawName, inlineVal),
			fmt.Sprintf("use --%s or --%s=false", rawName, spec.Name),
		)
	}
	if err := pf.record(spec, boolFalse, true); err != nil {
		return idx, err
	}
	return idx, nil
}

func parseShortFlag(table *flagTable, pf *parsedFlags, args []string, idx int) (int, error) {
	body := args[idx][1:]
	if pf.strict && len(body) > 1 {
		return idx, Usagef("expected a single short flag")
	}
	if len(body) >= 2 && body[1] == '=' {
		short := body[:1]
		spec, ok := table.byShort[short]
		if !ok {
			return idx, unknownFlagError("-"+short, short, table)
		}
		if err := pf.record(spec, body[2:], true); err != nil {
			return idx, err
		}
		return idx, nil
	}
	if len(body) == 1 {
		return parseSingleShort(table, pf, body, args, idx)
	}
	return parseClusteredShort(table, pf, body, args[idx], idx)
}

func parseSingleShort(table *flagTable, pf *parsedFlags, short string, args []string, idx int) (int, error) {
	spec, ok := table.byShort[short]
	if !ok {
		if pf.strict {
			return idx, Usagef("unknown flag -%s", short)
		}
		return idx, unknownFlagError("-"+short, short, table)
	}
	if spec.EffectiveType() == FlagBool {
		if err := pf.record(spec, boolTrue, true); err != nil {
			return idx, err
		}
		return idx, nil
	}
	if idx+1 >= len(args) {
		return idx, UsageWithHint(
			fmt.Sprintf("flag -%s (--%s) requires a value", short, spec.Name),
			fmt.Sprintf("pass -%s <value> or --%s <value>", short, spec.Name),
		)
	}
	if err := pf.record(spec, args[idx+1], true); err != nil {
		return idx, err
	}
	return idx + 1, nil
}

func parseClusteredShort(table *flagTable, pf *parsedFlags, body, rawTok string, idx int) (int, error) {
	// If the user typed a single-dash long flag (for example -json), suggest --json.
	if _, isLong := table.byName[body]; isLong {
		return idx, UsageWithHint(
			fmt.Sprintf("unknown flag %q", rawTok),
			fmt.Sprintf("did you mean %q?", "--"+body),
		)
	}
	first := body[:1]
	spec, ok := table.byShort[first]
	if !ok {
		return idx, unknownFlagError(rawTok, body, table)
	}
	if spec.EffectiveType() != FlagBool {
		if err := pf.record(spec, body[1:], true); err != nil {
			return idx, err
		}
		return idx, nil
	}
	// Verify every character in a short cluster is a known bool flag before mutating state.
	for i := range len(body) {
		ch := body[i : i+1]
		s, exists := table.byShort[ch]
		if !exists || s.EffectiveType() != FlagBool {
			return idx, unknownFlagError(rawTok, body, table)
		}
	}
	for i := range len(body) {
		s := table.byShort[body[i:i+1]]
		if err := pf.record(s, boolTrue, true); err != nil {
			return idx, err
		}
	}
	return idx, nil
}

func unknownFlagError(display, searchKey string, table *flagTable) error {
	best := suggestClosest(searchKey, table.visibleFlagCandidates())
	if best != "" {
		return UsageWithHint(
			fmt.Sprintf("unknown flag %q", display),
			fmt.Sprintf("did you mean %q?", "--"+best),
		)
	}
	return Usagef("unknown flag %q", display)
}

func applyEnvAndDefaults(pf *parsedFlags, getenv func(string) string) error {
	for _, spec := range pf.specs {
		if pf.setOnCLI[spec.Name] {
			continue
		}
		if spec.EnvVar != "" && getenv != nil {
			if envVal := getenv(spec.EnvVar); envVal != "" {
				if err := pf.record(spec, envVal, false); err != nil {
					return Usagef("environment variable %s: %v", spec.EnvVar, err)
				}
				continue
			}
		}
		if spec.Default != "" {
			if err := pf.record(spec, spec.Default, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkRequiredFlags(pf *parsedFlags) error {
	for _, spec := range pf.specs {
		if !spec.Required {
			continue
		}
		if len(pf.rawValues[spec.Name]) == 0 {
			hint := fmt.Sprintf("pass --%s <value>", spec.Name)
			if spec.EnvVar != "" {
				hint = fmt.Sprintf("pass --%s <value> or set %s", spec.Name, spec.EnvVar)
			}
			return UsageWithHint(fmt.Sprintf("required flag --%s not provided", spec.Name), hint)
		}
	}
	return nil
}

func (pf *parsedFlags) record(spec FlagSpec, raw string, fromCLI bool) error {
	if fromCLI {
		if pf.strict && spec.Name == flagHelp {
			return Usagef("use -h or --help without a value")
		}
		if pf.strict && pf.setOnCLI[spec.Name] && !spec.isRepeatable() {
			return Usagef("duplicate flag --%s", spec.Name)
		}
		pf.setOnCLI[spec.Name] = true
	}
	if spec.isRepeatable() {
		pf.rawValues[spec.Name] = append(pf.rawValues[spec.Name], raw)
	} else {
		pf.rawValues[spec.Name] = []string{raw}
	}
	return pf.parseTypedValue(spec, raw)
}

func (pf *parsedFlags) parseTypedValue(spec FlagSpec, raw string) error {
	switch spec.EffectiveType() {
	case FlagString:
		if err := validateFlagEnumValue(spec, raw); err != nil {
			return err
		}
		pf.strings[spec.Name] = raw
		if spec.Repeatable {
			pf.lists[spec.Name] = append(pf.lists[spec.Name], raw)
		}
		return nil
	case FlagBool, FlagExplicitBool:
		v, err := parseBoolean(raw, pf.strict || spec.Type == FlagExplicitBool)
		if err != nil {
			if pf.strict || spec.Type == FlagExplicitBool {
				return UsageWithHint("invalid boolean value for --"+spec.Name, "expected true or false")
			}
			return Usagef("invalid boolean value %q for --%s", raw, spec.Name)
		}
		pf.bools[spec.Name] = v
		return nil
	case FlagInt, FlagInt32, FlagInt64:
		return pf.parseInteger(spec, raw)
	default:
		return pf.parseExtendedValue(spec, raw)
	}
}

func (pf *parsedFlags) parseInteger(spec FlagSpec, raw string) error {
	bits, label := strconv.IntSize, "integer"
	switch spec.Type {
	case FlagInt32:
		bits, label = 32, "int32"
	case FlagInt64:
		bits, label = 64, "int64"
	default:
	}
	value := raw
	if !pf.strict {
		value = strings.TrimSpace(raw)
	}
	n, err := strconv.ParseInt(value, 10, bits)
	if err != nil {
		if pf.strict {
			return Usagef("invalid %d-bit integer value for --%s", bits, spec.Name)
		}
		return Usagef("invalid %s value %q for --%s", label, raw, spec.Name)
	}
	pf.int64s[spec.Name], pf.ints[spec.Name] = n, int(n)
	return nil
}

func (pf *parsedFlags) parseExtendedValue(spec FlagSpec, raw string) error {
	switch spec.EffectiveType() {
	case FlagFloat:
		v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil {
			return Usagef("invalid float value %q for --%s", raw, spec.Name)
		}
		pf.floats[spec.Name] = v
		return nil
	case FlagDuration:
		d, err := time.ParseDuration(strings.TrimSpace(raw))
		if err != nil {
			return Usagef("invalid duration value %q for --%s", raw, spec.Name)
		}
		pf.durations[spec.Name] = d
		return nil
	case FlagTimestamp:
		ts, err := ParseTime(raw, time.Now())
		if err != nil {
			return Usagef("invalid timestamp for --%s: %v", spec.Name, err)
		}
		pf.timestamps[spec.Name] = ts
		return nil
	case FlagStringList:
		return pf.parseListValue(spec, raw)
	case FlagStringMap:
		return pf.parseMapValue(spec, raw)
	default:
		return Usagef("unsupported flag type %q for --%s", spec.Type, spec.Name)
	}
}

func (pf *parsedFlags) parseListValue(spec FlagSpec, raw string) error {
	var items []string
	if pf.strict {
		items = strings.Split(raw, ",")
	} else {
		items = SplitCSV(raw)
	}
	for _, item := range items {
		if pf.strict && strings.TrimSpace(item) == "" {
			return Usagef("empty item in --%s", spec.Name)
		}
		if err := validateFlagEnumValue(spec, item); err != nil {
			return err
		}
	}
	pf.lists[spec.Name] = append(pf.lists[spec.Name], items...)
	pf.strings[spec.Name] = strings.Join(pf.lists[spec.Name], ",")
	return nil
}

func (pf *parsedFlags) parseMapValue(spec FlagSpec, raw string) error {
	if pf.maps[spec.Name] == nil {
		pf.maps[spec.Name] = make(map[string]string)
	}
	for _, entry := range SplitCSV(raw) {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return Usagef("invalid map entry %q for --%s (want key=value)", entry, spec.Name)
		}
		pf.maps[spec.Name][strings.TrimSpace(k)] = v
	}
	return nil
}

func validateFlagEnumValue(spec FlagSpec, raw string) error {
	if spec.protoEnum != nil {
		if _, err := ParseEnum(spec.protoEnum, raw); err == nil {
			return nil
		}
		return invalidEnumHintError(fmt.Sprintf("invalid value %q for --%s", raw, spec.Name), raw, spec.Enum)
	}
	return validateEnumValue(spec.Name, raw, spec.Enum)
}

func validateEnumValue(name, raw string, allowed []string) error {
	if len(allowed) == 0 {
		return nil
	}
	norm := normalizeEnumToken(raw)
	for _, opt := range allowed {
		if normalizeEnumToken(opt) == norm {
			return nil
		}
	}
	return invalidEnumHintError(fmt.Sprintf("invalid value %q for --%s", raw, name), raw, allowed)
}

func validateArgEnumValue(spec ArgSpec, raw string) error {
	if spec.protoEnum != nil {
		if _, err := ParseEnum(spec.protoEnum, raw); err == nil {
			return nil
		}
		return invalidEnumHintError(fmt.Sprintf("invalid value %q for argument <%s>", raw, spec.Name), raw, spec.Enum)
	}
	if len(spec.Enum) == 0 {
		return nil
	}
	norm := normalizeEnumToken(raw)
	for _, opt := range spec.Enum {
		if normalizeEnumToken(opt) == norm {
			return nil
		}
	}
	return invalidEnumHintError(fmt.Sprintf("invalid value %q for argument <%s>", raw, spec.Name), raw, spec.Enum)
}

func invalidEnumHintError(msg, raw string, allowed []string) error {
	if len(allowed) == 0 {
		return Usagef("%s", msg)
	}
	hint := "allowed values: " + strings.Join(allowed, ", ")
	if best := suggestClosest(raw, allowed); best != "" {
		hint = fmt.Sprintf("did you mean %q? (allowed: %s)", best, strings.Join(allowed, ", "))
	}
	return UsageWithHint(msg, hint)
}

func normalizeEnumToken(s string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(s), "-", "_"))
}

func validateScalarArgValue(spec ArgSpec, raw string) error {
	if err := validateArgEnumValue(spec, raw); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(raw)
	switch spec.EffectiveType() {
	case FlagString, FlagStringList:
		return nil
	case FlagBool, FlagExplicitBool:
		if _, err := parseBoolean(trimmed, spec.Type == FlagExplicitBool); err != nil {
			return Usagef("invalid boolean value %q for argument <%s>", raw, spec.Name)
		}
		return nil
	case FlagInt, FlagInt32, FlagInt64, FlagFloat:
		return validateNumericArgValue(spec, trimmed, raw)
	default:
		return validateExtendedArgValue(spec, trimmed, raw)
	}
}

func validateNumericArgValue(spec ArgSpec, trimmed, raw string) error {
	switch spec.EffectiveType() {
	case FlagInt:
		if _, err := strconv.Atoi(trimmed); err != nil {
			return Usagef("invalid integer value %q for argument <%s>", raw, spec.Name)
		}
	case FlagInt32, FlagInt64:
		bits := 64
		if spec.Type == FlagInt32 {
			bits = 32
		}
		if _, err := strconv.ParseInt(trimmed, 10, bits); err != nil {
			return Usagef("invalid %s value %q for argument <%s>", spec.Type, raw, spec.Name)
		}
	case FlagFloat:
		if _, err := strconv.ParseFloat(trimmed, 64); err != nil {
			return Usagef("invalid float value %q for argument <%s>", raw, spec.Name)
		}
	default:
		return nil
	}
	return nil
}

func validateExtendedArgValue(spec ArgSpec, trimmed, raw string) error {
	switch spec.EffectiveType() {
	case FlagDuration:
		if _, err := time.ParseDuration(trimmed); err != nil {
			return Usagef("invalid duration value %q for argument <%s>", raw, spec.Name)
		}
	case FlagTimestamp:
		if _, err := ParseTime(raw, time.Now()); err != nil {
			return Usagef("invalid timestamp for argument <%s>: %v", spec.Name, err)
		}
	case FlagStringMap:
		if _, _, ok := strings.Cut(raw, "="); !ok {
			return Usagef("invalid key=value pair %q for argument <%s>", raw, spec.Name)
		}
	default:
		return nil
	}
	return nil
}

func (pf *parsedFlags) stringVal(name string) string {
	if pf == nil {
		return ""
	}
	return pf.strings[name]
}

func (pf *parsedFlags) boolVal(name string) bool {
	if pf == nil {
		return false
	}
	return pf.bools[name]
}

func (pf *parsedFlags) intVal(name string) int {
	if pf == nil {
		return 0
	}
	return pf.ints[name]
}

func (pf *parsedFlags) int64Val(name string) int64 {
	if pf == nil {
		return 0
	}
	return pf.int64s[name]
}

func (pf *parsedFlags) floatVal(name string) float64 {
	if pf == nil {
		return 0
	}
	return pf.floats[name]
}

func (pf *parsedFlags) durationVal(name string) time.Duration {
	if pf == nil {
		return 0
	}
	return pf.durations[name]
}

func (pf *parsedFlags) timestampVal(name string) time.Time {
	if pf == nil {
		return time.Time{}
	}
	return pf.timestamps[name]
}

func (pf *parsedFlags) stringsVal(name string) []string {
	if pf == nil {
		return nil
	}
	return slices.Clone(pf.lists[name])
}

func (pf *parsedFlags) stringMapVal(name string) map[string]string {
	if pf == nil || pf.maps[name] == nil {
		return nil
	}
	return maps.Clone(pf.maps[name])
}

func (pf *parsedFlags) flagSet(name string) bool {
	if pf == nil {
		return false
	}
	return pf.setOnCLI[name]
}

func (pf *parsedFlags) rawVals(name string) []string {
	if pf == nil {
		return nil
	}
	return slices.Clone(pf.rawValues[name])
}

func parseBoolean(raw string, explicit bool) (bool, error) {
	if !explicit {
		return parseBoolValue(raw)
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case boolTrue:
		return true, nil
	case boolFalse:
		return false, nil
	default:
		return false, errors.New("expected true or false")
	}
}

func parseBoolValue(raw string) (bool, error) {
	trimmed := strings.TrimSpace(raw)
	if v, err := strconv.ParseBool(trimmed); err == nil {
		return v, nil
	}
	switch strings.ToLower(trimmed) {
	case "yes", "y", "on":
		return true, nil
	case "no", "n", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q", raw)
	}
}

func isTruthyEnv(raw string) bool {
	v, err := parseBoolValue(raw)
	return err == nil && v
}
