package patch

import (
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
)

var matchNormalizers = [...]func(string) string{
	func(s string) string { return s },
	trimRightSpace,
	strings.TrimSpace,
	normalizePunctuation,
}

type sourceLine struct {
	text   string
	ending string
}

type sourceFile struct {
	lines     []sourceLine
	preferred string
	final     bool
}

type replacement struct {
	start int
	oldN  int
	next  []string
}

func normalizePunctuation(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\u2010', '\u2011', '\u2012', '\u2013', '\u2014', '\u2015', '\u2212':
			r = '-'
		case '\u2018', '\u2019', '\u201a', '\u201b':
			r = '\''
		case '\u201c', '\u201d', '\u201e', '\u201f':
			r = '"'
		case '\u00a0', '\u2002', '\u2003', '\u2004', '\u2005', '\u2006',
			'\u2007', '\u2008', '\u2009', '\u200a', '\u202f', '\u205f', '\u3000':
			r = ' '
		}
		b.WriteRune(r)
	}
	return b.String()
}

// seekSequence searches for pattern in lines at or after start, preferring the
// strictest matching tier across the whole search range before falling back.
// When atEnd is true, only the final window is eligible (and must be >= start).
func seekSequence(lines, pattern []string, start int, atEnd bool) (int, bool) {
	if len(pattern) == 0 {
		if start < 0 || start > len(lines) {
			return 0, false
		}
		return start, true
	}
	if start < 0 || len(pattern) > len(lines) {
		return 0, false
	}
	last := len(lines) - len(pattern)
	searchStart := start
	if atEnd && last > searchStart {
		searchStart = last
	}
	if searchStart > last {
		return 0, false
	}
	end := last + len(pattern)
	for _, normalize := range matchNormalizers {
		if idx, ok := findWithNormalizer(lines, pattern, searchStart, end, normalize); ok {
			return idx, true
		}
	}
	return 0, false
}

// findWithNormalizer uses KMP so large files with repeated lines stay linear.
func findWithNormalizer(lines, pattern []string, start, end int, normalize func(string) string) (int, bool) {
	target := make([]string, len(pattern))
	for i, line := range pattern {
		target[i] = normalize(line)
	}
	prefix := make([]int, len(target))
	for i, j := 1, 0; i < len(target); i++ {
		for j > 0 && target[i] != target[j] {
			j = prefix[j-1]
		}
		if target[i] == target[j] {
			j++
			prefix[i] = j
		}
	}
	for i, matched := start, 0; i < end; i++ {
		cur := normalize(lines[i])
		for matched > 0 && cur != target[matched] {
			matched = prefix[matched-1]
		}
		if cur == target[matched] {
			matched++
			if matched == len(target) {
				return i - len(target) + 1, true
			}
		}
	}
	return 0, false
}

func parseSource(src string) sourceFile {
	var lines []sourceLine
	preferred := ""
	start := 0
	for i := 0; i < len(src); {
		var ending string
		switch src[i] {
		case '\r':
			if i+1 < len(src) && src[i+1] == '\n' {
				ending = "\r\n"
			} else {
				ending = "\r"
			}
		case '\n':
			ending = "\n"
		default:
			i++
			continue
		}
		if preferred == "" {
			preferred = ending
		}
		lines = append(lines, sourceLine{text: src[start:i], ending: ending})
		i += len(ending)
		start = i
	}
	if start < len(src) {
		lines = append(lines, sourceLine{text: src[start:]})
	}
	if preferred == "" {
		preferred = "\n"
	}
	final := len(lines) == 0 || lines[len(lines)-1].ending != ""
	return sourceFile{lines: lines, preferred: preferred, final: final}
}

func (h hunk) match(lines []string, cursor int) (int, []string, []string, error) {
	pattern, nextSlice := h.old, h.next
	startIdx, ok := seekSequence(lines, pattern, cursor, h.atEnd)
	if !ok && len(pattern) > 1 && pattern[len(pattern)-1] == "" {
		// A trailing empty line in a chunk can represent the final newline
		// sentinel rather than a blank line in the source.
		pattern = pattern[:len(pattern)-1]
		if len(nextSlice) > 0 && nextSlice[len(nextSlice)-1] == "" {
			nextSlice = nextSlice[:len(nextSlice)-1]
		}
		startIdx, ok = seekSequence(lines, pattern, cursor, h.atEnd)
	}
	if !ok {
		return 0, nil, nil, ErrConflict
	}
	return startIdx, pattern, nextSlice, nil
}

func (h hunk) replacements(startIdx int, pattern, nextSlice []string) []replacement {
	// Leave context lines untouched so their exact spelling, whitespace,
	// punctuation and line endings survive fuzzy matching.
	var reps []replacement
	oldStart, newStart := 0, 0
	for _, ctx := range h.context {
		if ctx.oldIdx >= len(pattern) || ctx.newIdx >= len(nextSlice) {
			break
		}
		if oldStart != ctx.oldIdx || newStart != ctx.newIdx {
			reps = append(reps, replacement{
				start: startIdx + oldStart,
				oldN:  ctx.oldIdx - oldStart,
				next:  nextSlice[newStart:ctx.newIdx],
			})
		}
		oldStart = ctx.oldIdx + 1
		newStart = ctx.newIdx + 1
	}
	if oldStart != len(pattern) || newStart != len(nextSlice) {
		reps = append(reps, replacement{
			start: startIdx + oldStart,
			oldN:  len(pattern) - oldStart,
			next:  nextSlice[newStart:],
		})
	}
	return reps
}

func computeReplacements(lines []string, hunks []hunk) ([]replacement, error) {
	var reps []replacement
	cursor := 0
	for _, h := range hunks {
		if h.anchor != "" {
			idx, ok := seekSequence(lines, []string{h.anchor}, cursor, false)
			if !ok {
				return nil, ErrConflict
			}
			cursor = idx + 1
		}
		if len(h.old) == 0 {
			reps = append(reps, replacement{start: len(lines), next: h.next})
			continue
		}
		startIdx, pattern, nextSlice, err := h.match(lines, cursor)
		if err != nil {
			return nil, err
		}
		reps = append(reps, h.replacements(startIdx, pattern, nextSlice)...)
		cursor = startIdx + len(pattern)
	}
	slices.SortStableFunc(reps, func(a, b replacement) int {
		switch {
		case a.start < b.start:
			return -1
		case a.start > b.start:
			return 1
		default:
			return 0
		}
	})
	return reps, nil
}

func (sf sourceFile) applyReplacements(reps []replacement) ([]byte, error) {
	var out []sourceLine
	srcIdx := 0
	for _, rep := range reps {
		out = append(out, sf.lines[srcIdx:rep.start]...)
		for _, line := range rep.next {
			out = append(out, sourceLine{text: line, ending: sf.preferred})
		}
		srcIdx = rep.start + rep.oldN
	}
	out = append(out, sf.lines[srcIdx:]...)

	var b strings.Builder
	for i, line := range out {
		ending := line.ending
		switch {
		case i < len(out)-1:
			if ending == "" {
				ending = sf.preferred
			}
		case sf.final:
			if ending == "" {
				ending = sf.preferred
			}
		default:
			ending = ""
		}
		if b.Len()+len(line.text)+len(ending) > maxBytes {
			return nil, fileops.ErrFileLimit
		}
		b.WriteString(line.text)
		b.WriteString(ending)
	}
	return []byte(b.String()), nil
}

func rewrite(data []byte, hunks []hunk) ([]byte, error) {
	sf := parseSource(string(data))
	lines := make([]string, len(sf.lines))
	for i, line := range sf.lines {
		lines[i] = line.text
	}
	reps, err := computeReplacements(lines, hunks)
	if err != nil {
		return nil, err
	}
	return sf.applyReplacements(reps)
}
