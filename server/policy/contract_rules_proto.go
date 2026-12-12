package policy

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	ruleProtoPackageNaming = "rule_proto_package_naming"
	ruleProtoPackagePrefix = "rule_proto_package_prefix"
	ruleProtoRootCollision = "rule_proto_root_collision"
	protoPackagePrefix     = "memoh."
	bufLintIgnoreMarker    = "buf:lint:ignore"
)

var (
	reservedProtoPackageSegments = map[string]bool{
		"internal":  true,
		"private":   true,
		"public":    true,
		"protected": true,
		"default":   true,
		"class":     true,
		"interface": true,
		"enum":      true,
		"std":       true,
		"package":   true,
		"import":    true,
		"struct":    true,
		"switch":    true,
		"case":      true,
		"type":      true,
		"var":       true,
		"func":      true,
		"const":     true,
		"return":    true,
	}

	forbiddenBufLintIgnores = map[string]bool{
		"RPC_REQUEST_STANDARD_NAME":  true,
		"RPC_RESPONSE_STANDARD_NAME": true,
	}

	protoPackageDeclRe = regexp.MustCompile(`^\s*package\s+([A-Za-z0-9_.]+)\s*;`)
)

type protoPackageDecl struct {
	name string
	line int
}

type protoSourceFile struct {
	rootIdx     int
	rootPath    string
	relPath     string
	displayPath string
	packages    []protoPackageDecl
}

type protoFileOrigin struct {
	rootIdx     int
	rootPath    string
	relDir      string
	displayPath string
}

// CheckProtoPackageNaming enforces that every Protobuf file descriptor declares a
// package starting with "memoh." and containing no cross-language reserved keyword segments.
func CheckProtoPackageNaming(files ...protoreflect.FileDescriptor) []Violation {
	var violations []Violation
	for _, fd := range files {
		if fd == nil {
			continue
		}
		file := fd.Path()
		if file == "" {
			file = string(fd.Package())
		}
		violations = append(violations, validateProtoPackageName(file, 0, string(fd.Package()))...)
	}
	return violations
}

// CheckProtoSources scans all .proto source files under protoRoots and enforces
// rule_proto_package_naming: packages must start with "memoh." with no reserved keyword
// segments, and buf:lint:ignore directives for RPC_REQUEST_STANDARD_NAME /
// RPC_RESPONSE_STANDARD_NAME are hard-blocked.
func CheckProtoSources(protoRoots ...string) []Violation {
	violations := make([]Violation, 0, len(protoRoots))
	for _, protoRoot := range protoRoots {
		violations = append(violations, checkProtoSourceRoot(protoRoot)...)
	}
	return violations
}

// CheckProtoPackagePrefixes scans all .proto source files under protoRoots and
// enforces that every declared package starts with requiredPrefix (when
// non-empty) and does not match any prefix in forbiddenPrefixes.
func CheckProtoPackagePrefixes(requiredPrefix string, forbiddenPrefixes []string, protoRoots ...string) []Violation {
	var violations []Violation
	for idx, protoRoot := range protoRoots {
		files, scanViolations := scanProtoSourceRoot(idx, protoRoot, ruleProtoPackagePrefix)
		violations = append(violations, scanViolations...)
		for _, pf := range files {
			violations = append(violations, checkProtoFilePrefixes(pf, requiredPrefix, forbiddenPrefixes)...)
		}
	}
	return violations
}

// CheckProtoRootCollisions scans all .proto source files under leftRoots and
// rightRoots and reports violations if any relative .proto file path or
// declared package name collides across roots or duplicates across directories
// within a root.
func CheckProtoRootCollisions(leftRoots, rightRoots []string) []Violation {
	allRoots := make([]string, 0, len(leftRoots)+len(rightRoots))
	allRoots = append(allRoots, leftRoots...)
	allRoots = append(allRoots, rightRoots...)

	seenPaths := make(map[string]protoFileOrigin)
	seenPackages := make(map[string]protoFileOrigin)

	var violations []Violation
	for idx, protoRoot := range allRoots {
		files, scanViolations := scanProtoSourceRoot(idx, protoRoot, ruleProtoRootCollision)
		violations = append(violations, scanViolations...)
		for _, pf := range files {
			violations = append(violations, recordProtoCollisions(pf, seenPaths, seenPackages)...)
		}
	}
	return violations
}

func validateProtoPackageName(file string, line int, pkg string) []Violation {
	trimmed := strings.TrimSpace(pkg)
	if trimmed == "" {
		return []Violation{{
			Rule:    ruleProtoPackageNaming,
			File:    file,
			Line:    line,
			Message: fmt.Sprintf("protobuf package must be non-empty and start with %q (e.g. memoh.<domain>.v1)", protoPackagePrefix),
		}}
	}
	var out []Violation
	if !strings.HasPrefix(trimmed, protoPackagePrefix) || len(trimmed) <= len(protoPackagePrefix) {
		out = append(out, Violation{
			Rule:    ruleProtoPackageNaming,
			File:    file,
			Line:    line,
			Message: fmt.Sprintf("protobuf package %q must start with %q (e.g. memoh.<domain>.v1)", trimmed, protoPackagePrefix),
		})
	}
	for seg := range strings.SplitSeq(trimmed, ".") {
		if seg == "" {
			out = append(out, Violation{
				Rule:    ruleProtoPackageNaming,
				File:    file,
				Line:    line,
				Message: fmt.Sprintf("protobuf package %q contains an empty segment", trimmed),
			})
			continue
		}
		if reservedProtoPackageSegments[strings.ToLower(seg)] {
			out = append(out, Violation{
				Rule: ruleProtoPackageNaming,
				File: file,
				Line: line,
				Message: fmt.Sprintf(
					"protobuf package %q contains cross-language reserved keyword segment %q; place cluster-internal S2S protos in api/proto-internal/ with a capability-named package such as memoh.iam.authz.v1",
					trimmed,
					seg,
				),
			})
		}
	}
	return out
}

func checkProtoSourceRoot(protoRoot string) []Violation {
	root, err := os.OpenRoot(protoRoot)
	if err != nil {
		return []Violation{{
			Rule:    ruleProtoPackageNaming,
			File:    protoRoot,
			Message: fmt.Sprintf("unable to open proto root %q: %v", protoRoot, err),
		}}
	}
	defer func() { _ = root.Close() }()

	slashRoot := filepath.ToSlash(protoRoot)
	var violations []Violation
	walkErr := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if entry.IsDir() {
			if isSkippedWalkDir(entry.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".proto") {
			return nil
		}
		data, readErr := root.ReadFile(name)
		if readErr != nil {
			return readErr
		}
		violations = append(violations, checkProtoSourceContent(path.Join(slashRoot, name), string(data))...)
		return nil
	})
	if walkErr != nil {
		violations = append(violations, Violation{
			Rule:    ruleProtoPackageNaming,
			File:    protoRoot,
			Message: fmt.Sprintf("unable to scan proto root %q: %v", protoRoot, walkErr),
		})
	}
	return violations
}

func checkProtoSourceContent(displayPath, content string) []Violation {
	var violations []Violation
	inBlockComment := false
	foundPackage := false
	lineNum := 0

	for rawLine := range strings.SplitSeq(content, "\n") {
		lineNum++
		violations = append(violations, checkBufLintIgnoreLine(displayPath, lineNum, rawLine)...)

		var codeLine string
		codeLine, inBlockComment = stripProtoLineComments(rawLine, inBlockComment)
		if match := protoPackageDeclRe.FindStringSubmatch(codeLine); match != nil {
			foundPackage = true
			violations = append(violations, validateProtoPackageName(displayPath, lineNum, match[1])...)
		}
	}

	if !foundPackage {
		violations = append(violations, Violation{
			Rule:    ruleProtoPackageNaming,
			File:    displayPath,
			Line:    1,
			Message: fmt.Sprintf("proto file is missing a package declaration (must start with %q)", protoPackagePrefix),
		})
	}
	return violations
}

func checkBufLintIgnoreLine(displayPath string, lineNum int, line string) []Violation {
	_, rest, ok := strings.Cut(line, bufLintIgnoreMarker)
	if !ok {
		return nil
	}
	tokens := strings.FieldsFunc(rest, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_'
	})
	var out []Violation
	for _, tok := range tokens {
		if forbiddenBufLintIgnores[tok] {
			out = append(out, Violation{
				Rule:    ruleProtoPackageNaming,
				File:    displayPath,
				Line:    lineNum,
				Message: fmt.Sprintf("forbidden buf:lint:ignore directive for %s; define dedicated RPC request/response messages instead of suppressing standard naming", tok),
			})
		}
	}
	return out
}

func stripProtoLineComments(line string, inBlock bool) (string, bool) {
	var sb strings.Builder
	for i := 0; i < len(line); {
		if inBlock {
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				return sb.String(), true
			}
			i += end + 2
			inBlock = false
			continue
		}
		if strings.HasPrefix(line[i:], "//") {
			break
		}
		if strings.HasPrefix(line[i:], "/*") {
			inBlock = true
			i += 2
			continue
		}
		sb.WriteByte(line[i])
		i++
	}
	return sb.String(), inBlock
}

func scanProtoSourceRoot(rootIdx int, protoRoot, rule string) ([]protoSourceFile, []Violation) {
	root, err := os.OpenRoot(protoRoot)
	if err != nil {
		return nil, []Violation{{
			Rule:    rule,
			File:    protoRoot,
			Message: fmt.Sprintf("unable to open proto root %q: %v", protoRoot, err),
		}}
	}
	defer func() { _ = root.Close() }()

	slashRoot := filepath.ToSlash(protoRoot)
	var files []protoSourceFile
	walkErr := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if entry.IsDir() {
			if isSkippedWalkDir(entry.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if !entry.Type().IsRegular() || !strings.HasSuffix(name, ".proto") {
			return nil
		}
		data, readErr := root.ReadFile(name)
		if readErr != nil {
			return readErr
		}
		files = append(files, protoSourceFile{
			rootIdx:     rootIdx,
			rootPath:    slashRoot,
			relPath:     name,
			displayPath: path.Join(slashRoot, name),
			packages:    extractProtoPackageDecls(string(data)),
		})
		return nil
	})
	if walkErr != nil {
		return files, []Violation{{
			Rule:    rule,
			File:    protoRoot,
			Message: fmt.Sprintf("unable to scan proto root %q: %v", protoRoot, walkErr),
		}}
	}
	return files, nil
}

func extractProtoPackageDecls(content string) []protoPackageDecl {
	var decls []protoPackageDecl
	inBlockComment := false
	lineNum := 0
	for rawLine := range strings.SplitSeq(content, "\n") {
		lineNum++
		var codeLine string
		codeLine, inBlockComment = stripProtoLineComments(rawLine, inBlockComment)
		if match := protoPackageDeclRe.FindStringSubmatch(codeLine); match != nil {
			decls = append(decls, protoPackageDecl{
				name: strings.TrimSpace(match[1]),
				line: lineNum,
			})
		}
	}
	return decls
}

func checkProtoFilePrefixes(pf protoSourceFile, requiredPrefix string, forbiddenPrefixes []string) []Violation {
	req := strings.TrimSpace(requiredPrefix)
	if len(pf.packages) == 0 {
		msg := "proto file is missing a package declaration"
		if req != "" {
			msg = fmt.Sprintf("proto file is missing a package declaration (must start with %q)", req)
		}
		return []Violation{{
			Rule:    ruleProtoPackagePrefix,
			File:    pf.displayPath,
			Line:    1,
			Message: msg,
		}}
	}

	var out []Violation
	for _, decl := range pf.packages {
		if req != "" && !matchesRequiredProtoPrefix(decl.name, req) {
			out = append(out, Violation{
				Rule:    ruleProtoPackagePrefix,
				File:    pf.displayPath,
				Line:    decl.line,
				Message: fmt.Sprintf("protobuf package %q must start with required prefix %q", decl.name, req),
			})
		}
		for _, forbidden := range forbiddenPrefixes {
			forb := strings.TrimSpace(forbidden)
			if forb != "" && matchesForbiddenProtoPrefix(decl.name, forb) {
				out = append(out, Violation{
					Rule:    ruleProtoPackagePrefix,
					File:    pf.displayPath,
					Line:    decl.line,
					Message: fmt.Sprintf("protobuf package %q must not use reserved prefix %q", decl.name, forb),
				})
			}
		}
	}
	return out
}

func matchesRequiredProtoPrefix(pkg, requiredPrefix string) bool {
	base := strings.TrimSuffix(strings.TrimSpace(requiredPrefix), ".")
	if base == "" {
		return true
	}
	dotPrefix := base + "."
	return strings.HasPrefix(pkg, dotPrefix) && len(pkg) > len(dotPrefix)
}

func matchesForbiddenProtoPrefix(pkg, forbiddenPrefix string) bool {
	base := strings.TrimSuffix(strings.TrimSpace(forbiddenPrefix), ".")
	if base == "" {
		return false
	}
	return pkg == base || strings.HasPrefix(pkg, base+".")
}

func recordProtoCollisions(
	pf protoSourceFile,
	seenPaths, seenPackages map[string]protoFileOrigin,
) []Violation {
	var out []Violation
	origin := protoFileOrigin{
		rootIdx:     pf.rootIdx,
		rootPath:    pf.rootPath,
		relDir:      path.Dir(pf.relPath),
		displayPath: pf.displayPath,
	}

	if prev, exists := seenPaths[pf.relPath]; exists {
		out = append(out, Violation{
			Rule:    ruleProtoRootCollision,
			File:    pf.displayPath,
			Line:    1,
			Message: fmt.Sprintf("proto file path %q collides with %s", pf.relPath, prev.displayPath),
		})
	} else {
		seenPaths[pf.relPath] = origin
	}

	for _, decl := range pf.packages {
		prev, exists := seenPackages[decl.name]
		if !exists {
			seenPackages[decl.name] = origin
			continue
		}
		if prev.rootIdx != pf.rootIdx {
			out = append(out, Violation{
				Rule: ruleProtoRootCollision,
				File: pf.displayPath,
				Line: decl.line,
				Message: fmt.Sprintf(
					"protobuf package %q collides across proto roots (%s and %s)",
					decl.name,
					prev.displayPath,
					pf.displayPath,
				),
			})
			continue
		}
		if prev.relDir != origin.relDir {
			out = append(out, Violation{
				Rule: ruleProtoRootCollision,
				File: pf.displayPath,
				Line: decl.line,
				Message: fmt.Sprintf(
					"protobuf package %q is duplicated across directories within root %q (%s and %s)",
					decl.name,
					pf.rootPath,
					prev.displayPath,
					pf.displayPath,
				),
			})
		}
	}
	return out
}
