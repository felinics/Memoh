// Package webauthn adapts github.com/go-webauthn/webauthn for IAM passkey ceremonies.
package webauthn

import (
	"bytes"
	"encoding/json/v2"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
	gowebauthn "github.com/go-webauthn/webauthn/webauthn"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
)

const defaultPasskeyTimeout = 5 * time.Minute

// Config configures the customer WebAuthn relying party and COSE algorithm policy.
type Config struct {
	RPID             string
	RPDisplayName    string
	RPOrigins        []string
	ChallengeTimeout time.Duration
	AllowLegacyES256 bool
}

type webAuthnUser struct {
	user        public.User
	credentials []gowebauthn.Credential
}

type browserCeremony struct {
	gowebauthn.SessionData
	BrowserSessionID *uuid.UUID `json:"browser_session_id,omitempty"`
}

// Provider implements IAM passkey ceremonies using go-webauthn.
type Provider struct {
	wa               *gowebauthn.WebAuthn
	credentialParams []protocol.CredentialParameter
}

// New configures the customer WebAuthn relying party. All ceremonies enforce User Verification
// and advertise post-quantum/CNSA 2.0-ordered COSE algorithms (excluding EdDSA).
func New(cfg Config) (*Provider, error) {
	challengeTimeout := cfg.ChallengeTimeout
	if challengeTimeout <= 0 {
		challengeTimeout = defaultPasskeyTimeout
	}
	timeout := gowebauthn.TimeoutConfig{Enforce: true, Timeout: challengeTimeout, TimeoutUVD: challengeTimeout}
	wa, err := gowebauthn.New(&gowebauthn.Config{
		RPID:          cfg.RPID,
		RPDisplayName: cfg.RPDisplayName,
		RPOrigins:     cfg.RPOrigins,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			RequireResidentKey: protocol.ResidentKeyRequired(),
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			UserVerification:   protocol.VerificationRequired,
		},
		AttestationPreference: protocol.PreferNoAttestation,
		Timeouts:              gowebauthn.TimeoutsConfig{Login: timeout, Registration: timeout},
	})
	if err != nil {
		return nil, err
	}
	return &Provider{
		wa:               wa,
		credentialParams: CredentialParameters(cfg.AllowLegacyES256),
	}, nil
}

// CredentialParameters returns the PQC/CNSA 2.0-ordered WebAuthn pubKeyCredParams list:
// ML-DSA-87 -> ML-DSA-65 -> ML-DSA-44 -> ES384 -> ES512 -> RS384 -> PS384 -> RS256,
// appending legacy ES256 only when allowLegacyES256 is true, and always excluding EdDSA (-8).
func CredentialParameters(allowLegacyES256 bool) []protocol.CredentialParameter {
	params := []protocol.CredentialParameter{
		{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgMLDSA87},
		{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgMLDSA65},
		{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgMLDSA44},
		{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgES384},
		{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgES512},
		{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgRS384},
		{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgPS384},
		{Type: protocol.PublicKeyCredentialType, Algorithm: webauthncose.AlgRS256},
	}
	if allowLegacyES256 {
		params = append(params, protocol.CredentialParameter{
			Type:      protocol.PublicKeyCredentialType,
			Algorithm: webauthncose.AlgES256,
		})
	}
	return params
}

func (u webAuthnUser) WebAuthnID() []byte   { id := u.user.ID.UUID(); return id[:] }
func (u webAuthnUser) WebAuthnName() string { return u.user.Email }
func (u webAuthnUser) WebAuthnDisplayName() string {
	if name := strings.TrimSpace(u.user.DisplayName); name != "" {
		return name
	}
	return u.user.Email
}
func (u webAuthnUser) WebAuthnCredentials() []gowebauthn.Credential { return u.credentials }

// BeginRegistration initiates passkey creation for user, excluding already-enrolled credentials
// and advertising the configured PQC/CNSA 2.0 credential parameter preference order.
func (p *Provider) BeginRegistration(user public.User, keys []domain.Passkey, browserSessionID *uuid.UUID) (string, []byte, error) {
	waUser := makeWebAuthnUser(user, keys)
	options, data, err := p.wa.BeginRegistration(
		waUser,
		gowebauthn.WithCredentialParameters(slices.Clone(p.credentialParams)),
		gowebauthn.WithExclusions(gowebauthn.Credentials(waUser.credentials).CredentialDescriptors()),
	)
	if err != nil {
		return "", nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to begin passkey registration")
	}
	return encodeCeremony(options, data, browserSessionID)
}

// FinishRegistration verifies a browser credential creation payload and returns the attested credential.
func (p *Provider) FinishRegistration(
	user public.User,
	keys []domain.Passkey,
	stateJSON []byte,
	expectedBrowserSessionID *uuid.UUID,
	rawResponseJSON string,
) (domain.WebAuthnRegistrationResult, error) {
	parsed, err := protocol.ParseCredentialCreationResponseBytes([]byte(rawResponseJSON))
	if err != nil {
		return domain.WebAuthnRegistrationResult{}, domain.PasskeyInvalid()
	}
	data, err := decodeCeremony(stateJSON, expectedBrowserSessionID)
	if err != nil {
		return domain.WebAuthnRegistrationResult{}, err
	}
	cred, err := p.wa.CreateCredential(makeWebAuthnUser(user, keys), data, parsed)
	if err != nil {
		return domain.WebAuthnRegistrationResult{}, domain.PasskeyInvalid()
	}
	transports := make([]string, 0, len(cred.Transport))
	for _, transport := range cred.Transport {
		transports = append(transports, string(transport))
	}
	return domain.WebAuthnRegistrationResult{
		CredentialID:    cred.ID,
		PublicKey:       cred.PublicKey,
		COSEAlgorithm:   extractCOSEAlgorithm(cred.PublicKey),
		AttestationType: cred.AttestationType,
		AAGUID:          cred.Authenticator.AAGUID,
		SignCount:       int64(cred.Authenticator.SignCount),
		Transports:      transports,
		BackupEligible:  cred.Flags.BackupEligible,
		BackupState:     cred.Flags.BackupState,
	}, nil
}

// BeginDiscoverableLogin initiates a usernameless passkey login ceremony requiring UV.
func (p *Provider) BeginDiscoverableLogin() (string, []byte, error) {
	options, data, err := p.wa.BeginDiscoverableLogin(gowebauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return "", nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to begin passkey login")
	}
	return encodeCeremony(options, data, nil)
}

// ParseAssertionRawID extracts the raw credential ID from a browser assertion response before loading the user.
func (p *Provider) ParseAssertionRawID(rawResponseJSON string) ([]byte, error) {
	parsed, err := protocol.ParseCredentialRequestResponseBytes([]byte(rawResponseJSON))
	if err != nil {
		return nil, domain.PasskeyInvalid()
	}
	return parsed.RawID, nil
}

// FinishDiscoverableLogin validates a discoverable assertion against the resolved user and their enrolled keys.
func (p *Provider) FinishDiscoverableLogin(
	user public.User,
	keys []domain.Passkey,
	stateJSON []byte,
	rawResponseJSON string,
) (domain.WebAuthnAssertionResult, error) {
	parsed, err := protocol.ParseCredentialRequestResponseBytes([]byte(rawResponseJSON))
	if err != nil {
		return domain.WebAuthnAssertionResult{}, domain.PasskeyInvalid()
	}
	data, err := decodeCeremony(stateJSON, nil)
	if err != nil {
		return domain.WebAuthnAssertionResult{}, err
	}
	waUser := makeWebAuthnUser(user, keys)
	cred, err := p.wa.ValidateDiscoverableLogin(func(_, handle []byte) (gowebauthn.User, error) {
		if !bytes.Equal(waUser.WebAuthnID(), handle) {
			return nil, domain.PasskeyInvalid()
		}
		return waUser, nil
	}, data, parsed)
	if err != nil {
		return domain.WebAuthnAssertionResult{}, domain.PasskeyInvalid()
	}
	return domain.WebAuthnAssertionResult{
		CredentialID:    cred.ID,
		AssertedCounter: parsed.Response.AuthenticatorData.Counter,
		NewSignCount:    int64(cred.Authenticator.SignCount),
		BackupState:     cred.Flags.BackupState,
	}, nil
}

// BeginUserLogin initiates a user-bound passkey assertion ceremony for MFA or step-up verification.
func (p *Provider) BeginUserLogin(user public.User, keys []domain.Passkey, browserSessionID *uuid.UUID) (string, []byte, error) {
	options, data, err := p.wa.BeginLogin(
		makeWebAuthnUser(user, keys),
		gowebauthn.WithUserVerification(protocol.VerificationRequired),
	)
	if err != nil {
		return "", nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to begin passkey challenge")
	}
	return encodeCeremony(options, data, browserSessionID)
}

// FinishUserLogin validates a user-bound passkey assertion for MFA or step-up verification.
func (p *Provider) FinishUserLogin(
	user public.User,
	keys []domain.Passkey,
	stateJSON []byte,
	expectedBrowserSessionID *uuid.UUID,
	rawResponseJSON string,
) (domain.WebAuthnAssertionResult, error) {
	parsed, err := protocol.ParseCredentialRequestResponseBytes([]byte(rawResponseJSON))
	if err != nil {
		return domain.WebAuthnAssertionResult{}, domain.PasskeyInvalid()
	}
	data, err := decodeCeremony(stateJSON, expectedBrowserSessionID)
	if err != nil {
		return domain.WebAuthnAssertionResult{}, err
	}
	cred, err := p.wa.ValidateLogin(makeWebAuthnUser(user, keys), data, parsed)
	if err != nil {
		return domain.WebAuthnAssertionResult{}, domain.PasskeyInvalid()
	}
	return domain.WebAuthnAssertionResult{
		CredentialID:    cred.ID,
		AssertedCounter: parsed.Response.AuthenticatorData.Counter,
		NewSignCount:    int64(cred.Authenticator.SignCount),
		BackupState:     cred.Flags.BackupState,
	}, nil
}

// normalizeDescriptorTransports normalizes stored transports for WebAuthn allowCredentials and
// excludeCredentials descriptors so passkeys work both locally and cross-device via hybrid QR:
//   - Empty stored transports return nil (omitted in JSON) so clients probe all available transports.
//   - Legacy "cable" is remapped to "hybrid", casing and whitespace are normalized, and duplicates are dropped.
//   - Credentials advertising "internal", "hybrid", or backup eligibility include both "internal" and
//     "hybrid" so platform-only ["internal"] records never suppress cross-device QR prompts and
//     QR-enrolled ["hybrid"] records still match synced platform keys and WebKit exclusions.
//   - Device-bound roaming security keys (for example ["usb", "nfc"]) retain their exact hardware transports.
func normalizeDescriptorTransports(raw []string, backupEligible bool) []protocol.AuthenticatorTransport {
	if len(raw) == 0 {
		return nil
	}
	transports := make([]protocol.AuthenticatorTransport, 0, len(raw)+2)
	hasInternal := false
	hasHybrid := false
	for _, item := range raw {
		normalized := strings.ToLower(strings.TrimSpace(item))
		if normalized == "" {
			continue
		}
		if normalized == "cable" {
			normalized = string(protocol.Hybrid)
		}
		t := protocol.AuthenticatorTransport(normalized)
		if slices.Contains(transports, t) {
			continue
		}
		if t == protocol.Internal {
			hasInternal = true
		}
		if t == protocol.Hybrid {
			hasHybrid = true
		}
		transports = append(transports, t)
	}
	if len(transports) == 0 {
		return nil
	}
	if hasInternal || hasHybrid || backupEligible {
		if !hasInternal {
			transports = append(transports, protocol.Internal)
		}
		if !hasHybrid {
			transports = append(transports, protocol.Hybrid)
		}
	}
	return transports
}

func makeWebAuthnUser(user public.User, keys []domain.Passkey) webAuthnUser {
	u := webAuthnUser{user: user, credentials: make([]gowebauthn.Credential, 0, len(keys))}
	for _, key := range keys {
		u.credentials = append(u.credentials, gowebauthn.Credential{
			ID:              key.CredentialID,
			PublicKey:       key.PublicKey,
			AttestationType: key.AttestationType,
			Transport:       normalizeDescriptorTransports(key.Transports, key.BackupEligible),
			Flags: gowebauthn.CredentialFlags{
				UserVerified:   true,
				BackupEligible: key.BackupEligible,
				BackupState:    key.BackupState,
			},
			Authenticator: gowebauthn.Authenticator{
				AAGUID:    key.AAGUID,
				SignCount: uint32(key.SignCount), // #nosec G115 -- Stored from the authenticator's unsigned 32-bit counter.
			},
		})
	}
	return u
}

func encodeCeremony(options any, data *gowebauthn.SessionData, browserSessionID *uuid.UUID) (string, []byte, error) {
	raw, err := json.Marshal(options)
	if err != nil {
		return "", nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to encode WebAuthn options")
	}
	state, err := json.Marshal(browserCeremony{SessionData: *data, BrowserSessionID: browserSessionID})
	if err != nil {
		return "", nil, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "failed to encode WebAuthn ceremony state")
	}
	return string(raw), state, nil
}

func decodeCeremony(stateJSON []byte, expectedBrowserSessionID *uuid.UUID) (gowebauthn.SessionData, error) {
	var stored browserCeremony
	if err := json.Unmarshal(stateJSON, &stored); err != nil {
		return gowebauthn.SessionData{}, apperr.Wrap(err, apperr.KindInternal, public.CodeStoreFailed, "invalid stored passkey challenge")
	}
	if !sameOptionalID(stored.BrowserSessionID, expectedBrowserSessionID) {
		return gowebauthn.SessionData{}, domain.PasskeyInvalid()
	}
	return stored.SessionData, nil
}

func sameOptionalID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func extractCOSEAlgorithm(publicKey []byte) string {
	var pk webauthncose.PublicKeyData
	if err := webauthncbor.Unmarshal(publicKey, &pk); err != nil {
		return ""
	}
	return webauthncose.COSEAlgorithmIdentifier(pk.Algorithm).String()
}
