package transport

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	maxBundleEntries           = 16
	maxBundleManifestBytes     = 16 << 10
	maxBundleBinaryBytes       = 512 << 20
	maxBundleUncompressedBytes = 600 << 20
	maxBundleTrailingBytes     = 1 << 20
)

var (
	releaseBundleAssetRE    = regexp.MustCompile(`^memoh-([1-9][0-9]{0,19})-((darwin|linux|windows)-(amd64|arm64))\.tar\.gz$`)
	positiveReleaseRE       = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	sha256HexRE             = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	errConflictingChecksums = errors.New("conflicting checksums manifest")
	errInvalidBundle        = errors.New("invalid signed client bundle archive")
	errNonRegularLocal      = errors.New("expected local regular file without symlinks")
)

type releaseBundleAsset struct {
	Name        string
	ReleaseText string
	Platform    string
	OS          string
	Arch        string
	Release     uint64
}

type checksumIndex struct {
	digests map[string]string
	names   []string
}

type bundleLayout struct {
	dirs         map[string]struct{}
	launcherPath string
	corePath     string
	manifestPath string
}

type bundleScanState struct {
	seenEntries       map[string]struct{}
	seenFiles         map[string]struct{}
	entryCount        int
	uncompressedBytes int64
	coreSize          int64
	coreHasher        hash.Hash
	manifestBytes     []byte
}

type signedEnvelope struct {
	Payload   []byte `json:"payload"`
	Signature []byte `json:"signature"`
}

type signedPayload struct {
	Release uint64 `json:"release"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}

type zeroOnlyWriter struct {
	seen int64
}

func (idx checksumIndex) format() []byte {
	var buf bytes.Buffer
	for _, name := range idx.names {
		fmt.Fprintf(&buf, "%s  %s\n", idx.digests[name], name)
	}
	return buf.Bytes()
}

func (idx checksumIndex) empty() bool {
	return len(idx.names) == 0
}

func (w *zeroOnlyWriter) Write(p []byte) (int, error) {
	w.seen += int64(len(p))
	if w.seen > maxBundleTrailingBytes {
		return 0, errInvalidBundle
	}
	for _, b := range p {
		if b != 0 {
			return 0, errInvalidBundle
		}
	}
	return len(p), nil
}

func parsePositiveRelease(raw string) (uint64, bool) {
	if !positiveReleaseRE.MatchString(raw) {
		return 0, false
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != raw {
		return 0, false
	}
	return n, true
}

func parseReleaseBundleAsset(name string) (releaseBundleAsset, bool) {
	m := releaseBundleAssetRE.FindStringSubmatch(name)
	if m == nil {
		return releaseBundleAsset{}, false
	}
	rel, ok := parsePositiveRelease(m[1])
	if !ok {
		return releaseBundleAsset{}, false
	}
	return releaseBundleAsset{
		Name:        name,
		ReleaseText: m[1],
		Platform:    m[2],
		OS:          m[3],
		Arch:        m[4],
		Release:     rel,
	}, true
}

func parseChecksumsManifest(data []byte) (checksumIndex, error) {
	digests := make(map[string]string)
	var names []string
	for rawLine := range strings.SplitSeq(string(data), "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return checksumIndex{}, errConflictingChecksums
		}
		name := strings.TrimPrefix(fields[1], "*")
		if _, ok := parseReleaseBundleAsset(name); !ok {
			continue
		}
		if !sha256HexRE.MatchString(fields[0]) {
			return checksumIndex{}, errConflictingChecksums
		}
		digest := strings.ToLower(fields[0])
		if prev, exists := digests[name]; exists {
			if prev != digest {
				return checksumIndex{}, errConflictingChecksums
			}
			continue
		}
		digests[name] = digest
		names = append(names, name)
	}
	slices.Sort(names)
	return checksumIndex{digests: digests, names: names}, nil
}

func newBundleLayout(asset releaseBundleAsset) bundleLayout {
	ext := ""
	if asset.OS == "windows" {
		ext = ".exe"
	}
	versionDir := "versions/" + asset.ReleaseText
	return bundleLayout{
		dirs: map[string]struct{}{
			"bin":      {},
			"versions": {},
			versionDir: {},
		},
		launcherPath: "bin/memoh" + ext,
		corePath:     versionDir + "/memoh-core" + ext,
		manifestPath: versionDir + "/manifest.json",
	}
}

func validateSignedBundleFile(f *os.File, asset releaseBundleAsset, expectedSHA256 string) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := validateSignedBundleArchive(f, asset, expectedSHA256); err != nil {
		return err
	}
	_, err := f.Seek(0, io.SeekStart)
	return err
}

func validateSignedBundleArchive(src io.Reader, asset releaseBundleAsset, expectedSHA256 string) error {
	outerHash := sha256.New()
	limited := &io.LimitedReader{R: src, N: maxUpstreamAssetBytes + 1}
	tee := io.TeeReader(limited, outerHash)
	gz, err := gzip.NewReader(tee)
	if err != nil {
		return errInvalidBundle
	}
	defer func() { _ = gz.Close() }()

	layout := newBundleLayout(asset)
	state := &bundleScanState{
		seenEntries: make(map[string]struct{}, maxBundleEntries),
		seenFiles:   make(map[string]struct{}, 3),
		coreHasher:  sha256.New(),
	}
	if scanErr := scanBundleTar(tar.NewReader(gz), layout, state); scanErr != nil {
		return scanErr
	}
	if _, drainErr := io.Copy(&zeroOnlyWriter{}, io.LimitReader(gz, maxBundleTrailingBytes+1)); drainErr != nil {
		return errInvalidBundle
	}
	if closeErr := gz.Close(); closeErr != nil {
		return errInvalidBundle
	}
	if _, drainErr := io.Copy(io.Discard, limited); drainErr != nil {
		return drainErr
	}
	if limited.N == 0 {
		return errors.New("bundle archive exceeds maximum size")
	}
	return verifyBundleResults(outerHash, state, asset, expectedSHA256)
}

func scanBundleTar(tr *tar.Reader, layout bundleLayout, state *bundleScanState) error {
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return errInvalidBundle
		}
		state.entryCount++
		if state.entryCount > maxBundleEntries {
			return errInvalidBundle
		}
		if entryErr := consumeBundleEntry(tr, hdr, layout, state); entryErr != nil {
			return entryErr
		}
	}
}

func consumeBundleEntry(tr *tar.Reader, hdr *tar.Header, layout bundleLayout, state *bundleScanState) error {
	name, isDir, ok := normalizeTarEntryName(hdr.Name, hdr.Typeflag)
	if !ok {
		return errInvalidBundle
	}
	if _, dup := state.seenEntries[name]; dup {
		return errInvalidBundle
	}
	state.seenEntries[name] = struct{}{}
	if isDir {
		_, allowed := layout.dirs[name]
		if !allowed || hdr.Size != 0 {
			return errInvalidBundle
		}
		return nil
	}
	return consumeBundleFile(tr, hdr.Size, name, layout, state)
}

func normalizeTarEntryName(raw string, typeflag byte) (string, bool, bool) {
	if raw == "" || strings.ContainsAny(raw, "\\\x00") || strings.HasPrefix(raw, "/") {
		return "", false, false
	}
	switch typeflag {
	case tar.TypeDir:
		trimmed := strings.TrimSuffix(raw, "/")
		return trimmed, true, fs.ValidPath(trimmed)
	case tar.TypeReg:
		if strings.HasSuffix(raw, "/") || !fs.ValidPath(raw) {
			return "", false, false
		}
		return raw, false, true
	default:
		return "", false, false
	}
}

func consumeBundleFile(tr *tar.Reader, size int64, name string, layout bundleLayout, state *bundleScanState) error {
	if size <= 0 {
		return errInvalidBundle
	}
	switch name {
	case layout.launcherPath:
		if err := readBundleEntry(tr, size, maxBundleBinaryBytes, state, io.Discard); err != nil {
			return err
		}
	case layout.corePath:
		if err := readBundleEntry(tr, size, maxBundleBinaryBytes, state, state.coreHasher); err != nil {
			return err
		}
		state.coreSize = size
	case layout.manifestPath:
		var buf bytes.Buffer
		if err := readBundleEntry(tr, size, maxBundleManifestBytes, state, &buf); err != nil {
			return err
		}
		state.manifestBytes = buf.Bytes()
	default:
		return errInvalidBundle
	}
	state.seenFiles[name] = struct{}{}
	return nil
}

func readBundleEntry(tr *tar.Reader, size, maxEntry int64, state *bundleScanState, dst io.Writer) error {
	remaining := maxBundleUncompressedBytes - state.uncompressedBytes
	if size > maxEntry || size > remaining {
		return errInvalidBundle
	}
	n, err := io.Copy(dst, io.LimitReader(tr, maxEntry+1))
	if err != nil || n != size || n > remaining {
		return errInvalidBundle
	}
	state.uncompressedBytes += n
	return nil
}

func verifyBundleResults(outerHash hash.Hash, state *bundleScanState, asset releaseBundleAsset, expectedSHA256 string) error {
	if len(state.seenFiles) != 3 {
		return errInvalidBundle
	}
	actualOuter := hex.EncodeToString(outerHash.Sum(nil))
	if expectedSHA256 != "" && actualOuter != strings.ToLower(expectedSHA256) {
		return errors.New("bundle archive checksum mismatch")
	}
	coreSHA256 := hex.EncodeToString(state.coreHasher.Sum(nil))
	return verifyBundleManifest(state.manifestBytes, asset, state.coreSize, coreSHA256)
}

func verifyBundleManifest(data []byte, asset releaseBundleAsset, coreSize int64, coreSHA256 string) error {
	if len(data) == 0 || len(data) > maxBundleManifestBytes || coreSize <= 0 {
		return errInvalidBundle
	}
	strict := json.RejectUnknownMembers(true)
	var env signedEnvelope
	if err := json.Unmarshal(data, &env, strict); err != nil {
		return errInvalidBundle
	}
	if len(env.Payload) == 0 || len(env.Signature) != ed25519.SignatureSize {
		return errInvalidBundle
	}
	var p signedPayload
	if err := json.Unmarshal(env.Payload, &p, strict); err != nil {
		return errInvalidBundle
	}
	if p.Release != asset.Release || p.OS != asset.OS || p.Arch != asset.Arch || p.Size != coreSize || p.SHA256 != coreSHA256 {
		return errInvalidBundle
	}
	return nil
}

func openLocalRegularNoSymlinks(dir string, parts ...string) (*os.File, os.FileInfo, error) {
	if dir == "" || len(parts) == 0 {
		return nil, nil, errNonRegularLocal
	}
	for _, part := range parts {
		if !isSafeLocalSegment(part) {
			return nil, nil, errNonRegularLocal
		}
	}
	cur, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if cur != nil {
			_ = cur.Close()
		}
	}()
	for _, part := range parts[:len(parts)-1] {
		next, stepErr := openSubdirNoSymlink(cur, part)
		if stepErr != nil {
			return nil, nil, stepErr
		}
		_ = cur.Close()
		cur = next
	}
	return openLeafRegularNoSymlink(cur, parts[len(parts)-1])
}

func isSafeLocalSegment(part string) bool {
	return part != "" && part != "." && part != ".." && !strings.ContainsAny(part, "/\\")
}

func openSubdirNoSymlink(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeType != os.ModeDir {
		return nil, errNonRegularLocal
	}
	next, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, statErr := next.Stat(".")
	if statErr != nil || !os.SameFile(info, actual) {
		_ = next.Close()
		return nil, errNonRegularLocal
	}
	return next, nil
}

func openLeafRegularNoSymlink(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errNonRegularLocal
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	actual, statErr := f.Stat()
	if statErr != nil || !actual.Mode().IsRegular() || !os.SameFile(info, actual) {
		_ = f.Close()
		return nil, nil, errNonRegularLocal
	}
	return f, actual, nil
}

func openLocalBundleFile(dir string, asset releaseBundleAsset) (*os.File, os.FileInfo, string, error) {
	f, info, err := openLocalRegularNoSymlinks(dir, asset.Platform, asset.Name)
	if err == nil {
		return f, info, asset.Platform + "/" + asset.Name, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, "", err
	}
	f, info, err = openLocalRegularNoSymlinks(dir, asset.Name)
	if err != nil {
		return nil, nil, "", err
	}
	return f, info, asset.Name, nil
}

func readLocalNoSymlinks(dir string, maxBytes int64, parts ...string) ([]byte, error) {
	f, info, err := openLocalRegularNoSymlinks(dir, parts...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if info.Size() > maxBytes {
		return nil, errors.New("local asset exceeds maximum size")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New("local asset exceeds maximum size")
	}
	return data, nil
}

func isAllowedReleaseBaseURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "?#'\"\\") || strings.IndexFunc(raw, isDisallowedReleaseRune) != -1 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || !hasCleanReleaseBaseParts(u) {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && isLoopbackReleaseHost(u.Hostname())
}

func hasCleanReleaseBaseParts(u *url.URL) bool {
	return u != nil && u.Opaque == "" && u.Host != "" && u.Hostname() != "" &&
		u.User == nil && !u.ForceQuery && u.RawQuery == "" && u.Fragment == ""
}

func isDisallowedReleaseRune(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r)
}

func isLoopbackReleaseHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Zone() == "" && addr.Unmap().IsLoopback()
}

func buildUpstreamURL(baseURL string, segments ...string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if !isAllowedReleaseBaseURL(base) {
		return "", errors.New("invalid release base URL")
	}
	if len(segments) == 0 {
		return base, nil
	}
	escaped := make([]string, 0, len(segments))
	for _, seg := range segments {
		if !isSafeLocalSegment(seg) {
			return "", errors.New("invalid upstream path segment")
		}
		escaped = append(escaped, url.PathEscape(seg))
	}
	return base + "/" + strings.Join(escaped, "/"), nil
}
