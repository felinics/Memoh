package process

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
)

const browseDirectoryLimit int32 = 256

var _ spi.DirectoryBrowser = (*Service)(nil)

// BrowseDirectory resolves and lists child directories on an online workspace with file access.
func (s *Service) BrowseDirectory(ctx context.Context, id public.WorkspaceID, rawPath string) (spi.DirectoryListing, error) {
	target, err := validateBrowseTarget(rawPath)
	if err != nil {
		return spi.DirectoryListing{}, err
	}
	ws, err := s.callerWorkspace(ctx, id)
	if err != nil {
		return spi.DirectoryListing{}, err
	}
	env, err := ws.observe(ctx)
	if err != nil {
		return spi.DirectoryListing{}, err
	}
	if env.Availability != public.Online {
		return spi.DirectoryListing{}, public.ErrWorkspaceOffline
	}
	if !env.Files {
		return spi.DirectoryListing{}, public.ErrUnsupported
	}
	files := ws.Files()
	resolved := target
	if ops, ok := files.(public.FileOperations); ok {
		listing, nextResolved, handled, opsErr := browseWithFileOps(ctx, ops, target)
		if opsErr != nil {
			return spi.DirectoryListing{}, opsErr
		}
		if handled {
			return listing, nil
		}
		resolved = nextResolved
	}
	rawEntries, err := files.ReadDir(ctx, resolved)
	if err != nil {
		return spi.DirectoryListing{}, err
	}
	truncated := len(rawEntries) > int(browseDirectoryLimit)
	if truncated {
		rawEntries = rawEntries[:browseDirectoryLimit]
	}
	return buildDirectoryListing(resolved, rawEntries, truncated), nil
}

func validateBrowseTarget(rawPath string) (string, error) {
	target := strings.TrimSpace(rawPath)
	if target == "" {
		target = "."
	}
	if len(target) > maxDirectoryBytes || !validText(target) {
		return "", fs.ErrInvalid
	}
	return target, nil
}

func browseWithFileOps(ctx context.Context, ops public.FileOperations, target string) (spi.DirectoryListing, string, bool, error) {
	resolved := target
	canonical, canonErr := ops.Canonicalize(ctx, target)
	if canonErr == nil && strings.TrimSpace(canonical) != "" {
		resolved = canonical
	} else if isFatalCanonicalizeErr(canonErr) {
		return spi.DirectoryListing{}, "", false, canonErr
	}
	page, listErr := ops.ReadDirPage(ctx, resolved, "", browseDirectoryLimit)
	if listErr == nil {
		return buildDirectoryListing(resolved, page.Entries, page.NextCursor != ""), resolved, true, nil
	}
	if !errors.Is(listErr, public.ErrUnsupported) {
		return spi.DirectoryListing{}, "", false, listErr
	}
	return spi.DirectoryListing{}, resolved, false, nil
}

func isFatalCanonicalizeErr(err error) bool {
	if err == nil || errors.Is(err, public.ErrUnsupported) {
		return false
	}
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrInvalid)
}

func buildDirectoryListing(resolved string, entries []public.FileInfo, truncated bool) spi.DirectoryListing {
	out := make([]spi.DirectoryEntry, 0, len(entries))
	for _, info := range entries {
		if info.Name == "" || !info.Mode.IsDir() {
			continue
		}
		out = append(out, spi.DirectoryEntry{
			Name:  info.Name,
			Path:  joinRemotePath(resolved, info.Name),
			IsDir: true,
		})
	}
	slices.SortFunc(out, func(a, b spi.DirectoryEntry) int {
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return spi.DirectoryListing{
		ResolvedPath: resolved,
		ParentPath:   parentRemotePath(resolved),
		Entries:      out,
		Truncated:    truncated,
	}
}

func remoteSeparator(p string) byte {
	if strings.ContainsRune(p, '\\') && !strings.ContainsRune(p, '/') {
		return '\\'
	}
	return '/'
}

func joinRemotePath(base, name string) string {
	if base == "" || base == "." {
		return name
	}
	sep := remoteSeparator(base)
	if base[len(base)-1] == '/' || base[len(base)-1] == '\\' {
		return base + name
	}
	return base + string(sep) + name
}

func isWindowsDriveRoot(p string) bool {
	if len(p) != 2 && len(p) != 3 {
		return false
	}
	c := p[0]
	isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
	if !isLetter || p[1] != ':' {
		return false
	}
	return len(p) == 2 || p[2] == '\\' || p[2] == '/'
}

func parentRemotePath(p string) string {
	if p == "" || p == "." || p == "/" || p == "\\" || isWindowsDriveRoot(p) {
		return ""
	}
	sep := remoteSeparator(p)
	trimmed := strings.TrimRight(p, `/\`)
	if trimmed == "" || isWindowsDriveRoot(trimmed) {
		return ""
	}
	idx := strings.LastIndexAny(trimmed, `/\`)
	if idx < 0 {
		return "."
	}
	if idx == 0 {
		return string(sep)
	}
	parent := trimmed[:idx]
	if isWindowsDriveRoot(parent) {
		return parent + string(sep)
	}
	return parent
}
