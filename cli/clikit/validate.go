package clikit

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"unicode"
)

// Validate statically checks an App's command tree, flags, aliases, and argument
// specifications for structural defects before execution.
func Validate(app *App) error {
	if app == nil {
		return errors.New("clikit: app must not be nil")
	}
	var errs []error
	if strings.TrimSpace(app.Name) == "" {
		errs = append(errs, errors.New("clikit: app.Name must not be empty"))
	}
	if app.Root == nil {
		errs = append(errs, errors.New("clikit: app.Root must not be nil"))
		return errors.Join(errs...)
	}
	globalNames, globalShorts, gErrs := validateGlobalFlags(app)
	errs = append(errs, gErrs...)
	errs = append(errs, validateCommandNode(app, app.Root, nil, globalNames, globalShorts, true)...)
	return errors.Join(errs...)
}

func validateGlobalFlags(app *App) (map[string]string, map[string]string, []error) {
	names := make(map[string]string)
	shorts := make(map[string]string)
	all := app.allGlobalFlags()
	errs := make([]error, 0, len(all))
	for _, spec := range all {
		errs = append(errs, validateFlagSpec("global", spec, names, shorts, app.Strict)...)
	}
	return names, shorts, errs
}

func validateCommandNode(
	app *App,
	cmd *Command,
	path []string,
	inheritedNames, inheritedShorts map[string]string,
	isRoot bool,
) []error {
	var errs []error
	loc := formatCommandLocation(app.Name, path, isRoot)
	if !isRoot {
		if err := validateTokenName(cmd.Name); err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid command name %q: %w", loc, cmd.Name, err))
		}
		errs = append(errs, validateCommandAliases(loc, cmd)...)
	}
	names := maps.Clone(inheritedNames)
	shorts := maps.Clone(inheritedShorts)
	if !isRoot {
		for _, spec := range cmd.Flags {
			errs = append(errs, validateFlagSpec(loc, spec, names, shorts, app.Strict)...)
		}
	}
	errs = append(errs, validateArgSpecList(loc, cmd.Args)...)
	errs = append(errs, validateChildren(app, cmd, path, names, shorts)...)
	return errs
}

func validateChildren(
	app *App,
	parent *Command,
	path []string,
	names, shorts map[string]string,
) []error {
	var errs []error
	loc := formatCommandLocation(app.Name, path, len(path) == 0)
	seenSiblings := make(map[string]string)
	for _, sub := range parent.Subcommands {
		if sub == nil {
			errs = append(errs, fmt.Errorf("%s: nil subcommand entry", loc))
			continue
		}
		if sub.Name != "" {
			if prev, dup := seenSiblings[sub.Name]; dup {
				errs = append(errs, fmt.Errorf("%s: duplicate sibling command token %q (conflicts with %s)", loc, sub.Name, prev))
			} else {
				seenSiblings[sub.Name] = sub.Name
			}
		}
		for _, alias := range sub.Aliases {
			if alias == "" {
				continue
			}
			if prev, dup := seenSiblings[alias]; dup {
				errs = append(errs, fmt.Errorf("%s: duplicate sibling alias %q on %q (conflicts with %s)", loc, alias, sub.Name, prev))
			} else {
				seenSiblings[alias] = sub.Name
			}
		}
		childPath := append(append([]string(nil), path...), sub.Name)
		errs = append(errs, validateCommandNode(app, sub, childPath, names, shorts, false)...)
	}
	return errs
}

func validateCommandAliases(loc string, cmd *Command) []error {
	var errs []error
	seen := map[string]bool{cmd.Name: true}
	for _, alias := range cmd.Aliases {
		if err := validateTokenName(alias); err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid alias %q: %w", loc, alias, err))
			continue
		}
		if seen[alias] {
			errs = append(errs, fmt.Errorf("%s: duplicate alias %q", loc, alias))
			continue
		}
		seen[alias] = true
	}
	return errs
}

func validateFlagSpec(loc string, spec FlagSpec, names, shorts map[string]string, strict bool) []error {
	var errs []error
	if err := validateFlagName(spec.Name); err != nil {
		errs = append(errs, fmt.Errorf("%s: invalid flag name %q: %w", loc, spec.Name, err))
	} else if prev, dup := names[spec.Name]; dup {
		errs = append(errs, fmt.Errorf("%s: duplicate flag --%s (already declared in %s)", loc, spec.Name, prev))
	} else {
		names[spec.Name] = loc
	}
	if spec.Short != "" {
		if !isValidShortFlag(spec.Short) {
			errs = append(errs, fmt.Errorf("%s: flag --%s has invalid short alias %q (want single ASCII alphanumeric)", loc, spec.Name, spec.Short))
		} else if prev, dup := shorts[spec.Short]; dup {
			errs = append(errs, fmt.Errorf("%s: duplicate short flag -%s on --%s (already used by %s)", loc, spec.Short, spec.Name, prev))
		} else {
			shorts[spec.Short] = loc + " (--" + spec.Name + ")"
		}
	}
	if !spec.Type.IsValid() {
		errs = append(errs, fmt.Errorf("%s: flag --%s has unknown type %q", loc, spec.Name, spec.Type))
	} else if spec.Default != "" {
		pf := newParsedFlags([]FlagSpec{spec}, strict)
		if err := pf.record(spec, spec.Default, false); err != nil {
			errs = append(errs, fmt.Errorf("%s: flag --%s invalid default %q: %w", loc, spec.Name, spec.Default, err))
		}
	}
	return errs
}

func validateArgSpecList(loc string, args []ArgSpec) []error {
	var errs []error
	seen := make(map[string]bool, len(args))
	seenOptional := false
	for i, arg := range args {
		switch {
		case strings.TrimSpace(arg.Name) == "":
			errs = append(errs, fmt.Errorf("%s: arg[%d] must have a non-empty name", loc, i))
		case seen[arg.Name]:
			errs = append(errs, fmt.Errorf("%s: duplicate argument name %q", loc, arg.Name))
		default:
			seen[arg.Name] = true
		}
		if !arg.Type.IsValid() {
			errs = append(errs, fmt.Errorf("%s: arg %q has unknown type %q", loc, arg.Name, arg.Type))
		}
		if arg.Required && seenOptional {
			errs = append(errs, fmt.Errorf("%s: required arg %q cannot follow an optional argument", loc, arg.Name))
		}
		if !arg.Required {
			seenOptional = true
		}
		if arg.Variadic && i != len(args)-1 {
			errs = append(errs, fmt.Errorf("%s: variadic arg %q must be the final argument", loc, arg.Name))
		}
	}
	return errs
}

func validateTokenName(name string) error {
	if name == "" {
		return errors.New("must not be empty")
	}
	if strings.HasPrefix(name, "-") {
		return errors.New("must not start with '-'")
	}
	for _, r := range name {
		if r == 0 || unicode.IsSpace(r) {
			return errors.New("must not contain whitespace or NUL")
		}
	}
	return nil
}

func validateFlagName(name string) error {
	if err := validateTokenName(name); err != nil {
		return err
	}
	if strings.ContainsRune(name, '=') {
		return errors.New("must not contain '='")
	}
	return nil
}

func isValidShortFlag(short string) bool {
	if len(short) != 1 {
		return false
	}
	b := short[0]
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func formatCommandLocation(appName string, path []string, isRoot bool) string {
	if isRoot || len(path) == 0 {
		if appName == "" {
			return "<root>"
		}
		return appName
	}
	return strings.Join(append([]string{appName}, path...), " ")
}
