package clientdist

import (
	json "encoding/json/v2"
	"errors"
	"strconv"
	"unicode/utf8"
)

const (
	canonicalPlatformCount = 6
	maxManifestBytes       = 1 << 20
)

var (
	errInvalidBaseURL  = errors.New("clientdist: invalid distribution base URL")
	errInvalidChannel  = errors.New("clientdist: invalid release channel")
	errInvalidVersion  = errors.New("clientdist: invalid client version")
	errInvalidPath     = errors.New("clientdist: invalid release object path")
	errInvalidManifest = errors.New("clientdist: invalid release manifest")
	errFetchFailed     = errors.New("clientdist: failed to fetch release metadata")
	errChannelMismatch = errors.New("clientdist: manifest channel does not match requested channel")
)

// Artifact describes one immutable release binary or installer script.
type Artifact struct {
	File   string `json:"file"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Installers holds the POSIX and PowerShell bootstrap script descriptors.
type Installers struct {
	POSIX      Artifact `json:"posix"`
	PowerShell Artifact `json:"powershell"`
}

// Manifest describes one complete client release across all canonical platforms.
type Manifest struct {
	Schema        int                 `json:"schema"`
	Product       string              `json:"product"`
	Channel       string              `json:"channel"`
	Version       string              `json:"version"`
	ClientRelease string              `json:"client_release"`
	Commit        string              `json:"commit"`
	Artifacts     map[string]Artifact `json:"artifacts"`
	Installers    Installers          `json:"installers"`
}

// InstallTarget carries the resolved parameters used to render bootstrap commands.
type InstallTarget struct {
	BaseURL          string
	Version          string
	POSIXScriptSHA   string
	WindowsScriptSHA string
}

// ResolvedRelease pairs a normalized base URL with its validated latest.json manifest.
type ResolvedRelease struct {
	BaseURL  string
	Manifest Manifest
}

// InstallTarget extracts the bootstrap script verification target from a resolved release.
func (r ResolvedRelease) InstallTarget() InstallTarget {
	return InstallTarget{
		BaseURL:          r.BaseURL,
		Version:          r.Manifest.Version,
		POSIXScriptSHA:   r.Manifest.Installers.POSIX.SHA256,
		WindowsScriptSHA: r.Manifest.Installers.PowerShell.SHA256,
	}
}

// ParseManifest strictly decodes and validates raw manifest JSON, rejecting
// unknown or duplicate object fields and incomplete platform sets.
func ParseManifest(raw []byte) (Manifest, error) {
	if len(raw) == 0 || len(raw) > maxManifestBytes || !utf8.Valid(raw) {
		return Manifest{}, errInvalidManifest
	}
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest, json.RejectUnknownMembers(true)); err != nil {
		return Manifest{}, errInvalidManifest
	}
	if err := validateManifest(manifest); err != nil {
		return Manifest{}, err
	}
	return manifest, nil
}

func validateManifest(m Manifest) error {
	if m.Schema != SchemaVersion || m.Product != ProductName {
		return errInvalidManifest
	}
	channel, release, err := ValidateVersion(m.Version)
	if err != nil || m.Channel != channel || m.ClientRelease != strconv.FormatUint(release, 10) {
		return errInvalidManifest
	}
	if !isLowerHex(m.Commit, commitHexLength) || len(m.Artifacts) != canonicalPlatformCount {
		return errInvalidManifest
	}
	for platform, art := range m.Artifacts {
		wantFile, ok := binaryArtifactFile(m.Version, platform)
		if !ok || !validArtifact(art, wantFile) {
			return errInvalidManifest
		}
	}
	wantPOSIX, _ := installerArtifactFile(m.Version, installPOSIXName)
	wantPS, _ := installerArtifactFile(m.Version, installPSName)
	if !validArtifact(m.Installers.POSIX, wantPOSIX) || !validArtifact(m.Installers.PowerShell, wantPS) {
		return errInvalidManifest
	}
	return nil
}

func validArtifact(art Artifact, wantFile string) bool {
	return art.File == wantFile && art.Size > 0 && ValidateSHA256Hex(art.SHA256)
}
