package policy

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go/importer"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
)

const (
	ruleExportedAPILeak = "rule6_exported_api_leak"
	publicSubpkgName    = "public"
	spiSubpkgName       = "spi"
)

type goListPackage struct {
	ImportPath string   `json:"ImportPath"`
	Export     string   `json:"Export"`
	Match      []string `json:"Match"`
}

type typeLeakWalker struct {
	pkg        *types.Package
	seen       map[types.Type]bool
	violations []Violation
	seenLeaks  map[string]bool
}

// CheckExportedAPILeaks type-checks exported declarations of all server/kernel/*,
// cli/clikit, server/domains/*/public, and server/domains/*/spi packages in moduleDir
// and reports any exposed unexported or internal/ types.
func CheckExportedAPILeaks(ctx context.Context, moduleDir, module string, includeKernel bool) ([]Violation, error) {
	exports, targets, err := loadExportedPackages(ctx, moduleDir, module, includeKernel)
	if err != nil {
		return nil, err
	}

	fset := token.NewFileSet()
	imp := importer.ForCompiler(fset, "gc", func(pkgPath string) (io.ReadCloser, error) {
		exportFile, ok := exports[pkgPath]
		if !ok || exportFile == "" {
			return nil, fmt.Errorf("missing export archive for %s", pkgPath)
		}
		return os.Open(exportFile) //nolint:gosec // G304: exportFile is produced by `go list -export` from the local Go build cache.
	})

	var violations []Violation
	for _, pkgPath := range targets {
		tpkg, err := imp.Import(pkgPath)
		if err != nil {
			return nil, fmt.Errorf("import %s: %w", pkgPath, err)
		}
		violations = append(violations, FindPackageTypeLeaks(tpkg)...)
	}
	return violations, nil
}

// FindPackageTypeLeaks inspects all exported declarations of pkg and returns
// violations for any exposed unexported or internal/ types.
func FindPackageTypeLeaks(pkg *types.Package) []Violation {
	w := &typeLeakWalker{
		pkg:  pkg,
		seen: make(map[types.Type]bool),
	}
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		obj := scope.Lookup(name)
		if !obj.Exported() {
			continue
		}
		w.inspectObject(obj)
	}
	return w.violations
}

func loadExportedPackages(ctx context.Context, moduleDir, module string, includeKernel bool) (map[string]string, []string, error) {
	cmd := buildGoListCommand(ctx, moduleDir, includeKernel)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, nil, fmt.Errorf("go list -export: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	exports := make(map[string]string)
	var targets []string
	dec := jsontext.NewDecoder(&stdout)
	for {
		var pkg goListPackage
		if err := json.UnmarshalDecode(dec, &pkg); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, nil, fmt.Errorf("decode go list output: %w", err)
		}
		if pkg.Export != "" {
			exports[pkg.ImportPath] = pkg.Export
		}
		if len(pkg.Match) > 0 && isContractImportPath(pkg.ImportPath, module, includeKernel) {
			targets = append(targets, pkg.ImportPath)
		}
	}
	slices.Sort(targets)
	return exports, targets, nil
}

func buildGoListCommand(ctx context.Context, moduleDir string, includeKernel bool) *exec.Cmd {
	var cmd *exec.Cmd
	if includeKernel {
		cmd = exec.CommandContext(ctx, "go", "list", "-export", "-json", "-deps", "./server/kernel/...", "./cli/clikit/...", "./server/domains/...")
	} else {
		cmd = exec.CommandContext(ctx, "go", "list", "-export", "-json", "-deps", "./server/domains/...")
	}
	cmd.Dir = moduleDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	return cmd
}

func isContractImportPath(pkgPath, module string, includeKernel bool) bool {
	if includeKernel && (pkgPath == module+"/server/kernel" || strings.HasPrefix(pkgPath, module+"/server/kernel/") ||
		pkgPath == module+"/cli/clikit" || strings.HasPrefix(pkgPath, module+"/cli/clikit/")) {
		return true
	}
	rest, ok := strings.CutPrefix(pkgPath, module+"/server/domains/")
	if !ok || rest == "" {
		return false
	}
	_, sub, hasSlash := strings.Cut(rest, "/")
	return hasSlash && isDomainContractSubpkg(sub)
}

func isDomainContractSubpkg(sub string) bool {
	return sub == publicSubpkgName || strings.HasPrefix(sub, publicSubpkgName+"/") ||
		sub == spiSubpkgName || strings.HasPrefix(sub, spiSubpkgName+"/")
}

func (w *typeLeakWalker) inspectObject(obj types.Object) {
	switch o := obj.(type) {
	case *types.Const:
		w.walkType("const "+o.Name(), o.Type())
	case *types.Var:
		w.walkType("var "+o.Name(), o.Type())
	case *types.Func:
		w.walkType("func "+o.Name(), o.Type())
	case *types.TypeName:
		w.inspectTypeName(o)
	}
}

func (w *typeLeakWalker) inspectTypeName(obj *types.TypeName) {
	if alias, ok := obj.Type().(*types.Alias); ok {
		if list := alias.TypeParams(); list != nil {
			for tp := range list.TypeParams() {
				w.walkType("type "+obj.Name()+"["+tp.Obj().Name()+"]", tp.Constraint())
			}
		}
		// Check the aliased target's own declaration without recursing into
		// phantom type arguments (e.g. type UserID = typeid.ID[userPrefix]).
		switch target := types.Unalias(alias).(type) {
		case *types.Named:
			w.checkTypeName("type "+obj.Name(), target.Obj())
			if target.Obj().Pkg() != nil && isInternalImportPath(target.Obj().Pkg().Path()) {
				w.inspectNamedMembers(obj.Name(), target)
			}
		default:
			w.walkType("type "+obj.Name(), alias.Rhs())
		}
		return
	}
	named, ok := obj.Type().(*types.Named)
	if !ok {
		return
	}
	if list := named.TypeParams(); list != nil {
		for tp := range list.TypeParams() {
			w.walkType("type "+obj.Name()+"["+tp.Obj().Name()+"]", tp.Constraint())
		}
	}
	w.inspectNamedMembers(obj.Name(), named)
}

func (w *typeLeakWalker) inspectNamedMembers(owner string, named *types.Named) {
	switch u := named.Underlying().(type) {
	case *types.Struct:
		w.inspectStructFields(owner, u)
	case *types.Interface:
		w.inspectInterface(owner, u)
		return
	}
	w.inspectMethods(owner, named)
}

func (w *typeLeakWalker) inspectStructFields(owner string, st *types.Struct) {
	for f := range st.Fields() {
		if f.Embedded() && !f.Exported() {
			if inner, ok := embeddedStructType(f.Type()); ok {
				w.inspectStructFields(owner, inner)
			}
			continue
		}
		if !f.Exported() {
			continue
		}
		w.walkType("field "+owner+"."+f.Name(), f.Type())
	}
}

func (w *typeLeakWalker) inspectInterface(owner string, iface *types.Interface) {
	for m := range iface.Methods() {
		if m.Exported() {
			w.walkType("method "+owner+"."+m.Name(), m.Type())
		}
	}
	for emb := range iface.EmbeddedTypes() {
		w.walkType("embed "+owner, emb)
	}
}

func (w *typeLeakWalker) inspectMethods(owner string, named *types.Named) {
	pointers := types.NewMethodSet(types.NewPointer(named))
	for sel := range pointers.Methods() {
		m := sel.Obj()
		if !m.Exported() {
			continue
		}
		w.walkType("method "+owner+"."+m.Name(), m.Type())
	}
}

func (w *typeLeakWalker) walkType(contextLabel string, t types.Type) {
	clear(w.seen)
	w.walk(contextLabel, t)
}

func (w *typeLeakWalker) walk(label string, t types.Type) {
	if t == nil || w.seen[t] {
		return
	}
	w.seen[t] = true

	switch tt := t.(type) {
	case *types.Named:
		w.checkTypeName(label, tt.Obj())
		for arg := range tt.TypeArgs().Types() {
			w.walk(label, arg)
		}
	case *types.Alias:
		// An alias is a name of its own: whatever it stands for is exposed on
		// purpose; only flag if the alias itself is unexported or internal.
		w.checkTypeName(label, tt.Obj())
		for arg := range tt.TypeArgs().Types() {
			w.walk(label, arg)
		}
	case *types.Map:
		w.walk(label, tt.Key())
		w.walk(label, tt.Elem())
	case interface{ Elem() types.Type }:
		w.walk(label, tt.Elem())
	case *types.Signature:
		w.walkTuple(label, tt.Params())
		w.walkTuple(label, tt.Results())
	default:
		w.walkAggregateType(label, tt)
	}
}

func (w *typeLeakWalker) walkAggregateType(label string, t types.Type) {
	switch tt := t.(type) {
	case *types.Struct:
		for f := range tt.Fields() {
			if f.Exported() {
				w.walk(label, f.Type())
			}
		}
	case *types.Interface:
		for m := range tt.ExplicitMethods() {
			if m.Exported() {
				w.walk(label, m.Type())
			}
		}
		for emb := range tt.EmbeddedTypes() {
			w.walk(label, emb)
		}
	case *types.Union:
		for term := range tt.Terms() {
			w.walk(label, term.Type())
		}
	case *types.TypeParam:
		w.walk(label, tt.Constraint())
	}
}

func (w *typeLeakWalker) walkTuple(label string, tuple *types.Tuple) {
	for v := range tuple.Variables() {
		w.walk(label, v.Type())
	}
}

func (w *typeLeakWalker) checkTypeName(label string, obj *types.TypeName) {
	if obj == nil || obj.Pkg() == nil {
		return
	}
	pkgPath := obj.Pkg().Path()
	var detail string
	switch {
	case isInternalImportPath(pkgPath):
		detail = "internal type " + pkgPath + "." + obj.Name()
	case !obj.Exported():
		detail = "unexported type " + obj.Name()
	default:
		return
	}
	if w.seenLeaks == nil {
		w.seenLeaks = make(map[string]bool)
	}
	key := label + "|" + detail
	if w.seenLeaks[key] {
		return
	}
	w.seenLeaks[key] = true
	w.violations = append(w.violations, Violation{
		Rule:    ruleExportedAPILeak,
		File:    w.pkg.Path(),
		Message: fmt.Sprintf("%s exposes %s", label, detail),
	})
}

func embeddedStructType(t types.Type) (*types.Struct, bool) {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	st, ok := t.Underlying().(*types.Struct)
	return st, ok
}

func isInternalImportPath(pkgPath string) bool {
	return strings.HasSuffix(pkgPath, "/internal") || strings.Contains(pkgPath, "/internal/")
}
