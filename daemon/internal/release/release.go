// Package release selects signed client binaries in a private installation.
package release

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"runtime"
	"strconv"
)

const (
	versions     = "versions"
	manifestFile = "manifest.json"
	maxManifest  = 16 << 10
	maxBinary    = 512 << 20
)

// Set by the release build. Development builds have no default trust anchor.
var (
	Build       = "dev"
	ManifestURL string
	PublicKey   string
)

type Required struct { //nolint:errname // The shared upgrade signal is named release.Required by the client contract.
	Minimum uint64
}

type Installed struct {
	Path   string
	Number uint64
}

type manifest struct {
	Release uint64 `json:"release"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}

func (*Required) Error() string { return "client upgrade required" }

func Number() uint64 {
	n, err := strconv.ParseUint(Build, 10, 64)
	if err != nil || strconv.FormatUint(n, 10) != Build {
		return 0
	}
	return n
}

func binaryName() string {
	if runtime.GOOS == "windows" {
		return "memoh-core.exe"
	}
	return "memoh-core"
}

// CoreName returns the platform-specific core executable name.
func CoreName() string { return binaryName() }

// LauncherName returns the platform-specific launcher executable name.
func LauncherName() string {
	if runtime.GOOS == "windows" {
		return "memoh.exe"
	}
	return "memoh"
}

func trustKey() (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.Strict().DecodeString(PublicKey)
	if err != nil || len(key) != ed25519.PublicKeySize || base64.StdEncoding.EncodeToString(key) != PublicKey {
		return nil, errors.New("client release key is not configured correctly")
	}
	return key, nil
}

func verifyManifest(data []byte, key ed25519.PublicKey) (manifest, error) {
	var envelope struct {
		Payload   []byte `json:"payload"`
		Signature []byte `json:"signature"`
	}
	strict := json.RejectUnknownMembers(true)
	if len(data) > maxManifest || json.Unmarshal(data, &envelope, strict) != nil ||
		!ed25519.Verify(key, envelope.Payload, envelope.Signature) {
		return manifest{}, errors.New("invalid client release signature")
	}
	var m manifest
	if json.Unmarshal(envelope.Payload, &m, strict) != nil || m.Release == 0 || m.Release < Number() ||
		m.OS != runtime.GOOS || m.Arch != runtime.GOARCH || m.Size <= 0 || m.Size > maxBinary {
		return manifest{}, errors.New("incompatible client release")
	}
	digest, err := hex.DecodeString(m.SHA256)
	if err != nil || len(digest) != sha256.Size || hex.EncodeToString(digest) != m.SHA256 {
		return manifest{}, errors.New("invalid client release digest")
	}
	return m, nil
}

func (m manifest) verify(src io.Reader, dst io.Writer) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(h, dst), io.LimitReader(src, m.Size+1))
	if err != nil || n != m.Size || hex.EncodeToString(h.Sum(nil)) != m.SHA256 {
		return errors.New("client binary does not match signed release")
	}
	return nil
}
