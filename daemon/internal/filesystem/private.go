package filesystem

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const (
	foldNames      = isWindows || runtime.GOOS == "darwin"
	maxLinkDepth   = 40
	appDataDir     = "AppData"
	roamingDir     = "Roaming"
	microsoftDir   = "Microsoft"
	credentialsDir = "Credentials"
	vaultDir       = "Vault"
	protectDir     = "Protect"
)

const (
	relationNone pathRelation = iota
	relationAncestor
	relationProtected
)

const (
	accessRead accessMode = iota
	accessStat
	accessStatLink
	accessList
	accessReadlink
	accessCanon
	accessMutate
	accessDescend
)

var commonPrivateRelPaths = []string{
	".ssh",
	".gnupg",
	".aws",
	".kube",
	".netrc",
	".git-credentials",
	".npmrc",
	".docker/config.json",
	".config/gh",
	".config/gcloud",
	".config/git/credentials",
	".codex/auth.json",
}

type pathRelation uint8

type accessMode uint8

type targetOptions struct {
	requireDir bool
	noPreempt  bool
	optional   bool
}

type protectedTarget struct {
	rel       []string
	exact     fs.FileInfo
	parent    fs.FileInfo
	tail      []string
	abs       string
	noPreempt bool
}

type resolvedPath struct {
	abs    string
	exact  fs.FileInfo
	parent fs.FileInfo
	tail   []string
}

type privateBoundary struct {
	home     string
	rawHome  string
	homeInfo fs.FileInfo
	targets  []protectedTarget
}

type boundaryWalker struct {
	boundary   *privateBoundary
	root       *os.Root
	rootInfo   fs.FileInfo
	depth      int
	parts      []string
	infos      []fs.FileInfo
	todo       []string
	leafInfo   fs.FileInfo
	links      int
	followLeaf bool
	allowLoop  bool
}

type protectedLinkWalker struct {
	boundary  *privateBoundary
	root      *os.Root
	baseDepth int
	parts     []string
	todo      []string
	links     int
}

type targetResolver struct {
	requireDir bool
	optional   bool
	cur        string
	todo       []string
	out        []resolvedPath
	links      int
}

func newPrivateBoundary(home, rawHome string, homeInfo fs.FileInfo, state, profile string, privateDirs []string, credDir string) (*privateBoundary, error) {
	b := &privateBoundary{
		home:     home,
		rawHome:  rawHome,
		homeInfo: homeInfo,
	}
	if err := b.addConfigured(state, profile, privateDirs, credDir); err != nil {
		return nil, err
	}
	if err := b.addDefaultPaths(); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *privateBoundary) addConfigured(state, profile string, privateDirs []string, credDir string) error {
	if state != "" {
		if err := b.addPath(state, targetOptions{requireDir: true, noPreempt: true}); err != nil {
			return err
		}
	}
	for _, dir := range privateDirs {
		if dir == "" {
			continue
		}
		if err := b.addPath(dir, targetOptions{noPreempt: true}); err != nil {
			return err
		}
	}
	if credDir != "" {
		if err := b.addPath(credDir, targetOptions{requireDir: true, noPreempt: true}); err != nil {
			return err
		}
	}
	if profile != "" {
		if err := b.addPath(profile, targetOptions{noPreempt: true}); err != nil {
			return err
		}
	}
	return nil
}

func (b *privateBoundary) addDefaultPaths() error {
	for _, rel := range commonPrivateRelPaths {
		if err := b.addPath(filepath.Join(b.home, filepath.FromSlash(rel)), targetOptions{optional: true}); err != nil {
			return err
		}
	}
	if runtime.GOOS == "darwin" {
		return b.addPath(filepath.Join(b.home, "Library", "Keychains"), targetOptions{optional: true})
	}
	if isWindows {
		return b.addWindowsCredentialPaths()
	}
	return nil
}

func (b *privateBoundary) addWindowsCredentialPaths() error {
	rels := [][]string{
		{appDataDir, roamingDir, microsoftDir, credentialsDir},
		{appDataDir, "Local", microsoftDir, credentialsDir},
		{appDataDir, roamingDir, microsoftDir, vaultDir},
		{appDataDir, "Local", microsoftDir, vaultDir},
		{appDataDir, roamingDir, microsoftDir, protectDir},
	}
	for _, parts := range rels {
		full := filepath.Join(append([]string{b.home}, parts...)...)
		if err := b.addPath(full, targetOptions{optional: true}); err != nil {
			return err
		}
	}
	if err := b.addWindowsEnvPaths("APPDATA", []string{credentialsDir, vaultDir, protectDir}); err != nil {
		return err
	}
	return b.addWindowsEnvPaths("LOCALAPPDATA", []string{credentialsDir, vaultDir})
}

func (b *privateBoundary) addWindowsEnvPaths(key string, leaves []string) error {
	envDir := os.Getenv(key)
	if envDir == "" || !filepath.IsAbs(envDir) {
		return nil
	}
	resolved, ok := resolveOptionalTargets(envDir)
	if !ok {
		return nil
	}
	for _, rp := range resolved {
		if !underFold(rp.abs, b.home) {
			continue
		}
		if err := b.addWindowsEnvLeaves(rp.abs, leaves); err != nil {
			return err
		}
	}
	return nil
}

func (b *privateBoundary) addWindowsEnvLeaves(base string, leaves []string) error {
	for _, leaf := range leaves {
		full := filepath.Join(base, microsoftDir, leaf)
		if err := b.addPath(full, targetOptions{optional: true}); err != nil {
			return err
		}
	}
	return nil
}

func resolveOptionalTargets(raw string) ([]resolvedPath, bool) {
	resolved, err := resolveProtectedTargets(raw, false, true)
	if err != nil {
		return nil, false
	}
	return resolved, true
}

func (b *privateBoundary) addPath(raw string, opts targetOptions) error {
	resolved, err := resolveProtectedTargets(raw, opts.requireDir, opts.optional)
	if err != nil {
		return err
	}
	for _, rp := range resolved {
		if err = rejectIfContainsHome(rp, b.home); err != nil {
			return err
		}
		rel, _ := relativeParts(rp.abs, b.home)
		b.addTarget(protectedTarget{
			rel:       rel,
			exact:     rp.exact,
			parent:    rp.parent,
			tail:      rp.tail,
			abs:       rp.abs,
			noPreempt: opts.noPreempt,
		})
	}
	if rel, ok := lexicalRelativeParts(raw, b.home); ok && len(rel) > 0 {
		b.addTarget(protectedTarget{rel: rel, noPreempt: opts.noPreempt})
	} else if b.rawHome != "" && b.rawHome != b.home {
		if rawRel, rawOK := lexicalRelativeParts(raw, b.rawHome); rawOK && len(rawRel) > 0 {
			b.addTarget(protectedTarget{rel: rawRel, noPreempt: opts.noPreempt})
		}
	}
	return nil
}

func (b *privateBoundary) addTarget(t protectedTarget) {
	if t.exact == nil && t.parent == nil && len(t.rel) > 0 {
		for _, existing := range b.targets {
			if len(existing.rel) == len(t.rel) && compareParts(t.rel, existing.rel) == relationProtected {
				if !t.noPreempt || existing.noPreempt {
					return
				}
			}
		}
	}
	b.targets = append(b.targets, t)
}

func (b *privateBoundary) checkRoot(pinned fs.FileInfo) error {
	if b == nil {
		return nil
	}
	if pinned == nil || !os.SameFile(pinned, b.homeInfo) {
		return fs.ErrPermission
	}
	return nil
}

func (b *privateBoundary) relationParts(parts []string) pathRelation {
	if b == nil {
		return relationNone
	}
	best := relationNone
	for _, t := range b.targets {
		if len(t.rel) == 0 {
			continue
		}
		rel := compareParts(parts, t.rel)
		if rel > best {
			best = rel
		}
		if best == relationProtected {
			return relationProtected
		}
	}
	return best
}

func (b *privateBoundary) matchesInfo(info fs.FileInfo) bool {
	if b == nil || info == nil {
		return false
	}
	for _, t := range b.targets {
		if t.exact != nil && os.SameFile(info, t.exact) {
			return true
		}
	}
	return false
}

func (b *privateBoundary) relationParentTail(ancInfo fs.FileInfo, rest []string) pathRelation {
	if b == nil || ancInfo == nil || len(rest) == 0 {
		return relationNone
	}
	best := relationNone
	for _, t := range b.targets {
		if t.parent == nil || len(t.tail) == 0 || !os.SameFile(ancInfo, t.parent) {
			continue
		}
		rel := compareParts(rest, t.tail)
		if rel > best {
			best = rel
		}
		if best == relationProtected {
			return relationProtected
		}
	}
	return best
}

func (b *privateBoundary) relationAbsOrInfo(abs string, info fs.FileInfo) pathRelation {
	if b == nil {
		return relationNone
	}
	if b.matchesInfo(info) {
		return relationProtected
	}
	best := relationNone
	if abs != "" {
		if rel, ok := relativeParts(abs, b.home); ok {
			best = b.relationParts(rel)
		}
		for _, t := range b.targets {
			if t.abs == "" {
				continue
			}
			r := compareAbsPaths(abs, t.abs)
			if r > best {
				best = r
			}
			if best == relationProtected {
				return relationProtected
			}
		}
	}
	return best
}

func (b *privateBoundary) checkDir(rel []string, info fs.FileInfo) error {
	if b == nil {
		return nil
	}
	if b.relationParts(rel) == relationProtected || b.matchesInfo(info) {
		return fs.ErrPermission
	}
	return nil
}

func (b *privateBoundary) checkDescend(rel []string) error {
	if b == nil {
		return nil
	}
	if b.relationParts(rel) == relationProtected {
		return fs.ErrPermission
	}
	return nil
}

func (b *privateBoundary) forbidCreateParent(rel []string) bool {
	if b == nil || len(rel) == 0 {
		return false
	}
	for _, t := range b.targets {
		if !t.noPreempt || len(t.rel) == 0 {
			continue
		}
		if compareParts(rel, t.rel) != relationNone {
			return true
		}
	}
	return false
}

func (b *privateBoundary) checkCanonical(abs string) error {
	if b == nil {
		return nil
	}
	if abs == b.home || (foldNames && strings.EqualFold(abs, b.home)) {
		return nil
	}
	rel, ok := lexicalRelativeParts(abs, b.home)
	if !ok {
		return fs.ErrPermission
	}
	if b.relationParts(rel) == relationProtected {
		return fs.ErrPermission
	}
	return nil
}

func (b *privateBoundary) checkExternal(abs string, info fs.FileInfo) error {
	if b == nil {
		return nil
	}
	if b.relationAbsOrInfo(abs, info) == relationProtected {
		return fs.ErrPermission
	}
	if rel, ok := relativeParts(abs, b.home); ok && b.relationParts(rel) == relationProtected {
		return fs.ErrPermission
	}
	for dir := abs; ; dir = filepath.Dir(dir) {
		dirInfo, ok := statIfAccessible(dir)
		if !ok {
			return nil
		}
		if b.matchesInfo(dirInfo) {
			return fs.ErrPermission
		}
		if rest, relOK := relativeParts(abs, dir); relOK && len(rest) > 0 {
			if b.relationParentTail(dirInfo, rest) == relationProtected {
				return fs.ErrPermission
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
	}
}

func statIfAccessible(path string) (fs.FileInfo, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, false
	}
	return info, true
}

func (b *privateBoundary) checkAccess(root *os.Root, baseRel []string, name string, mode accessMode) ([]string, fs.FileInfo, error) {
	if b == nil {
		return nil, nil, nil
	}
	followLeaf := mode != accessStat
	allowLoop := mode == accessStat
	rel, info, err := b.walk(root, baseRel, name, followLeaf, allowLoop)
	if err != nil {
		return nil, nil, err
	}
	relation := b.relationParts(rel)
	if relation == relationProtected || b.matchesInfo(info) {
		return nil, nil, fs.ErrPermission
	}
	if mode == accessStat && info != nil && isLinkType(info.Mode()) && b.isProtectedLink(root, rel, len(baseRel)) {
		return nil, nil, fs.ErrPermission
	}
	if mode == accessMutate && relation == relationAncestor {
		return nil, nil, fs.ErrPermission
	}
	return rel, info, nil
}

func (b *privateBoundary) walk(root *os.Root, baseRel []string, name string, followLeaf, allowLoop bool) ([]string, fs.FileInfo, error) {
	rootInfo, err := root.Stat(".")
	if err != nil {
		return nil, nil, err
	}
	if len(baseRel) == 0 && b.matchesInfo(rootInfo) {
		return nil, nil, fs.ErrPermission
	}
	w := &boundaryWalker{
		boundary:   b,
		root:       root,
		rootInfo:   rootInfo,
		depth:      len(baseRel),
		parts:      slices.Clone(baseRel),
		infos:      make([]fs.FileInfo, len(baseRel)),
		todo:       splitLocal(name),
		followLeaf: followLeaf,
		allowLoop:  allowLoop,
	}
	return w.run()
}

func (w *boundaryWalker) run() ([]string, fs.FileInfo, error) {
	for len(w.todo) > 0 {
		part := w.todo[0]
		w.todo = w.todo[1:]
		done, err := w.step(part)
		if err != nil {
			return nil, nil, err
		}
		if done {
			break
		}
	}
	if len(w.parts) == w.depth {
		w.leafInfo = w.rootInfo
	}
	return w.parts, w.leafInfo, nil
}

func (w *boundaryWalker) step(part string) (bool, error) {
	if part == "" || part == "." {
		return false, nil
	}
	if part == ".." {
		if len(w.parts) <= w.depth {
			return false, fs.ErrPermission
		}
		w.parts = w.parts[:len(w.parts)-1]
		w.infos = w.infos[:len(w.infos)-1]
		w.leafInfo = nil
		return false, nil
	}
	nextParts := append(slices.Clone(w.parts), part)
	if w.boundary.checkAncestorsAndParts(w.rootInfo, nextParts, w.infos) == relationProtected {
		return false, fs.ErrPermission
	}
	localPath := joinFromDepth(nextParts, w.depth)
	info, statErr := w.root.Lstat(localPath)
	if errors.Is(statErr, fs.ErrNotExist) {
		w.parts = nextParts
		w.infos = append(w.infos, nil)
		w.leafInfo = nil
		return false, nil
	}
	if statErr != nil {
		return false, statErr
	}
	if w.boundary.matchesInfo(info) {
		return false, fs.ErrPermission
	}
	if isLinkType(info.Mode()) && (len(w.todo) > 0 || w.followLeaf) {
		return w.expandLink(localPath, nextParts, info)
	}
	w.parts = nextParts
	w.infos = append(w.infos, info)
	w.leafInfo = info
	return false, nil
}

func (w *boundaryWalker) expandLink(localPath string, nextParts []string, info fs.FileInfo) (bool, error) {
	w.links++
	if w.links > maxLinkDepth {
		if w.allowLoop {
			w.parts = nextParts
			w.infos = append(w.infos, info)
			w.leafInfo = info
			return true, nil
		}
		return false, fs.ErrPermission
	}
	expanded, linkErr := readLocalLink(w.root, localPath)
	if linkErr != nil {
		return false, linkErr
	}
	w.todo = append(expanded, w.todo...)
	w.leafInfo = nil
	return false, nil
}

func (b *privateBoundary) checkAncestorsAndParts(rootInfo fs.FileInfo, parts []string, infos []fs.FileInfo) pathRelation {
	if b.relationParts(parts) == relationProtected {
		return relationProtected
	}
	if b.relationParentTail(rootInfo, parts) == relationProtected {
		return relationProtected
	}
	for i, info := range slices.Backward(infos) {
		if info == nil {
			continue
		}
		if b.relationParentTail(info, parts[i+1:]) == relationProtected {
			return relationProtected
		}
	}
	return relationNone
}

func (b *privateBoundary) resolveExternalAbs(target string) string {
	resolved, err := resolveProtectedTargets(target, false, true)
	if err != nil || len(resolved) == 0 {
		return target
	}
	return resolved[len(resolved)-1].abs
}

func (b *privateBoundary) shouldHide(root *os.Root, baseDepth int, dirRel []string, item fs.DirEntry) bool {
	if b == nil {
		return false
	}
	childRel := append(slices.Clone(dirRel), item.Name())
	if b.relationParts(childRel) == relationProtected {
		return true
	}
	if info, err := item.Info(); err == nil && b.matchesInfo(info) {
		return true
	}
	if isLinkType(item.Type()) {
		return b.isProtectedLink(root, childRel, baseDepth)
	}
	return false
}

func (b *privateBoundary) isProtectedLink(root *os.Root, childRel []string, baseDepth int) bool {
	w := &protectedLinkWalker{
		boundary:  b,
		root:      root,
		baseDepth: baseDepth,
		parts:     slices.Clone(childRel[:len(childRel)-1]),
		todo:      []string{childRel[len(childRel)-1]},
	}
	return w.run()
}

func (w *protectedLinkWalker) run() bool {
	for len(w.todo) > 0 {
		part := w.todo[0]
		w.todo = w.todo[1:]
		protected, done := w.step(part)
		if done {
			return protected
		}
	}
	return false
}

func (w *protectedLinkWalker) step(part string) (bool, bool) {
	if part == "" || part == "." {
		return false, false
	}
	if part == ".." {
		if len(w.parts) == 0 {
			return false, true
		}
		w.parts = w.parts[:len(w.parts)-1]
		return false, false
	}
	nextParts := append(slices.Clone(w.parts), part)
	if w.boundary.relationParts(nextParts) == relationProtected {
		return true, true
	}
	if len(nextParts) <= w.baseDepth {
		w.parts = nextParts
		return false, false
	}
	return w.inspectLocal(nextParts)
}

func (w *protectedLinkWalker) inspectLocal(nextParts []string) (bool, bool) {
	localPath := joinFromDepth(nextParts, w.baseDepth)
	info, err := w.root.Lstat(localPath)
	if err != nil {
		return false, true
	}
	if w.boundary.matchesInfo(info) {
		return true, true
	}
	if !isLinkType(info.Mode()) {
		w.parts = nextParts
		return false, false
	}
	return w.follow(localPath)
}

func (w *protectedLinkWalker) follow(localPath string) (bool, bool) {
	w.links++
	if w.links > maxLinkDepth {
		return false, true
	}
	target, err := w.root.Readlink(localPath)
	if err != nil {
		return false, true
	}
	if filepath.IsAbs(target) {
		return w.boundary.isProtectedAbsTarget(target), true
	}
	w.todo = append(splitLocal(filepath.FromSlash(target)), w.todo...)
	return false, false
}

func (b *privateBoundary) isProtectedAbsTarget(target string) bool {
	tInfo, _ := os.Stat(target)
	relPath := b.resolveExternalAbs(target)
	if b.relationAbsOrInfo(relPath, tInfo) == relationProtected {
		return true
	}
	return b.relationAbsOrInfo(target, tInfo) == relationProtected
}

func readLocalLink(root *os.Root, localPath string) ([]string, error) {
	target, err := root.Readlink(localPath)
	if err != nil || target == "" || strings.ContainsRune(target, 0) {
		return nil, fs.ErrPermission
	}
	if filepath.IsAbs(target) {
		return nil, fs.ErrPermission
	}
	if isWindows && (filepath.VolumeName(target) != "" || os.IsPathSeparator(target[0])) {
		return nil, fs.ErrPermission
	}
	return splitLocal(filepath.FromSlash(target)), nil
}

func lstatBoundaryPath(path string) (fs.FileInfo, error) {
	return os.Lstat(path)
}

func resolveProtectedTargets(raw string, requireDir, optional bool) ([]resolvedPath, error) {
	if raw == "" || strings.ContainsRune(raw, 0) || !filepath.IsAbs(raw) {
		return nil, fs.ErrPermission
	}
	cur, todo, err := splitAbs(raw)
	if err != nil {
		return nil, err
	}
	r := &targetResolver{requireDir: requireDir, optional: optional, cur: cur, todo: todo}
	return r.run()
}

func (r *targetResolver) run() ([]resolvedPath, error) {
	for len(r.todo) > 0 {
		part := r.todo[0]
		r.todo = r.todo[1:]
		done, err := r.step(part)
		if err != nil {
			return nil, err
		}
		if done {
			return r.out, nil
		}
	}
	return r.finish()
}

func (r *targetResolver) step(part string) (bool, error) {
	if part == "" || part == "." {
		return false, nil
	}
	if part == ".." {
		r.cur = filepath.Dir(r.cur)
		return false, nil
	}
	next := filepath.Join(r.cur, part)
	info, statErr := lstatBoundaryPath(next)
	if statErr != nil {
		return r.handleMissing(part, statErr)
	}
	return r.handleExisting(next, info)
}

func (r *targetResolver) handleMissing(part string, statErr error) (bool, error) {
	remaining := append([]string{part}, r.todo...)
	var (
		out []resolvedPath
		err error
	)
	if errors.Is(statErr, fs.ErrNotExist) {
		out, err = appendFutureTarget(r.out, r.cur, remaining, r.optional)
	} else {
		out, err = handleStatError(r.out, r.cur, remaining, statErr, r.optional)
	}
	if err != nil {
		return false, err
	}
	r.out = out
	return true, nil
}

func (r *targetResolver) handleExisting(next string, info fs.FileInfo) (bool, error) {
	if isLinkType(info.Mode()) {
		return r.followLink(next, info)
	}
	if len(r.todo) > 0 && !info.IsDir() {
		return r.handleNonDirParent(next, info)
	}
	if len(r.todo) == 0 && r.requireDir && !info.IsDir() {
		return false, fs.ErrInvalid
	}
	r.cur = next
	return false, nil
}

func (r *targetResolver) followLink(next string, info fs.FileInfo) (bool, error) {
	if len(r.todo) == 0 {
		r.out = append(r.out, resolvedPath{abs: next, exact: info})
	}
	r.links++
	if r.links > maxLinkDepth {
		return false, fs.ErrPermission
	}
	cur, todo, err := followAbsoluteLink(r.cur, next, r.todo)
	if err != nil {
		return false, err
	}
	r.cur, r.todo = cur, todo
	return false, nil
}

func (r *targetResolver) handleNonDirParent(next string, info fs.FileInfo) (bool, error) {
	if !r.optional {
		return false, fs.ErrPermission
	}
	tail, err := cleanFutureTail(r.todo)
	if err != nil {
		return false, err
	}
	r.out = append(r.out, resolvedPath{abs: filepath.Join(append([]string{next}, tail...)...), parent: info, tail: tail})
	return true, nil
}

func (r *targetResolver) finish() ([]resolvedPath, error) {
	finalInfo, err := lstatBoundaryPath(r.cur)
	if err != nil {
		return nil, err
	}
	if r.requireDir && !finalInfo.IsDir() {
		return nil, fs.ErrInvalid
	}
	return append(r.out, resolvedPath{abs: r.cur, exact: finalInfo}), nil
}

func appendFutureTarget(out []resolvedPath, cur string, remaining []string, optional bool) ([]resolvedPath, error) {
	parentInfo, err := lstatBoundaryPath(cur)
	if err != nil {
		if optional && errors.Is(err, fs.ErrNotExist) {
			return out, nil
		}
		return nil, fs.ErrPermission
	}
	tail, err := cleanFutureTail(remaining)
	if err != nil {
		return nil, err
	}
	if len(tail) == 0 {
		return append(out, resolvedPath{abs: cur, exact: parentInfo}), nil
	}
	return append(out, resolvedPath{abs: filepath.Join(append([]string{cur}, tail...)...), parent: parentInfo, tail: tail}), nil
}

func handleStatError(out []resolvedPath, cur string, remaining []string, statErr error, optional bool) ([]resolvedPath, error) {
	if !optional {
		return nil, statErr
	}
	parentInfo, err := lstatBoundaryPath(cur)
	if err != nil {
		return nil, fs.ErrPermission
	}
	tail, err := cleanFutureTail(remaining)
	if err != nil {
		return nil, err
	}
	return append(out, resolvedPath{abs: filepath.Join(append([]string{cur}, tail...)...), parent: parentInfo, tail: tail}), nil
}

func followAbsoluteLink(cur, linkPath string, todo []string) (string, []string, error) {
	target, err := os.Readlink(linkPath)
	if err != nil || target == "" || strings.ContainsRune(target, 0) {
		return "", nil, fs.ErrPermission
	}
	target = normalizeWindowsLinkTarget(target)
	if filepath.IsAbs(target) {
		newCur, targetParts, splitErr := splitAbs(target)
		if splitErr != nil {
			return "", nil, splitErr
		}
		return newCur, append(targetParts, todo...), nil
	}
	if isWindows && (filepath.VolumeName(target) != "" || os.IsPathSeparator(target[0])) {
		return "", nil, fs.ErrPermission
	}
	return cur, append(splitLocal(filepath.FromSlash(target)), todo...), nil
}

func normalizeWindowsLinkTarget(target string) string {
	if !isWindows {
		return target
	}
	target = strings.TrimPrefix(target, `\??\`)
	if rest, ok := strings.CutPrefix(target, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	if rest, ok := strings.CutPrefix(target, `\\?\`); ok && len(rest) >= 2 && rest[1] == ':' {
		return rest
	}
	return target
}

func cleanFutureTail(remaining []string) ([]string, error) {
	var tail []string
	for _, part := range remaining {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(tail) == 0 {
				return nil, fs.ErrPermission
			}
			tail = tail[:len(tail)-1]
			continue
		}
		tail = append(tail, part)
	}
	return tail, nil
}

func rejectIfContainsHome(rp resolvedPath, home string) error {
	if rp.exact != nil {
		return outside(home, rp.exact)
	}
	if rp.abs == home || (foldNames && strings.EqualFold(rp.abs, home)) {
		return fs.ErrPermission
	}
	if compareAbsPaths(home, rp.abs) == relationProtected {
		return fs.ErrPermission
	}
	return nil
}

func matchHomeDir(basePath string, baseInfo fs.FileInfo, homeFn func() (string, error)) (string, string, fs.FileInfo, bool) {
	if isSystemRoot(basePath) || baseInfo == nil || homeFn == nil {
		return "", "", nil, false
	}
	rawHome, err := homeFn()
	if err != nil || rawHome == "" || !filepath.IsAbs(rawHome) {
		return "", "", nil, false
	}
	homePath, homeInfo, err := physicalDirectory(rawHome)
	if err != nil || isSystemRoot(homePath) {
		return "", "", nil, false
	}
	if !os.SameFile(baseInfo, homeInfo) {
		return "", "", nil, false
	}
	return homePath, rawHome, homeInfo, true
}

func isSystemRoot(path string) bool {
	if path == "" {
		return false
	}
	clean := filepath.Clean(path)
	if filepath.Dir(clean) == clean {
		return true
	}
	vol := filepath.VolumeName(clean)
	if vol == "" {
		return clean == string(filepath.Separator)
	}
	return strings.Trim(clean[len(vol):], `\/`) == ""
}

func excludeAdditionalPaths(base string, project fs.FileInfo, paths []string) error {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if err := excludeProtectedPath(p, base, project); err != nil {
			return err
		}
	}
	return nil
}

func excludeProtectedPath(name, base string, project fs.FileInfo) error {
	resolved, err := resolveProtectedTargets(name, false, false)
	if err != nil {
		return err
	}
	for _, rp := range resolved {
		if rp.exact != nil {
			if outsideErr := outside(base, rp.exact); outsideErr != nil {
				return outsideErr
			}
			if outsideErr := outside(rp.abs, project); outsideErr != nil {
				return outsideErr
			}
			continue
		}
		if rp.parent != nil {
			if outsideErr := excludeParent(rp.abs, project); outsideErr != nil {
				return outsideErr
			}
		}
	}
	return nil
}

func splitAbs(raw string) (string, []string, error) {
	if !filepath.IsAbs(raw) {
		return "", nil, fs.ErrPermission
	}
	if isWindows {
		vol := filepath.VolumeName(raw)
		if vol == "" {
			return "", nil, fs.ErrPermission
		}
		root := vol + string(filepath.Separator)
		rest := strings.TrimLeft(filepath.FromSlash(raw[len(vol):]), `\/`)
		return root, splitLocal(rest), nil
	}
	rest := strings.TrimLeft(raw, "/")
	return "/", splitLocal(rest), nil
}

func splitLocal(path string) []string {
	if path == "" || path == "." {
		return nil
	}
	var parts []string
	for part := range strings.SplitSeq(path, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		parts = append(parts, part)
	}
	return parts
}

func joinFromDepth(parts []string, depth int) string {
	if len(parts) <= depth {
		return "."
	}
	return filepath.Join(parts[depth:]...)
}

func relativeParts(path, base string) ([]string, bool) {
	if !underFold(path, base) {
		return nil, false
	}
	rest := strings.TrimLeft(path[len(base):], `\/`)
	if rest == "" {
		return nil, true
	}
	return splitLocal(filepath.FromSlash(rest)), true
}

func lexicalRelativeParts(path, base string) ([]string, bool) {
	if path == "" || base == "" || !underFold(path, base) {
		return nil, false
	}
	rest := strings.TrimLeft(path[len(base):], `\/`)
	if rest == "" {
		return nil, true
	}
	parts := splitLocal(filepath.FromSlash(rest))
	if slices.Contains(parts, "..") {
		return nil, false
	}
	return parts, true
}

func underFold(path, base string) bool {
	if base == "" || len(path) < len(base) {
		return false
	}
	prefix := path[:len(base)]
	if prefix != base && (!foldNames || !strings.EqualFold(prefix, base)) {
		return false
	}
	return len(path) == len(base) || os.IsPathSeparator(path[len(base)]) || os.IsPathSeparator(base[len(base)-1])
}

func compareAbsPaths(candidate, target string) pathRelation {
	cRoot, cParts, cErr := splitAbs(candidate)
	tRoot, tParts, tErr := splitAbs(target)
	if cErr != nil || tErr != nil {
		return relationNone
	}
	if !samePart(cRoot, tRoot) {
		return relationNone
	}
	return compareParts(cParts, tParts)
}

func compareParts(candidate, target []string) pathRelation {
	if len(target) == 0 {
		return relationNone
	}
	n := min(len(candidate), len(target))
	for i := range n {
		if !samePart(candidate[i], target[i]) {
			return relationNone
		}
	}
	if len(candidate) < len(target) {
		return relationAncestor
	}
	return relationProtected
}

func samePart(a, b string) bool {
	if a == b {
		return true
	}
	return foldNames && strings.EqualFold(a, b)
}

func isLinkType(mode fs.FileMode) bool {
	if mode&fs.ModeSymlink != 0 {
		return true
	}
	return isWindows && mode&fs.ModeIrregular != 0
}
