package patch

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
)

type memEntry struct {
	text string
	mode fs.FileMode
}

type memFiles struct {
	files map[string]memEntry
}

type nativeDispatch struct {
	memFiles
	calls int
	last  string
}

func (m memFiles) FileCapabilities() fileops.FileCapabilities {
	return fileops.FileCapabilities{
		CreateExclusive:       true,
		ReplacePreservingMode: true,
		RenameExclusive:       true,
		RemoveNonRecursive:    true,
	}
}

func (m memFiles) Stat(_ context.Context, name string) (fileops.FileInfo, error) {
	f, ok := m.files[name]
	if !ok {
		return fileops.FileInfo{}, fs.ErrNotExist
	}
	return fileops.FileInfo{Name: name, Mode: f.mode, Size: int64(len(f.text))}, nil
}

func (m memFiles) ReadFile(_ context.Context, name string) ([]byte, error) {
	f, ok := m.files[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	if !f.mode.IsRegular() {
		return nil, fileops.ErrUnsupported
	}
	return []byte(f.text), nil
}

func (m memFiles) ReadDir(_ context.Context, _ string) ([]fileops.FileInfo, error) {
	return nil, fileops.ErrUnsupported
}

func (m memFiles) WriteFile(_ context.Context, name string, data []byte, mode fs.FileMode) error {
	m.files[name] = memEntry{text: string(data), mode: mode}
	return nil
}

func (m memFiles) CreateExclusive(_ context.Context, name string, data []byte, mode fs.FileMode) error {
	if _, ok := m.files[name]; ok {
		return fs.ErrExist
	}
	m.files[name] = memEntry{text: string(data), mode: mode}
	return nil
}

func (m memFiles) MkdirAll(_ context.Context, _ string, _ fs.FileMode) error {
	return fileops.ErrUnsupported
}

func (m memFiles) Rename(_ context.Context, _, _ string) error {
	return fileops.ErrUnsupported
}

func (m memFiles) RenameExclusive(_ context.Context, from, to string) error {
	if _, ok := m.files[to]; ok {
		return fs.ErrExist
	}
	f, ok := m.files[from]
	if !ok {
		return fs.ErrNotExist
	}
	m.files[to] = f
	delete(m.files, from)
	return nil
}

func (m memFiles) Remove(_ context.Context, name string) error {
	if _, ok := m.files[name]; !ok {
		return fs.ErrNotExist
	}
	delete(m.files, name)
	return nil
}

func (m memFiles) RemoveAll(_ context.Context, _ string) error {
	return fileops.ErrUnsupported
}

func (n *nativeDispatch) ApplyPatch(ctx context.Context, input string) (*Result, error) {
	n.calls++
	n.last = input
	// Run the same engine directly on the underlying file set to verify parity.
	return Apply(ctx, n.memFiles, input)
}

func TestParseCompatShapesAndBoundaries(t *testing.T) {
	t.Parallel()
	const mixed = "\n  *** Begin Patch \n" +
		"*** Add File: add.txt  \n" +
		"+first\n+\n+third  \n" +
		"*** Update File: old.txt\n" +
		"*** Move to: moved.txt  \n" +
		" implicit context\n" +
		"-old implicit\n" +
		"+new implicit\n" +
		"@@ first anchor  \n" +
		" context before  \n" +
		"\n" +
		"-old  \n" +
		"+new  \n" +
		"@@ second anchor\n" +
		"-old second\n" +
		"+new second\n" +
		"*** End of File  \n" +
		"\n" +
		"@@ third anchor\n" +
		" *** Update File: literal.txt\n" +
		"+\n" +
		"-\n" +
		" \n" +
		"*** Delete File: delete.txt\n" +
		"*** Add File: tail.txt\n" +
		"++starts with plus\n" +
		"+-starts with minus\n" +
		"+*** Update File: content.txt\n" +
		" *** End Patch  \n\n"
	parsed, err := parse(mixed)
	if err != nil {
		t.Fatalf("parse mixed patch: %v", err)
	}
	if len(parsed) != 4 {
		t.Fatalf("got %d edits, want 4", len(parsed))
	}
	if string(parsed[0].data) != "first\n\nthird  \n" || parsed[0].added != 3 {
		t.Fatalf("unexpected add edit: %+v", parsed[0])
	}
	upd := parsed[1]
	if upd.op != opMove || upd.path != "old.txt" || upd.to != "moved.txt" || len(upd.hunks) != 4 || upd.added != 4 || upd.removed != 4 {
		t.Fatalf("unexpected move/update edit: %+v", upd)
	}
	if upd.hunks[0].anchor != "" || !slices.Equal(upd.hunks[0].old, []string{"implicit context", "old implicit"}) ||
		!slices.Equal(upd.hunks[0].context, []contextPair{{0, 0}}) {
		t.Fatalf("unexpected implicit first chunk: %+v", upd.hunks[0])
	}
	if upd.hunks[1].anchor != "first anchor" || !slices.Equal(upd.hunks[1].old, []string{"context before  ", "", "old  "}) ||
		!slices.Equal(upd.hunks[1].next, []string{"context before  ", "", "new  "}) {
		t.Fatalf("unexpected second chunk: %+v", upd.hunks[1])
	}
	if upd.hunks[2].anchor != "second anchor" || !upd.hunks[2].atEnd {
		t.Fatalf("unexpected third chunk: %+v", upd.hunks[2])
	}
	if upd.hunks[3].anchor != "third anchor" || !slices.Equal(upd.hunks[3].old, []string{"*** Update File: literal.txt", "", ""}) ||
		!slices.Equal(upd.hunks[3].next, []string{"*** Update File: literal.txt", "", ""}) ||
		!slices.Equal(upd.hunks[3].context, []contextPair{{0, 0}, {2, 2}}) {
		t.Fatalf("unexpected fourth chunk: %+v", upd.hunks[3])
	}
	if string(parsed[3].data) != "+starts with plus\n-starts with minus\n*** Update File: content.txt\n" {
		t.Fatalf("unexpected tail add edit: %q", parsed[3].data)
	}
}

func TestParseCompatPreservesNonShellAndSafetyRejections(t *testing.T) {
	t.Parallel()
	const valid = "*** Begin Patch\n*** Add File: a.txt\n+hi\n*** End Patch"
	invalid := map[string]string{
		"empty patch":                "*** Begin Patch\n*** End Patch",
		"heredoc plain":              "<<EOF\n" + valid + "\nEOF\n",
		"heredoc single":             "<<'EOF'\n" + valid + "\nEOF\n",
		"heredoc double":             "<<\"EOF\"\n" + valid + "\nEOF\n",
		"environment id":             "*** Begin Patch\n*** Environment ID: remote\n*** Add File: a.txt\n+hi\n*** End Patch",
		"trailing content":           valid + "\nextra",
		"double end marker":          valid + "\n*** End Patch",
		"stray carriage return":      strings.ReplaceAll(valid, "+hi", "+h\ri"),
		"bad hunk header":            "*** Begin Patch\nbad\n*** End Patch",
		"bad add body":               "*** Begin Patch\n*** Add File: a.txt\nbad\n*** End Patch",
		"blank line in add":          "*** Begin Patch\n*** Add File: a.txt\n+hi\n\n*** End Patch",
		"bad delete body":            "*** Begin Patch\n*** Delete File: a.txt\nbad\n*** End Patch",
		"empty update":               "*** Begin Patch\n*** Update File: a.txt\n*** End Patch",
		"context only update":        "*** Begin Patch\n*** Update File: a.txt\n@@\n keep\n*** End Patch",
		"empty update chunk":         "*** Begin Patch\n*** Update File: a.txt\n@@\n*** End Patch",
		"eof after empty chunk":      "*** Begin Patch\n*** Update File: a.txt\n@@\n*** End of File\n*** End Patch",
		"consecutive hunk headers":   "*** Begin Patch\n*** Update File: a.txt\n@@\n@@\n-a\n+b\n*** End Patch",
		"malformed hunk header":      "*** Begin Patch\n*** Update File: a.txt\n@@foo\n-a\n+b\n*** End Patch",
		"duplicate move":             "*** Begin Patch\n*** Update File: a.txt\n*** Move to: b.txt\n*** Move to: c.txt\n@@\n-a\n+b\n*** End Patch",
		"unmarked line in update":    "*** Begin Patch\n*** Update File: a.txt\n@@\n-a\nbad\n*** End Patch",
		"non-header after eof":       "*** Begin Patch\n*** Update File: a.txt\n@@\n-a\n+b\n*** End of File\n+c\n*** End Patch",
		"leading space in add path":  "*** Begin Patch\n*** Add File:  a.txt\n+hi\n*** End Patch",
		"empty add path":             "*** Begin Patch\n*** Add File: \n+hi\n*** End Patch",
		"empty move path":            "*** Begin Patch\n*** Update File: a.txt\n*** Move to: \n@@\n-a\n+b\n*** End Patch",
		"absolute path":              "*** Begin Patch\n*** Add File: /tmp/a.txt\n+hi\n*** End Patch",
		"parent traversal":           "*** Begin Patch\n*** Add File: ../a.txt\n+hi\n*** End Patch",
		"backslash path":             "*** Begin Patch\n*** Add File: a\\b.txt\n+hi\n*** End Patch",
		"drive colon path":           "*** Begin Patch\n*** Add File: C:a.txt\n+hi\n*** End Patch",
		"nul byte":                   "*** Begin Patch\n*** Add File: a.txt\n+a\x00b\n*** End Patch",
		"invalid utf8":               "*** Begin Patch\n*** Add File: a.txt\n+\xff\n*** End Patch",
		"text before begin":          "bad\n" + valid,
		"trailing blank before move": "*** Begin Patch\n*** Update File: a.txt\n\n*** Move to: b.txt\n@@\n-a\n+b\n*** End Patch",
	}
	for name, input := range invalid {
		if err := Validate(input); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: got %v, want ErrInvalid", name, err)
		}
	}

	var manyFiles strings.Builder
	manyFiles.WriteString("*** Begin Patch\n")
	for i := range maxFiles + 1 {
		fmt.Fprintf(&manyFiles, "*** Add File: f%d\n+x\n", i)
	}
	manyFiles.WriteString("*** End Patch")
	if err := Validate(manyFiles.String()); !errors.Is(err, fileops.ErrFileLimit) {
		t.Fatalf("too many files: %v", err)
	}

	var manyHunks strings.Builder
	manyHunks.WriteString("*** Begin Patch\n*** Update File: f\n")
	for range maxHunks + 1 {
		manyHunks.WriteString("@@\n-a\n+b\n")
	}
	manyHunks.WriteString("*** End Patch")
	if err := Validate(manyHunks.String()); !errors.Is(err, fileops.ErrFileLimit) {
		t.Fatalf("too many hunks: %v", err)
	}

	tooDeep := "*** Begin Patch\n*** Add File: " + strings.Repeat("d/", 33) + "f\n+x\n*** End Patch"
	if err := Validate(tooDeep); !errors.Is(err, fileops.ErrFileLimit) {
		t.Fatalf("too deep path: %v", err)
	}

	tooManyLines := "*** Begin Patch\n*** Add File: f\n" + strings.Repeat("+\n", maxLines+1) + "*** End Patch"
	if err := Validate(tooManyLines); !errors.Is(err, fileops.ErrFileLimit) {
		t.Fatalf("too many lines: %v", err)
	}

	tooLarge := "*** Begin Patch\n*** Add File: f\n+" + strings.Repeat("x", MaxInputBytes) + "\n*** End Patch"
	if err := Validate(tooLarge); !errors.Is(err, fileops.ErrFileLimit) {
		t.Fatalf("too large input: %v", err)
	}
}

func TestSeekSequenceTiersAndPrecedence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		lines   []string
		pattern []string
		start   int
		atEnd   bool
		wantIdx int
		wantOK  bool
	}{
		{"exact", []string{"foo", "bar", "baz"}, []string{"bar", "baz"}, 0, false, 1, true},
		{"trailing whitespace", []string{"foo   ", "bar\t\t"}, []string{"foo", "bar"}, 0, false, 0, true},
		{"surrounding whitespace", []string{"    foo   ", "   bar\t"}, []string{"foo", "bar"}, 0, false, 0, true},
		{"unicode dashes", []string{"a \u2010\u2011\u2012\u2013\u2014\u2015\u2212 b"}, []string{"a ------- b"}, 0, false, 0, true},
		{"unicode single quotes", []string{"\u2018a\u2019 \u201ab\u201b"}, []string{"'a' 'b'"}, 0, false, 0, true},
		{"unicode double quotes", []string{"\u201ca\u201d \u201eb\u201f"}, []string{"\"a\" \"b\""}, 0, false, 0, true},
		{"unicode spaces", []string{"a\u00a0b\u2002c\u2009d\u202fe\u205ff\u3000g"}, []string{"a b c d e f g"}, 0, false, 0, true},
		{"longer pattern", []string{"one"}, []string{"one", "two"}, 0, false, 0, false},
		{"start skips earlier", []string{"a", "t", "x", "t", "x"}, []string{"t", "x"}, 2, false, 3, true},
		{"eof tail only", []string{"t", "x", "other", "t", "x"}, []string{"t", "x"}, 0, true, 3, true},
		{"eof misses interior", []string{"t", "x", "other", "t", "x"}, []string{"other", "t"}, 0, true, 0, false},
		{"eof past start", []string{"a", "b"}, []string{"b"}, 2, true, 0, false},
		{"repeated prefix", []string{"a", "b", "a", "b", "a", "c"}, []string{"a", "b", "a", "c"}, 0, false, 2, true},
		{"stronger tier later wins", []string{" \tline\t", "line ", "line"}, []string{"line"}, 0, false, 2, true},
		{"trailing beats surrounding", []string{" line", "line "}, []string{"line"}, 0, false, 1, true},
		{"surrounding beats punctuation", []string{"'a'-\"b\"", " \t\u2018a\u2019\u2014\u201cb\u201d "}, []string{"\u2018a\u2019\u2014\u201cb\u201d"}, 0, false, 1, true},
		{"empty pattern", []string{"a", "b"}, nil, 1, true, 1, true},
	}
	for _, tc := range cases {
		idx, ok := seekSequence(tc.lines, tc.pattern, tc.start, tc.atEnd)
		if idx != tc.wantIdx || ok != tc.wantOK {
			t.Errorf("%s: got (%d, %v), want (%d, %v)", tc.name, idx, ok, tc.wantIdx, tc.wantOK)
		}
	}

	// Cross-check tier precedence against a brute-force reference across random inputs.
	rng := rand.New(rand.NewPCG(42, 7))
	tierExample := func(line string, tier int) string {
		switch tier {
		case 0:
			return line
		case 1:
			return line + " \t"
		case 2:
			return " \t" + line + " "
		default:
			r := strings.NewReplacer("-", "\u2014", "'", "\u2019", "\"", "\u201c", " ", "\u00a0")
			return r.Replace(line)
		}
	}
	lineTier := func(a, b string) int {
		for tier, norm := range matchNormalizers {
			if norm(a) == norm(b) {
				return tier
			}
		}
		return len(matchNormalizers)
	}
	brute := func(lines, pat []string, start int, atEnd bool) (int, bool) {
		if len(pat) == 0 {
			return start, start >= 0 && start <= len(lines)
		}
		last := len(lines) - len(pat)
		if last < 0 {
			return 0, false
		}
		begin := start
		if atEnd && last > begin {
			begin = last
		}
		bestTier, bestIdx := len(matchNormalizers), -1
		for i := begin; i <= last; i++ {
			worst := 0
			for j := range pat {
				worst = max(worst, lineTier(lines[i+j], pat[j]))
			}
			if worst < bestTier {
				bestTier, bestIdx = worst, i
			}
		}
		return bestIdx, bestIdx >= 0
	}
	for range 200 {
		pat := make([]string, 1+rng.IntN(4))
		for i := range pat {
			pat[i] = fmt.Sprintf("'%d'-\"x %d\"", rng.IntN(2), rng.IntN(2))
		}
		lines := make([]string, 0, 24)
		for range 2 + rng.IntN(5) {
			tier := rng.IntN(4)
			for _, p := range pat {
				lines = append(lines, tierExample(p, tier))
			}
			for range rng.IntN(2) {
				lines = append(lines, "other")
			}
		}
		start := rng.IntN(len(lines) + 1)
		atEnd := rng.IntN(2) == 1
		gotIdx, gotOK := seekSequence(lines, pat, start, atEnd)
		wantIdx, wantOK := brute(lines, pat, start, atEnd)
		if gotOK != wantOK || (gotOK && gotIdx != wantIdx) {
			t.Fatalf("mismatch for lines=%q pat=%q start=%d atEnd=%v: got (%d,%v) want (%d,%v)",
				lines, pat, start, atEnd, gotIdx, gotOK, wantIdx, wantOK)
		}
	}
}

func TestApplyCompatSequentialFuzzyAndLineEndings(t *testing.T) {
	t.Parallel()
	initial := map[string]memEntry{
		"implicit.txt": {text: "import foo\nkeep\n", mode: 0o600},
		"dup.txt":      {text: "fn run() {\n  return 1\n}\nfn run() {\n  return 2\n}\n", mode: 0o644},
		"blank.txt":    {text: "alpha\n\nbeta\n", mode: 0o644},
		"fuzzy.py":     {text: "import asyncio  # local \u2013 avoids top\u2011level\u00a0dep   \nold = 1\n", mode: 0o644},
		"mixed.txt":    {text: "first\r\nsecond\nthird\r\n", mode: 0o644},
		"nonl.txt":     {text: "one\ntwo", mode: 0o644},
		"append.txt":   {text: "line1\nline2\nline3\n", mode: 0o644},
		"eof.txt":      {text: "a\nb\n", mode: 0o644},
		"sentinel.txt": {text: "keep\nold\n", mode: 0o644},
		"ctxonly.txt":  {text: "anchor\nitem\n", mode: 0o644},
		"moveonly.txt": {text: "anchor\nstay\n", mode: 0o750},
		"cr.txt":       {text: "first\rsecond\r", mode: 0o644},
		"mixednl.txt":  {text: "a\r\nb\nc", mode: 0o644},
	}
	const input = "*** Begin Patch\n" +
		"*** Update File: implicit.txt\n" +
		" import foo\n" +
		"+import bar\n" +
		"*** Update File: dup.txt\n" +
		"@@ fn run() {\n" +
		"-  return 1\n" +
		"+  return 10\n" +
		"@@ fn run() {\n" +
		"-  return 2\n" +
		"+  return 20\n" +
		"*** Update File: blank.txt\n" +
		"@@\n" +
		" alpha\n" +
		"\n" +
		"-beta\n" +
		"+BETA\n" +
		"*** Update File: fuzzy.py\n" +
		"@@\n" +
		" import asyncio  # local - avoids top-level dep\n" +
		"-old = 1\n" +
		"+old = 2\n" +
		"*** Update File: mixed.txt\n" +
		"@@\n" +
		" first\n" +
		"-second\n" +
		"+SECOND\n" +
		" third\n" +
		"*** Update File: nonl.txt\n" +
		"@@\n" +
		" two\n" +
		"+three\n" +
		"*** End of File\n" +
		"*** Update File: append.txt\n" +
		"@@\n" +
		"+after-1\n" +
		"+after-2\n" +
		"@@\n" +
		" line1\n" +
		"-line2\n" +
		"-line3\n" +
		"+replaced\n" +
		"*** Update File: eof.txt\n" +
		"@@\n" +
		"+tail\n" +
		"*** End of File\n" +
		"\n" +
		"*** Update File: sentinel.txt\n" +
		"@@\n" +
		" keep\n" +
		"-old\n" +
		"+new\n" +
		"\n" +
		"*** Update File: ctxonly.txt\n" +
		"@@\n" +
		" anchor\n" +
		"@@\n" +
		"-item\n" +
		"+ITEM\n" +
		"*** Update File: moveonly.txt\n" +
		"*** Move to: movedctx.txt\n" +
		"@@ anchor\n" +
		" stay\n" +
		"*** Update File: cr.txt\n" +
		"@@\n" +
		"-first\n" +
		"+FIRST\n" +
		" second\n" +
		"*** Update File: mixednl.txt\n" +
		"@@\n" +
		" c\n" +
		"+d\n" +
		"*** End of File\n" +
		"*** End Patch"

	wantFiles := map[string]memEntry{
		"implicit.txt": {text: "import foo\nimport bar\nkeep\n", mode: 0o600},
		"dup.txt":      {text: "fn run() {\n  return 10\n}\nfn run() {\n  return 20\n}\n", mode: 0o644},
		"blank.txt":    {text: "alpha\n\nBETA\n", mode: 0o644},
		"fuzzy.py":     {text: "import asyncio  # local \u2013 avoids top\u2011level\u00a0dep   \nold = 2\n", mode: 0o644},
		"mixed.txt":    {text: "first\r\nSECOND\r\nthird\r\n", mode: 0o644},
		"nonl.txt":     {text: "one\ntwo\nthree", mode: 0o644},
		"append.txt":   {text: "line1\nreplaced\nafter-1\nafter-2\n", mode: 0o644},
		"eof.txt":      {text: "a\nb\ntail\n", mode: 0o644},
		"sentinel.txt": {text: "keep\nnew\n", mode: 0o644},
		"ctxonly.txt":  {text: "anchor\nITEM\n", mode: 0o644},
		"movedctx.txt": {text: "anchor\nstay\n", mode: 0o750},
		"cr.txt":       {text: "FIRST\rsecond\r", mode: 0o644},
		"mixednl.txt":  {text: "a\r\nb\nc\r\nd", mode: 0o644},
	}

	generic := memFiles{files: maps.Clone(initial)}
	genericRes, err := Apply(t.Context(), generic, input)
	if err != nil || !genericRes.Matches(input) || !maps.Equal(generic.files, wantFiles) {
		t.Fatalf("generic apply failed: res=%+v err=%v files=%+v", genericRes, err, generic.files)
	}

	native := &nativeDispatch{}
	native.files = maps.Clone(initial)
	nativeRes, err := Apply(t.Context(), native, input)
	if err != nil || native.calls != 1 || native.last != input || !nativeRes.Matches(input) ||
		!slices.Equal(nativeRes.Changes, genericRes.Changes) || !maps.Equal(native.files, wantFiles) {
		t.Fatalf("native apply mismatch: calls=%d res=%+v err=%v files=%+v", native.calls, nativeRes, err, native.files)
	}
}

func TestApplyCompatEmptyFileAndOrderingConflicts(t *testing.T) {
	t.Parallel()
	// Adding lines into an empty file produces LF-terminated content.
	empty := memFiles{files: map[string]memEntry{"empty.txt": {text: "", mode: 0o644}}}
	const fill = "*** Begin Patch\n*** Update File: empty.txt\n@@\n+hello\n*** End Patch"
	if _, err := Apply(t.Context(), empty, fill); err != nil || empty.files["empty.txt"].text != "hello\n" {
		t.Fatalf("empty file update: %+v %v", empty.files, err)
	}

	// Out-of-order chunks fail with conflict because the cursor only advances forward.
	ordered := memFiles{files: map[string]memEntry{"doc.txt": {text: "x\ny\nx\nz\n", mode: 0o644}}}
	const reversed = "*** Begin Patch\n*** Update File: doc.txt\n@@\n x\n-z\n+Z\n@@\n x\n-y\n+Y\n*** End Patch"
	res, err := Apply(t.Context(), ordered, reversed)
	if !errors.Is(err, ErrConflict) || res == nil || res.Changes[0].Status != Conflict || ordered.files["doc.txt"].text != "x\ny\nx\nz\n" {
		t.Fatalf("out-of-order chunks should conflict: %+v %v %+v", res, err, ordered.files)
	}

	// A lone blank line chunk must not match a file without any blank line.
	noBlank := memFiles{files: map[string]memEntry{"solid.txt": {text: "a\nb\n", mode: 0o644}}}
	const blankOnly = "*** Begin Patch\n*** Update File: solid.txt\n@@\n\n@@\n-a\n+A\n*** End Patch"
	res, err = Apply(t.Context(), noBlank, blankOnly)
	if !errors.Is(err, ErrConflict) || res == nil || res.Changes[0].Status != Conflict || noBlank.files["solid.txt"].text != "a\nb\n" {
		t.Fatalf("missing blank line should conflict: %+v %v %+v", res, err, noBlank.files)
	}

	// Rewriting a file past the per-file byte limit fails before mutating anything.
	big := memFiles{files: map[string]memEntry{"big.txt": {text: strings.Repeat("a", maxBytes-2) + "\n", mode: 0o644}}}
	const expand = "*** Begin Patch\n*** Update File: big.txt\n@@\n+1234\n*** End of File\n*** End Patch"
	res, err = Apply(t.Context(), big, expand)
	if !errors.Is(err, fileops.ErrFileLimit) || res == nil || res.Changes[0].Status != Rejected {
		t.Fatalf("expanded file should hit limit: %+v %v", res, err)
	}
}
