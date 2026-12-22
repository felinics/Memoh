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
	ruleStoreAPILeak    = "rule6_store_api_leak"
	publicSubpkgName    = "public"
	spiSubpkgName       = "spi"
	pgconnImportPath    = "github.com/jackc/pgconn"
	pgtypeImportPath    = "github.com/jackc/pgtype"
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

type storeAPILeakWalker struct {
	pkg        *types.Package
	seen       map[types.Type]bool
	seenNamed  map[*types.TypeName]bool
	violations []Violation
	seenLeaks  map[string]bool
}

// CheckExportedAPILeaks type-checks exported declarations of all server/kernel/*,
// cli/clikit, server/domains/*/public, and server/domains/*/spi packages in moduleDir
// and reports any exposed unexported or internal/ types.
func CheckExportedAPILeaks(ctx context.Context, moduleDir, module string, includeKernel bool) ([]Violation, error) {
	pkgs, err := importExportedTargets(ctx, moduleDir, includeKernel, func(pkgPath string) bool {
		return isContractImportPath(pkgPath, module, includeKernel)
	})
	if err != nil {
		return nil, err
	}

	var violations []Violation
	for _, tpkg := range pkgs {
		violations = append(violations, FindPackageTypeLeaks(tpkg)...)
	}
	return violations, nil
}

// CheckStoreAPIPurity type-checks exported declarations of all server/domains/*/internal/store
// packages in moduleDir and rejects any exported type, field, function, or method whose type graph
// exposes pgx, pgconn, pgtype, server/kernel/db/raw, or */sqlcgen.
func CheckStoreAPIPurity(ctx context.Context, moduleDir, module string) ([]Violation, error) {
	pkgs, err := importExportedTargets(ctx, moduleDir, false, func(pkgPath string) bool {
		return isDomainStoreImportPath(pkgPath, module)
	})
	if err != nil {
		return nil, err
	}

	var violations []Violation
	for _, tpkg := range pkgs {
		violations = append(violations, FindStoreAPILeaks(tpkg)...)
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

// FindStoreAPILeaks inspects all exported declarations of a domain store package and returns
// violations for any direct or transitive exposure of forbidden persistence driver or sqlcgen types.
func FindStoreAPILeaks(pkg *types.Package) []Violation {
	w := &storeAPILeakWalker{
		pkg:       pkg,
		seen:      make(map[types.Type]bool),
		seenNamed: make(map[*types.TypeName]bool),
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

func importExportedTargets(
	ctx context.Context,
	moduleDir string,
	includeKernel bool,
	matchTarget func(string) bool,
) ([]*types.Package, error) {
	exports, targets, err := loadExportedPackages(ctx, moduleDir, includeKernel, matchTarget)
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

	pkgs := make([]*types.Package, 0, len(targets))
	for _, pkgPath := range targets {
		tpkg, err := imp.Import(pkgPath)
		if err != nil {
			return nil, fmt.Errorf("import %s: %w", pkgPath, err)
		}
		pkgs = append(pkgs, tpkg)
	}
	return pkgs, nil
}

func loadExportedPackages(
	ctx context.Context,
	moduleDir string,
	includeKernel bool,
	matchTarget func(string) bool,
) (map[string]string, []string, error) {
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
		if len(pkg.Match) > 0 && matchTarget(pkg.ImportPath) {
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

func isDomainStoreImportPath(pkgPath, module string) bool {
	rest, ok := strings.CutPrefix(pkgPath, module+"/server/domains/")
	if !ok || rest == "" {
		return false
	}
	domain, sub, hasSlash := strings.Cut(rest, "/")
	return hasSlash && domain != "" && sub == "internal/store"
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
		for tp := range tt.TypeParams().TypeParams() {
			w.walk(label, tp.Constraint())
		}
		for tp := range tt.RecvTypeParams().TypeParams() {
			w.walk(label, tp.Constraint())
		}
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

func (w *storeAPILeakWalker) inspectObject(obj types.Object) {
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

func (w *storeAPILeakWalker) inspectTypeName(obj *types.TypeName) {
	if alias, ok := obj.Type().(*types.Alias); ok {
		w.walkTypeParams(obj.Name(), alias.TypeParams())
		w.walkType("type "+obj.Name(), alias.Rhs())
		return
	}
	named, ok := obj.Type().(*types.Named)
	if !ok {
		return
	}
	w.walkTypeParams(obj.Name(), named.TypeParams())
	w.inspectNamedMembers(obj.Name(), named)
}

func (w *storeAPILeakWalker) walkTypeParams(owner string, list *types.TypeParamList) {
	if list == nil {
		return
	}
	for tp := range list.TypeParams() {
		w.walkType("type "+owner+"["+tp.Obj().Name()+"]", tp.Constraint())
	}
}

func (w *storeAPILeakWalker) inspectNamedMembers(owner string, named *types.Named) {
	switch u := named.Underlying().(type) {
	case *types.Struct:
		w.inspectStructFields(owner, u, make(map[*types.Struct]bool))
	case *types.Interface:
		w.inspectInterface(owner, u)
		return
	default:
		w.walkType("type "+owner, u)
	}
	w.inspectMethods(owner, named)
}

func (w *storeAPILeakWalker) inspectStructFields(owner string, st *types.Struct, seen map[*types.Struct]bool) {
	if seen[st] {
		return
	}
	seen[st] = true
	for f := range st.Fields() {
		if f.Embedded() && !f.Exported() {
			w.checkEmbeddedTypeNames("embed "+owner+"."+f.Name(), f.Type())
			if inner, ok := embeddedStructType(f.Type()); ok {
				w.inspectStructFields(owner, inner, seen)
			}
			continue
		}
		if !f.Exported() {
			continue
		}
		w.walkType("field "+owner+"."+f.Name(), f.Type())
	}
}

func (w *storeAPILeakWalker) checkEmbeddedTypeNames(label string, t types.Type) {
	for {
		switch tt := t.(type) {
		case *types.Pointer:
			t = tt.Elem()
		case *types.Alias:
			if w.checkForbiddenTypeName(label, tt.Obj()) || isBlessedDBFacade(tt.Obj()) {
				return
			}
			for arg := range tt.TypeArgs().Types() {
				w.walkType(label, arg)
			}
			t = tt.Rhs()
		case *types.Named:
			if w.checkForbiddenTypeName(label, tt.Obj()) {
				return
			}
			for arg := range tt.TypeArgs().Types() {
				w.walkType(label, arg)
			}
			return
		default:
			return
		}
	}
}

func (w *storeAPILeakWalker) inspectInterface(owner string, iface *types.Interface) {
	for m := range iface.Methods() {
		if m.Exported() {
			w.walkType("method "+owner+"."+m.Name(), m.Type())
		}
	}
	for emb := range iface.EmbeddedTypes() {
		w.walkType("embed "+owner, emb)
	}
}

func (w *storeAPILeakWalker) inspectMethods(owner string, named *types.Named) {
	pointers := types.NewMethodSet(types.NewPointer(named))
	for sel := range pointers.Methods() {
		m := sel.Obj()
		if !m.Exported() {
			continue
		}
		w.walkType("method "+owner+"."+m.Name(), m.Type())
	}
}

func (w *storeAPILeakWalker) walkType(label string, t types.Type) {
	clear(w.seen)
	clear(w.seenNamed)
	w.walk(label, t)
}

func (w *storeAPILeakWalker) walk(label string, t types.Type) {
	if t == nil || w.seen[t] {
		return
	}
	w.seen[t] = true

	switch tt := t.(type) {
	case *types.Named:
		w.walkNamed(label, tt)
	case *types.Alias:
		w.walkAlias(label, tt)
	case *types.Map:
		w.walk(label, tt.Key())
		w.walk(label, tt.Elem())
	case interface{ Elem() types.Type }:
		w.walk(label, tt.Elem())
	case *types.Signature:
		for tp := range tt.TypeParams().TypeParams() {
			w.walk(label, tp.Constraint())
		}
		for tp := range tt.RecvTypeParams().TypeParams() {
			w.walk(label, tp.Constraint())
		}
		w.walkTuple(label, tt.Params())
		w.walkTuple(label, tt.Results())
	default:
		w.walkAggregateType(label, tt)
	}
}

func (w *storeAPILeakWalker) walkAlias(label string, tt *types.Alias) {
	if w.checkForbiddenTypeName(label, tt.Obj()) {
		return
	}
	for arg := range tt.TypeArgs().Types() {
		w.walk(label, arg)
	}
	if isBlessedDBFacade(tt.Obj()) {
		return
	}
	w.walk(label, tt.Rhs())
}

func (w *storeAPILeakWalker) walkNamed(label string, tt *types.Named) {
	if w.checkForbiddenTypeName(label, tt.Obj()) {
		return
	}
	for arg := range tt.TypeArgs().Types() {
		w.walk(label, arg)
	}
	obj := tt.Obj()
	if obj == nil || obj.Pkg() == nil || isBlessedDBFacade(obj) || isStdlibImportPath(obj.Pkg().Path()) {
		return
	}
	if obj.Pkg() == w.pkg && obj.Exported() {
		return
	}
	if w.seenNamed[obj] {
		return
	}
	w.seenNamed[obj] = true
	w.walkNamedBody(label, tt)
}

func (w *storeAPILeakWalker) walkNamedBody(label string, tt *types.Named) {
	switch u := tt.Underlying().(type) {
	case *types.Struct:
		w.walkStruct(label, u)
	case *types.Interface:
		w.walkInterface(label, u)
		return
	default:
		w.walk(label, u)
	}
	pointers := types.NewMethodSet(types.NewPointer(tt))
	for sel := range pointers.Methods() {
		m := sel.Obj()
		if m.Exported() {
			w.walk(label, m.Type())
		}
	}
}

func (w *storeAPILeakWalker) walkAggregateType(label string, t types.Type) {
	switch tt := t.(type) {
	case *types.Struct:
		w.walkStruct(label, tt)
	case *types.Interface:
		w.walkInterface(label, tt)
	case *types.Union:
		for term := range tt.Terms() {
			w.walk(label, term.Type())
		}
	case *types.TypeParam:
		w.walk(label, tt.Constraint())
	}
}

func (w *storeAPILeakWalker) walkStruct(label string, st *types.Struct) {
	for f := range st.Fields() {
		if f.Exported() || f.Embedded() {
			w.walk(label, f.Type())
		}
	}
}

func (w *storeAPILeakWalker) walkInterface(label string, iface *types.Interface) {
	for m := range iface.Methods() {
		if m.Exported() {
			w.walk(label, m.Type())
		}
	}
	for emb := range iface.EmbeddedTypes() {
		w.walk(label, emb)
	}
}

func (w *storeAPILeakWalker) walkTuple(label string, tuple *types.Tuple) {
	for v := range tuple.Variables() {
		w.walk(label, v.Type())
	}
}

func (w *storeAPILeakWalker) checkForbiddenTypeName(label string, obj *types.TypeName) bool {
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	pkgPath := obj.Pkg().Path()
	if !isForbiddenStoreAPIPackage(pkgPath) {
		return false
	}
	detail := pkgPath + "." + obj.Name()
	if w.seenLeaks == nil {
		w.seenLeaks = make(map[string]bool)
	}
	key := label + "|" + detail
	if !w.seenLeaks[key] {
		w.seenLeaks[key] = true
		w.violations = append(w.violations, Violation{
			Rule:    ruleStoreAPILeak,
			File:    w.pkg.Path(),
			Message: fmt.Sprintf("%s exposes forbidden persistence type %s", label, detail),
		})
	}
	return true
}

func isForbiddenStoreAPIPackage(pkgPath string) bool {
	if packageWithin(pkgPath, pgxImportPath) ||
		packageWithin(pkgPath, pgconnImportPath) ||
		packageWithin(pkgPath, pgtypeImportPath) ||
		packageWithin(pkgPath, rawImportPath) {
		return true
	}
	if strings.HasSuffix(pkgPath, "/server/kernel/db/raw") || strings.Contains(pkgPath, "/server/kernel/db/raw/") {
		return true
	}
	return strings.HasSuffix(pkgPath, "/sqlcgen") || strings.Contains(pkgPath, "/sqlcgen/")
}

func isBlessedDBFacade(obj *types.TypeName) bool {
	return obj != nil && obj.Exported() && obj.Pkg() != nil && obj.Pkg().Path() == dbImportPath
}

func isStdlibImportPath(pkgPath string) bool {
	if pkgPath == "" {
		return true
	}
	first, _, _ := strings.Cut(pkgPath, "/")
	return !strings.Contains(first, ".")
}
