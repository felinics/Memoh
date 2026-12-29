package clientops

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	maxInstructionBytes  = 32 << 10
	maxSkillHeaderBytes  = 8 << 10
	maxTotalContextBytes = 128 << 10
)

var userContextRoots = []string{"~/.agents", "~/.memoh", "~/.codex"}

type contextScanner struct {
	files  *filesystem.Files
	result sessionpub.WorkspaceContext
	skills map[string]sessionpub.Skill
}

func scanContext(ctx context.Context, files *filesystem.Files) (*sessionpub.WorkspaceContext, error) {
	info, err := files.StatTarget(ctx, ".")
	if err != nil {
		return nil, err
	}
	if !info.Mode.IsDir() {
		return nil, fs.ErrInvalid
	}
	cwd, err := files.Canonicalize(ctx, ".")
	if err != nil {
		return nil, err
	}
	if cwd == "" {
		return nil, fs.ErrInvalid
	}
	s := contextScanner{files: files, skills: make(map[string]sessionpub.Skill)}
	s.result.Cwd = cwd
	if err = s.discover(ctx); errors.Is(err, filesystem.ErrScanBudget) {
		s.result.Incomplete = true
	} else if err != nil {
		return nil, err
	}
	after, err := files.Canonicalize(ctx, ".")
	if err != nil {
		return nil, err
	}
	if after != cwd {
		return nil, public.ErrRevisionConflict
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	s.packSkills()
	return &s.result, nil
}

func (s *contextScanner) discover(ctx context.Context) error {
	userRoots, err := s.userRoots(ctx)
	if err != nil {
		return err
	}
	root, err := s.gitRoot(ctx)
	if err != nil {
		return err
	}
	if err = s.instructions(ctx, userRoots, root); err != nil {
		return err
	}
	for _, userRoot := range userRoots {
		if err = s.skillRoot(ctx, userRoot+"/skills"); err != nil {
			return err
		}
	}
	for up := root; up >= 0; up-- {
		base := strings.Repeat("../", up)
		if err = s.skillRoot(ctx, base+"skills"); err != nil {
			return err
		}
		dir, err := s.files.Stat(ctx, base+".agents")
		if err != nil {
			if err = s.optional(err); err != nil {
				return err
			}
			continue
		}
		if dir.Mode.IsDir() {
			if err = s.skillRoot(ctx, base+".agents/skills"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *contextScanner) userRoots(ctx context.Context) ([]string, error) {
	var roots []string
	for _, root := range userContextRoots {
		info, err := s.files.Stat(ctx, root)
		if err != nil {
			if errors.Is(err, fs.ErrPermission) {
				continue
			}
			if err = s.optional(err); err != nil {
				return nil, err
			}
			continue
		}
		if info.Mode.IsDir() {
			roots = append(roots, root)
		}
	}
	return roots, nil
}

// Count possible parent hops, but let the target interpret them. Its file
// root may be narrower than the path it reports for the working directory.
func (s *contextScanner) gitRoot(ctx context.Context) (int, error) {
	depth := strings.Count(s.result.Cwd, "/") + strings.Count(s.result.Cwd, `\`)
	for up := 0; up <= depth; up++ {
		info, err := s.files.Stat(ctx, strings.Repeat("../", up)+".git")
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case errors.Is(err, fs.ErrPermission):
			return 0, nil
		case err != nil:
			return 0, s.optional(err)
		case info.Mode.IsDir() || info.Mode.IsRegular():
			return up, nil
		}
	}
	return 0, nil
}

// Missing documents are normal. Never turn an authorization or transport
// failure into a successful, partial observation.
func (s *contextScanner) optional(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, public.ErrUnsupported):
		return nil
	case errors.Is(err, public.ErrFileLimit), errors.Is(err, public.ErrRevisionConflict):
		s.result.Incomplete = true
		return nil
	default:
		return err
	}
}

func (s *contextScanner) instructions(ctx context.Context, userRoots []string, root int) error {
	remaining := maxInstructionBytes
	prefixes := make([]string, 0, len(userRoots)+root+1)
	for _, userRoot := range userRoots {
		prefixes = append(prefixes, userRoot+"/")
	}
	for up := root; up >= 0; up-- {
		prefixes = append(prefixes, strings.Repeat("../", up))
	}
	for _, prefix := range prefixes {
		for _, name := range []string{"AGENTS.md", "AGENTS.override.md"} {
			source := prefix + name
			text, err := s.instruction(ctx, source)
			if errors.Is(err, public.ErrFileLimit) {
				s.result.Incomplete = true
				return nil
			}
			if err = s.optional(err); err != nil {
				return err
			}
			text, truncated := instructionPrefix(text, remaining)
			if !utf8.Valid(text) {
				s.result.Incomplete = true
			} else if strings.TrimSpace(string(text)) != "" {
				s.result.Instructions = append(s.result.Instructions, sessionpub.ProjectInstruction{Path: source, Text: string(text)})
				remaining -= len(text)
			}
			if truncated {
				s.result.Incomplete = true
				return nil
			}
		}
	}
	return nil
}

func instructionPrefix(text []byte, remaining int) ([]byte, bool) {
	if len(text) <= remaining {
		return text, false
	}
	for remaining > 0 && !utf8.RuneStart(text[remaining]) {
		remaining--
	}
	return text[:remaining], true
}

func (s *contextScanner) instruction(ctx context.Context, source string) ([]byte, error) {
	info, err := s.files.Stat(ctx, source)
	if err != nil || !info.Mode.IsRegular() {
		return nil, err
	}
	// One extra byte distinguishes an exact fit from truncation.
	r, err := s.files.ReadRange(ctx, source, 0, maxInstructionBytes+1)
	if err != nil {
		return nil, err
	}
	return r.Data, nil
}

func (s *contextScanner) skillRoot(ctx context.Context, dir string) error {
	info, err := s.files.Stat(ctx, dir)
	if err != nil {
		return s.optional(err)
	}
	if !info.Mode.IsDir() {
		return nil
	}
	return s.walk(ctx, dir, 0)
}

func (s *contextScanner) walk(ctx context.Context, dir string, depth int) error {
	entries, err := s.files.ReadDir(ctx, dir)
	if err != nil {
		return s.optional(err)
	}
	// A directory listing is in name order. Visit the directory's own
	// document first so descendants consistently win name collisions.
	for _, entry := range entries {
		if entry.Name != "SKILL.md" || !entry.Mode.IsRegular() {
			continue
		}
		source := dir + "/SKILL.md"
		r, readErr := s.files.ReadRange(ctx, source, 0, maxSkillHeaderBytes)
		if readErr != nil {
			if err = s.optional(readErr); err != nil {
				return err
			}
			break
		}
		if skill, ok := skillHeader(source, r.Data); ok {
			s.skills[skill.Name] = skill
		}
		break
	}
	for _, entry := range entries {
		if !entry.Mode.IsDir() || strings.HasPrefix(entry.Name, ".") || strings.ContainsAny(entry.Name, `/:\`) {
			continue
		}
		if depth == 6 {
			s.result.Incomplete = true
			continue
		}
		if err = s.walk(ctx, dir+"/"+entry.Name, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func frontmatter(data []byte) string {
	first, rest, ok := strings.Cut(string(data), "\n")
	if !ok || strings.TrimSpace(first) != "---" {
		return ""
	}
	end := 0
	for line := range strings.SplitAfterSeq(rest, "\n") {
		if strings.TrimSpace(line) != "---" {
			end += len(line)
			continue
		}
		if !strings.HasSuffix(line, "\n") && len(data) == maxSkillHeaderBytes {
			return ""
		}
		return rest[:end]
	}
	return ""
}

func skillHeader(source string, data []byte) (sessionpub.Skill, bool) {
	var skill sessionpub.Skill
	raw := frontmatter(data)
	var fields struct{ Name, Description yaml.Node }
	if yaml.Unmarshal([]byte(raw), &fields) != nil || fields.Description.Kind != yaml.ScalarNode {
		return skill, false
	}
	skill.Path = source
	skill.Name = strings.Join(strings.Fields(fields.Name.Value), " ")
	if skill.Name == "" {
		skill.Name = strings.Join(strings.Fields(path.Base(path.Dir(source))), " ")
	}
	skill.Description = strings.Join(strings.Fields(fields.Description.Value), " ")
	return skill, (fields.Name.IsZero() || fields.Name.Kind == yaml.ScalarNode && fields.Name.ShortTag() == "!!str") && fields.Description.ShortTag() == "!!str" &&
		skill.Name != "" && skill.Description != "" && utf8.RuneCountInString(skill.Name) <= 64 && utf8.RuneCountInString(skill.Description) <= 1024
}

func (s *contextScanner) packSkills() {
	remaining := maxTotalContextBytes - len(s.result.Cwd)
	for _, doc := range s.result.Instructions {
		remaining -= len(doc.Path) + len(doc.Text)
	}
	for _, name := range slices.Sorted(maps.Keys(s.skills)) {
		item := s.skills[name]
		remaining -= len(item.Name) + len(item.Description) + len(item.Path)
		if remaining < 0 {
			s.result.Incomplete = true
			break
		}
		s.result.Skills = append(s.result.Skills, item)
	}
}
