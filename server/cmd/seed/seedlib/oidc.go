package seedlib

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	// DefaultDevPassword is the plaintext local development password shared by Dex static accounts.
	DefaultDevPassword = "password"
	// DefaultDevPasswordBcrypt is the bcrypt hash of DefaultDevPassword used in Dex staticPasswords.
	DefaultDevPasswordBcrypt = "$2a$10$2b2cU8CPhOTaGrs1HRQuAueS7JTT5ZHsHSzYiFPm1leZck7Mc8T4W" //nolint:gosec // Static local-dev Dex password hash for test fixtures only.
	// DefaultOIDCClientSecret is the local development OIDC client secret used by Mock OIDC clients.
	DefaultOIDCClientSecret = "dev-only-oidc-client-secret" //nolint:gosec // Static local-dev Mock OIDC client secret for test fixtures only.
	// DefaultCustomerOIDCClientID is the Dex static client ID for customer OIDC login.
	DefaultCustomerOIDCClientID = "memoh-customer-dev"
	// DefaultCustomerOIDCClientName is the human-readable Dex client name for customer OIDC login.
	DefaultCustomerOIDCClientName = "Memoh Dev Customer OIDC"
	// DefaultOIDCIssuerTemplate is the placeholder-parameterized Dex issuer template rendered by compose.
	DefaultOIDCIssuerTemplate = "http://127.0.0.1:__MOCK_OIDC_PORT__/default"
	// DefaultOIDCWebHTTP is the in-container listen address used by Dex.
	DefaultOIDCWebHTTP = "0.0.0.0:8080"

	// JITCustomerEmail is the unseeded Dex-only customer email reserved for testing fresh OIDC JIT signup.
	JITCustomerEmail = "jit-customer@dev.memoh.ai"
	// JITCustomerUsername is the Dex username for JITCustomerEmail.
	JITCustomerUsername = "jit-customer"
	// JITCustomerDisplayName is the display name for JITCustomerEmail.
	JITCustomerDisplayName = "JIT Customer"
	// JITCustomerOIDCUserID is the stable Dex staticPasswords userID for JITCustomerEmail.
	JITCustomerOIDCUserID = "01900000-0000-7000-8000-0000000000fe"

	dexLocalConnectorID = "local"
	dexFileDirPerm      = 0o750
	dexFilePerm         = 0o644
)

// DexStaticUser defines one local password database entry rendered into a Dex configuration.
type DexStaticUser struct {
	// Email is the account email returned in the OIDC email claim.
	Email string `yaml:"email"`
	// Hash is the bcrypt password hash accepted by Dex's local password connector.
	Hash string `yaml:"hash"`
	// Username is the Dex login username.
	Username string `yaml:"username"`
	// UserID is the opaque local connector user ID encoded into the ID token sub claim.
	UserID string `yaml:"userID"`
	// Name is the display name returned in the OIDC name claim.
	Name string `yaml:"name"`
	// EmailVerified controls the OIDC email_verified claim.
	EmailVerified bool `yaml:"emailVerified"`
	// Groups holds optional OIDC group memberships returned in the groups claim.
	Groups []string `yaml:"groups,omitempty"`
}

// DexStaticClient defines one OAuth2/OIDC static client rendered into a Dex configuration.
type DexStaticClient struct {
	// ID is the OAuth2 client_id.
	ID string `yaml:"id"`
	// Name is the required human-readable client name.
	Name string `yaml:"name"`
	// Secret is the OAuth2 client_secret.
	Secret string `yaml:"secret"`
	// RedirectURIs lists the allowed OAuth2 callback URLs.
	RedirectURIs []string `yaml:"redirectURIs"`
}

// DexConfigSpec configures deterministic rendering of a local development Dex YAML file.
type DexConfigSpec struct {
	// HeaderComment is written verbatim at the top of the rendered YAML when non-empty.
	HeaderComment string
	// Issuer overrides the Dex issuer URL (defaults to DefaultOIDCIssuerTemplate).
	Issuer string
	// WebHTTP overrides the Dex HTTP listen address (defaults to DefaultOIDCWebHTTP).
	WebHTTP string
	// StaticUsers holds the ordered list of Dex local password accounts.
	StaticUsers []DexStaticUser
	// StaticClients holds the ordered list of Dex static OAuth2 clients.
	StaticClients []DexStaticClient
}

type dexYAMLDocument struct {
	Issuer           string            `yaml:"issuer"`
	Storage          dexYAMLStorage    `yaml:"storage"`
	Web              dexYAMLWeb        `yaml:"web"`
	OAuth2           dexYAMLOAuth2     `yaml:"oauth2"`
	EnablePasswordDB bool              `yaml:"enablePasswordDB"`
	StaticPasswords  []DexStaticUser   `yaml:"staticPasswords"`
	StaticClients    []DexStaticClient `yaml:"staticClients"`
}

type dexYAMLStorage struct {
	Type string `yaml:"type"`
}

type dexYAMLWeb struct {
	HTTP string `yaml:"http"`
}

type dexYAMLOAuth2 struct {
	SkipApprovalScreen bool `yaml:"skipApprovalScreen"`
}

// DexLocalSubject computes the exact OIDC "sub" claim emitted by Dex's built-in "local"
// password connector for userID. Dex encodes IDTokenSubject{UserId: userID, ConnId: "local"}
// in protobuf wire format and encodes the bytes with base64.RawURLEncoding.
func DexLocalSubject(userID string) string {
	var wire []byte
	wire = protowire.AppendTag(wire, 1, protowire.BytesType)
	wire = protowire.AppendString(wire, userID)
	wire = protowire.AppendTag(wire, 2, protowire.BytesType)
	wire = protowire.AppendString(wire, dexLocalConnectorID)
	return base64.RawURLEncoding.EncodeToString(wire)
}

// DefaultCustomerDexClient returns the standard local development customer OIDC Dex client.
func DefaultCustomerDexClient() DexStaticClient {
	return DexStaticClient{
		ID:     DefaultCustomerOIDCClientID,
		Name:   DefaultCustomerOIDCClientName,
		Secret: DefaultOIDCClientSecret,
		RedirectURIs: []string{
			"http://localhost:__PUBLIC_PORT__/auth/v1/oauth/oidc/callback",
			"http://127.0.0.1:__PUBLIC_PORT__/auth/v1/oauth/oidc/callback",
		},
	}
}

// SuspendedCustomerDexUser returns the Dex staticPasswords entry for the anchor suspended customer
// account under seed, keeping Postgres and Dex identities aligned for suspended-login denial testing.
func SuspendedCustomerDexUser(seed string) DexStaticUser {
	gen := NewGenerator(seed)
	uid := SuspendedUserID
	if !gen.IsDefaultSeed() {
		uid = gen.UUID("customer-suspended", "1")
	}
	username, _, _ := strings.Cut(SuspendedEmail, "@")
	return DexStaticUser{
		Email:         SuspendedEmail,
		Hash:          DefaultDevPasswordBcrypt,
		Username:      username,
		UserID:        uid.String(),
		Name:          SuspendedName,
		EmailVerified: true,
	}
}

// BuildCustomerDexUsers converts seeded named customer actors into Dex staticPasswords entries
// and optionally appends the anchor suspended customer and unseeded JIT customer test accounts.
func BuildCustomerDexUsers(actors []SeededCustomer, includeJIT bool, extraUsers ...DexStaticUser) []DexStaticUser {
	extra := len(extraUsers)
	if includeJIT {
		extra++
	}
	users := make([]DexStaticUser, 0, len(actors)+extra)
	for _, actor := range actors {
		username, _, _ := strings.Cut(actor.Email, "@")
		users = append(users, DexStaticUser{
			Email:         actor.Email,
			Hash:          DefaultDevPasswordBcrypt,
			Username:      username,
			UserID:        actor.OIDCUserID,
			Name:          actor.DisplayName,
			EmailVerified: true,
		})
	}
	users = append(users, extraUsers...)
	if includeJIT {
		users = append(users, DexStaticUser{
			Email:         JITCustomerEmail,
			Hash:          DefaultDevPasswordBcrypt,
			Username:      JITCustomerUsername,
			UserID:        JITCustomerOIDCUserID,
			Name:          JITCustomerDisplayName,
			EmailVerified: true,
		})
	}
	return users
}

// RenderDexConfig renders a deterministic, validated Dex YAML configuration from spec.
func RenderDexConfig(spec DexConfigSpec) ([]byte, error) {
	if err := validateDexConfigSpec(spec); err != nil {
		return nil, err
	}
	issuer := strings.TrimSpace(spec.Issuer)
	if issuer == "" {
		issuer = DefaultOIDCIssuerTemplate
	}
	webHTTP := strings.TrimSpace(spec.WebHTTP)
	if webHTTP == "" {
		webHTTP = DefaultOIDCWebHTTP
	}

	doc := dexYAMLDocument{
		Issuer:           issuer,
		Storage:          dexYAMLStorage{Type: "memory"},
		Web:              dexYAMLWeb{HTTP: webHTTP},
		OAuth2:           dexYAMLOAuth2{SkipApprovalScreen: true},
		EnablePasswordDB: true,
		StaticPasswords:  slices.Clone(spec.StaticUsers),
		StaticClients:    slices.Clone(spec.StaticClients),
	}

	var buf bytes.Buffer
	header := strings.TrimRight(spec.HeaderComment, "\n")
	if header == "" {
		header = defaultDexHeaderComment()
	}
	buf.WriteString(header)
	buf.WriteString("\n\n")

	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, fmt.Errorf("encode dex yaml: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("close dex yaml encoder: %w", err)
	}
	return buf.Bytes(), nil
}

// WriteFileAtomicIfChanged atomically writes content to path only when the target file does not
// already hold identical bytes. It returns changed=true when the file was created or updated.
func WriteFileAtomicIfChanged(path string, content []byte) (bool, error) {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" || cleaned == "." {
		return false, errors.New("seed: output file path is required")
	}
	dir := filepath.Dir(cleaned)
	base := filepath.Base(cleaned)
	if err := os.MkdirAll(dir, dexFileDirPerm); err != nil {
		return false, fmt.Errorf("create output directory %q: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, fmt.Errorf("open output directory %q: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	if existing, readErr := root.ReadFile(base); readErr == nil && bytes.Equal(existing, content) {
		return false, nil
	} else if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return false, fmt.Errorf("read existing output %q: %w", cleaned, readErr)
	}

	tmpName := fmt.Sprintf(".%s.tmp.%d", base, os.Getpid())
	if writeErr := root.WriteFile(tmpName, content, dexFilePerm); writeErr != nil {
		return false, fmt.Errorf("write temp output %q: %w", filepath.Join(dir, tmpName), writeErr)
	}
	if renameErr := root.Rename(tmpName, base); renameErr != nil {
		_ = root.Remove(tmpName)
		return false, fmt.Errorf("rename temp output to %q: %w", cleaned, renameErr)
	}
	return true, nil
}

func validateDexConfigSpec(spec DexConfigSpec) error {
	if len(spec.StaticClients) == 0 {
		return errors.New("seed: dex config requires at least one static client")
	}
	seenEmails := make(map[string]struct{}, len(spec.StaticUsers))
	seenUserIDs := make(map[string]struct{}, len(spec.StaticUsers))
	for _, u := range spec.StaticUsers {
		email := strings.ToLower(strings.TrimSpace(u.Email))
		uid := strings.TrimSpace(u.UserID)
		if email == "" || uid == "" {
			return errors.New("seed: dex static user requires non-empty email and userID")
		}
		if _, dup := seenEmails[email]; dup {
			return fmt.Errorf("seed: duplicate dex static user email %q", email)
		}
		if _, dup := seenUserIDs[uid]; dup {
			return fmt.Errorf("seed: duplicate dex static userID %q", uid)
		}
		seenEmails[email] = struct{}{}
		seenUserIDs[uid] = struct{}{}
	}
	for _, c := range spec.StaticClients {
		if strings.TrimSpace(c.ID) == "" || strings.TrimSpace(c.Name) == "" || len(c.RedirectURIs) == 0 {
			return fmt.Errorf("seed: dex static client %q requires id, name, and redirectURIs", c.ID)
		}
	}
	return nil
}

func defaultDexHeaderComment() string {
	return strings.Join([]string{
		"# Local development customer OIDC provider configuration (Dex) for Memoh OSS.",
		"# Generated deterministically by server/cmd/seed; placeholders (__MOCK_OIDC_PORT__, __PUBLIC_PORT__)",
		"# are substituted at container start by the mock-oidc entrypoint.",
		"# Development use only -- default password for all accounts below is: password",
	}, "\n")
}
