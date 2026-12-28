// Command dist builds the Workspace client without contacting a release service.
// Keep the build directory private between steps. Only payload.json goes to the
// external signer. The launcher itself needs a trusted distribution channel.
package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
)

const (
	releasePkg = "github.com/felinics/memoh/v2/daemon/internal/release"
	manifest   = "manifest.json"
	request    = "payload.json"
	metadata   = "build.json"
	usage      = `usage: mise run workspace:dist -- prepare RELEASE GOOS GOARCH MANIFEST_HTTPS_URL ED25519_PUBLIC_KEY_BASE64 NEW_DIR
       Sign the exact bytes of NEW_DIR/payload.json externally with Ed25519.
       mise run workspace:dist -- seal DIR RAW_SIGNATURE_FILE`
)

// Local build metadata is not part of the signed update protocol.
type build struct {
	Release        uint64
	OS, Arch       string
	PublicKey      ed25519.PublicKey
	LauncherSHA256 string
}

type payload struct {
	Release uint64 `json:"release"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Size    int    `json:"size"`
	SHA256  string `json:"sha256"`
}

type entry struct {
	name string
	mode int64
	data []byte
}

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	switch {
	case len(args) == 7 && args[0] == "prepare":
		return prepare(ctx, [6]string(args[1:]))
	case len(args) == 3 && args[0] == "seal":
		return seal(args[1], args[2])
	default:
		return errors.New(usage)
	}
}

func validURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.Path != "" && u.Path != "/" && u.RawPath == "" && path.Clean(u.Path) == u.Path &&
		!strings.ContainsAny(raw, "?#'\"\\") && strings.IndexFunc(raw, unicode.IsSpace) == -1
}

func (b build) validate() error {
	if b.Release == 0 || len(b.PublicKey) != ed25519.PublicKeySize {
		return errors.New("expected a positive release and a 32-byte Ed25519 public key")
	}
	if (b.OS != "linux" && b.OS != "darwin" && b.OS != "windows") || (b.Arch != "amd64" && b.Arch != "arm64") {
		return errors.New("expected linux, darwin or windows on amd64 or arm64")
	}
	return nil
}

func (b build) names() (string, string) {
	ext := ""
	if b.OS == "windows" {
		ext = ".exe"
	}
	return "bin/memoh-client" + ext, fmt.Sprintf("versions/%d/memoh-client-core%s", b.Release, ext)
}

func (b build) compile(ctx context.Context, root *os.Root, source, name, flags string) error {
	if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
		return err
	}
	ld := fmt.Sprintf("-s -w -X %s.Build=%d%s", releasePkg, b.Release, flags)
	cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false", //nolint:gosec // G204: fixed Go targets, validated linker values, no shell.
		"-ldflags", ld, "-o", filepath.Join(root.Name(), name), source)
	cmd.Env = append(os.Environ(), "GOOS="+b.OS, "GOARCH="+b.Arch)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (b build) signingBytes(core []byte) ([]byte, error) {
	if len(core) == 0 || len(core) > 512<<20 {
		return nil, errors.New("invalid core size")
	}
	return json.Marshal(payload{b.Release, b.OS, b.Arch, len(core), fmt.Sprintf("%x", sha256.Sum256(core))})
}

// Pin the caller's chosen parent, without cleaning a traversal or a trailing
// separator into a different target. The signature may be outside the build.
func openParent(target string) (*os.Root, string, error) {
	dir, name := filepath.Split(target)
	if name == "." || !filepath.IsLocal(name) {
		return nil, "", errors.New("expected an explicit file or directory name")
	}
	for part := range strings.SplitSeq(filepath.ToSlash(dir), "/") {
		if part == ".." {
			return nil, "", errors.New("parent traversal is not allowed")
		}
	}
	if dir == "" {
		dir = "."
	}
	parent, err := os.OpenRoot(dir)
	return parent, name, err
}

func openBuildDir(dir string, create bool) (*os.Root, error) {
	parent, name, err := openParent(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	if create {
		if err = parent.Mkdir(name, 0o700); err != nil {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("expected a build directory, not a file or symlink")
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		_ = root.Close()
		return nil, errors.New("build directory changed while opening it")
	}
	return root, nil
}

func prepare(ctx context.Context, args [6]string) error {
	number, goos, arch := args[0], args[1], args[2]
	source, publicKey, dir := args[3], args[4], args[5]
	n, err := strconv.ParseUint(number, 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != number || !validURL(source) {
		return errors.New("expected a decimal release and an HTTPS manifest URL without credentials, query or fragment")
	}
	key, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil || base64.StdEncoding.EncodeToString(key) != publicKey {
		return errors.New("expected a standard padded base64 public key")
	}
	b := build{Release: n, OS: goos, Arch: arch, PublicKey: key}
	if err = b.validate(); err != nil {
		return err
	}
	root, err := openBuildDir(dir, true)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	launcher, core := b.names()
	flags := fmt.Sprintf(" -X %s.ManifestURL=%s -X %s.PublicKey=%s", releasePkg, source, releasePkg, publicKey)
	if err := b.compile(ctx, root, "./daemon/launcher", launcher, flags); err != nil {
		return err
	}
	if err := b.compile(ctx, root, "./daemon/memohd", core, ""); err != nil {
		return err
	}
	return b.writeRequest(root)
}

func (b build) writeRequest(root *os.Root) error {
	launcher, core := b.names()
	bin, err := root.ReadFile(launcher)
	if err != nil {
		return err
	}
	b.LauncherSHA256 = fmt.Sprintf("%x", sha256.Sum256(bin))
	data, err := root.ReadFile(core)
	if err != nil {
		return err
	}
	raw, err := b.signingBytes(data)
	if err != nil {
		return err
	}
	info, err := json.Marshal(b)
	if err != nil {
		return err
	}
	if err := root.WriteFile(metadata, info, 0o600); err != nil {
		return err
	}
	return root.WriteFile(request, raw, 0o600)
}

func readSignature(file string) ([]byte, error) {
	parent, name, err := openParent(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	info, err := parent.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != ed25519.SignatureSize {
		return nil, errors.New("expected a regular file containing a raw 64-byte Ed25519 signature")
	}
	f, err := parent.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return nil, errors.New("signature file changed while opening it")
	}
	return io.ReadAll(io.LimitReader(f, ed25519.SignatureSize+1))
}

func seal(dir, signatureFile string) error {
	root, err := openBuildDir(dir, false)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	info, err := root.ReadFile(metadata)
	if err != nil {
		return err
	}
	var b build
	if err = json.Unmarshal(info, &b); err != nil {
		return err
	}
	if err = b.validate(); err != nil {
		return err
	}
	raw, err := root.ReadFile(request)
	if err != nil {
		return err
	}
	sig, err := readSignature(signatureFile)
	if err != nil {
		return err
	}
	if !ed25519.Verify(b.PublicKey, raw, sig) {
		return errors.New("invalid Ed25519 signature for payload.json")
	}
	envelope, err := json.Marshal(struct {
		Payload   []byte `json:"payload"`
		Signature []byte `json:"signature"`
	}{raw, sig})
	if err != nil {
		return err
	}
	return b.bundle(root, raw, envelope)
}

func (b build) bundle(root *os.Root, raw, envelope []byte) error {
	launcher, core := b.names()
	bin, err := root.ReadFile(launcher)
	if err != nil {
		return err
	}
	data, err := root.ReadFile(core)
	if err != nil {
		return err
	}
	want, err := b.signingBytes(data)
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, want) || fmt.Sprintf("%x", sha256.Sum256(bin)) != b.LauncherSHA256 {
		return errors.New("build changed after preparing the signing request")
	}
	version := path.Dir(core) + "/"
	archive, err := pack([]entry{
		{"bin/", 0o700, nil},
		{launcher, 0o700, bin},
		{"versions/", 0o700, nil},
		{version, 0o700, nil},
		{core, 0o700, data},
		{version + manifest, 0o600, envelope},
	})
	if err != nil {
		return err
	}
	name := fmt.Sprintf("memoh-client-%d-%s-%s.tar.gz", b.Release, b.OS, b.Arch)
	if err := writeNew(root, name, archive); err != nil {
		return err
	}
	return writeNew(root, manifest, envelope)
}

func writeNew(root *os.Root, name string, data []byte) error {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// Fixed order and headers keep host ownership, paths and timestamps out of the archive.
func pack(entries []entry) ([]byte, error) {
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := tar.Header{Name: e.name, Mode: e.mode, Size: int64(len(e.data)), Typeflag: tar.TypeReg}
		if strings.HasSuffix(e.name, "/") {
			h.Typeflag = tar.TypeDir
		}
		if err := tw.WriteHeader(&h); err != nil {
			return nil, err
		}
		if _, err := tw.Write(e.data); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
