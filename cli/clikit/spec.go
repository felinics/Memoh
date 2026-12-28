package clikit

import (
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	// FlagString represents a string value flag.
	FlagString FlagType = "string"
	// FlagBool represents a boolean value flag.
	FlagBool FlagType = "bool"
	// FlagExplicitBool requires a true or false value rather than a bare switch.
	FlagExplicitBool FlagType = "explicit_bool"
	// FlagInt represents a base-10 signed integer flag.
	FlagInt FlagType = "int"
	// FlagInt32 represents a signed 32-bit decimal integer, available through Invocation.Int32.
	FlagInt32 FlagType = "int32"
	// FlagInt64 represents a base-10 64-bit signed integer flag.
	FlagInt64 FlagType = "int64"
	// FlagFloat represents a 64-bit floating point flag.
	FlagFloat FlagType = "float"
	// FlagDuration represents a Go time.Duration flag.
	FlagDuration FlagType = "duration"
	// FlagTimestamp represents an RFC 3339, YYYY-MM-DD, or relative duration timestamp flag.
	FlagTimestamp FlagType = "timestamp"
	// FlagStringList represents a repeatable or comma-separated string slice flag.
	FlagStringList FlagType = "string_list"
	// FlagStringMap represents a repeatable key=value string map flag.
	FlagStringMap FlagType = "string_map"

	maxSuggestionDistance = 2
)

// FlagType identifies the typed parser and JSON Schema mapping for a FlagSpec or ArgSpec.
type FlagType string

// ArgSpec declaratively describes a positional argument accepted by a Command.
type ArgSpec struct {
	// Name is the argument identifier shown in help synopses and schemas.
	Name string `json:"name"`
	// Description explains the expected argument value.
	Description string `json:"description,omitempty"`
	// Required marks the argument as mandatory.
	Required bool `json:"required,omitzero"`
	// Variadic allows the final argument to consume all remaining positional tokens.
	Variadic bool `json:"variadic,omitzero"`
	// Type specifies the scalar value type; empty defaults to FlagString.
	Type FlagType `json:"type,omitempty"`
	// Enum restricts accepted values to a fixed set when non-empty.
	Enum []string `json:"enum,omitempty"`

	protoEnum protoreflect.EnumDescriptor
}

// FlagSpec declaratively describes a command or global flag.
type FlagSpec struct {
	// Name is the long flag name without leading dashes (for example "page-size").
	Name string `json:"name"`
	// Short is an optional single ASCII alphanumeric alias without a leading dash (for example "o").
	Short string `json:"short,omitempty"`
	// Type specifies the value type; empty defaults to FlagString.
	Type FlagType `json:"type,omitempty"`
	// Default is the fallback string representation applied when neither CLI nor EnvVar supplies a value.
	Default string `json:"default,omitempty"`
	// ValueName overrides the value placeholder in help, for example UUID.
	ValueName string `json:"value_name,omitempty"`
	// Description explains the flag in help output and schemas.
	Description string `json:"description,omitempty"`
	// Required marks the flag as mandatory unless satisfied by EnvVar or Default.
	Required bool `json:"required,omitzero"`
	// Repeatable allows the flag to be specified multiple times.
	Repeatable bool `json:"repeatable,omitzero"`
	// Enum restricts accepted values to a fixed set when non-empty.
	Enum []string `json:"enum,omitempty"`
	// EnvVar names an environment variable consulted when the flag is omitted on the command line.
	EnvVar string `json:"env_var,omitempty"`
	// Hidden omits the flag from help listings and default schemas while keeping it parseable.
	Hidden bool `json:"hidden,omitzero"`

	protoEnum protoreflect.EnumDescriptor
}

// Annotations declares behavioral properties of a Command for help, schemas, and automation.
type Annotations struct {
	// ReadOnly indicates that the command performs no state mutations.
	ReadOnly bool `json:"read_only,omitzero"`
	// Destructive indicates that the command permanently deletes or irreversibly alters state.
	Destructive bool `json:"destructive,omitzero"`
	// Idempotent indicates that repeating the command with the same inputs produces the same state.
	Idempotent bool `json:"idempotent,omitzero"`
	// Interactive indicates that the command may prompt on a terminal or launch a browser.
	Interactive bool `json:"interactive,omitzero"`
	// RequiresAuth indicates that the command requires stored or supplied credentials.
	RequiresAuth bool `json:"requires_auth,omitzero"`
	// SupportsDryRun indicates that the command supports --dry-run request previews.
	SupportsDryRun bool `json:"supports_dry_run,omitzero"`
}

// EffectiveType returns t normalized to FlagString when empty.
func (t FlagType) EffectiveType() FlagType {
	if t == "" {
		return FlagString
	}
	return t
}

// IsValid reports whether t is empty (defaulting to FlagString) or a known FlagType.
func (t FlagType) IsValid() bool {
	switch t {
	case "", FlagString, FlagBool, FlagExplicitBool, FlagInt, FlagInt32, FlagInt64, FlagFloat, FlagDuration, FlagTimestamp,
		FlagStringList, FlagStringMap:
		return true
	default:
		return false
	}
}

// EffectiveType returns the resolved FlagType for f, defaulting to FlagString.
func (f FlagSpec) EffectiveType() FlagType { return f.Type.EffectiveType() }

// EffectiveType returns the resolved FlagType for a, defaulting to FlagString.
func (a ArgSpec) EffectiveType() FlagType { return a.Type.EffectiveType() }

// isRepeatable reports whether repeated occurrences accumulate rather than overwrite.
func (f FlagSpec) isRepeatable() bool {
	t := f.EffectiveType()
	return f.Repeatable || t == FlagStringList || t == FlagStringMap
}

// levenshtein computes the rune-level Levenshtein edit distance between a and b.
func levenshtein(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i, ca := range ra {
		curr[0] = i + 1
		for j, cb := range rb {
			cost := 1
			if ca == cb {
				cost = 0
			}
			curr[j+1] = min(prev[j+1]+1, curr[j]+1, prev[j]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

// suggestClosest finds the candidate with the lowest edit distance <= maxSuggestionDistance.
func suggestClosest(input string, candidates []string) string {
	needle := strings.ToLower(strings.TrimSpace(input))
	if needle == "" || len(candidates) == 0 {
		return ""
	}
	sorted := slices.Clone(candidates)
	slices.Sort(sorted)
	best := ""
	bestDist := maxSuggestionDistance + 1
	for _, cand := range sorted {
		if cand == "" {
			continue
		}
		d := levenshtein(needle, strings.ToLower(cand))
		if d < bestDist {
			bestDist = d
			best = cand
		}
	}
	if bestDist > maxSuggestionDistance {
		return ""
	}
	return best
}
