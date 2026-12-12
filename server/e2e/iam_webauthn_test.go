package e2e_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"testing"
	"uuid"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
)

// testAuthenticator generates browser-format WebAuthn responses using a real P-256 key.
// It implements only ES256 and the none attestation format used by IAM.
type testAuthenticator struct {
	key          *ecdsa.PrivateKey
	credentialID []byte
	userHandle   []byte
	flags        protocol.AuthenticatorFlags
}

func newTestAuthenticator(t *testing.T, synced bool) *testAuthenticator {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewV4()
	flags := protocol.FlagUserPresent | protocol.FlagUserVerified
	if synced {
		flags |= protocol.FlagBackupEligible | protocol.FlagBackupState
	}
	return &testAuthenticator{key: key, credentialID: id[:], flags: flags}
}

func (a *testAuthenticator) registration(t *testing.T, options, origin string, counter uint32) string {
	t.Helper()
	var creation protocol.CredentialCreation
	if err := json.Unmarshal([]byte(options), &creation); err != nil {
		t.Fatal(err)
	}
	p := creation.Response
	if p.AuthenticatorSelection.UserVerification != protocol.VerificationRequired || p.AuthenticatorSelection.ResidentKey != protocol.ResidentKeyRequirementRequired || p.Attestation != protocol.PreferNoAttestation {
		t.Fatal("registration options should require a resident credential with UV and no attestation")
	}
	idStr, ok := p.User.ID.(string)
	if !ok {
		t.Fatalf("unexpected WebAuthn user handle type %T", p.User.ID)
	}
	var err error
	a.userHandle, err = base64.RawURLEncoding.DecodeString(idStr)
	if err != nil || len(a.userHandle) != 16 {
		t.Fatalf("invalid WebAuthn user handle: %v", err)
	}
	client := testClientData(t, protocol.CreateCeremony, p.Challenge.String(), origin)
	data := a.authData(p.RelyingParty.ID, counter, protocol.FlagAttestedCredentialData)
	data = append(data, make([]byte, 16)...)
	data = binary.BigEndian.AppendUint16(data, 16)
	data = append(data, a.credentialID...)
	point, err := a.key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	keyData := webauthncose.PublicKeyData{KeyType: int64(webauthncose.EllipticKey), Algorithm: int64(webauthncose.AlgES256)}
	coseKey, err := webauthncbor.Marshal(webauthncose.EC2PublicKeyData{
		PublicKeyData: keyData,
		Curve:         int64(webauthncose.P256), XCoord: point[1:33], YCoord: point[33:],
	})
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, coseKey...)
	attestation, err := webauthncbor.Marshal(struct {
		Format    string   `cbor:"fmt"`
		Statement struct{} `cbor:"attStmt"`
		AuthData  []byte   `cbor:"authData"`
	}{Format: "none", AuthData: data})
	if err != nil {
		t.Fatal(err)
	}
	return a.response(t, struct {
		AttestationObject string   `json:"attestationObject"`
		ClientDataJSON    string   `json:"clientDataJSON"`
		Transports        []string `json:"transports"`
	}{base64.RawURLEncoding.EncodeToString(attestation), base64.RawURLEncoding.EncodeToString(client), []string{"internal"}})
}

func (a *testAuthenticator) assertion(t *testing.T, options, origin string, counter uint32) string {
	t.Helper()
	var assertion protocol.CredentialAssertion
	if err := json.Unmarshal([]byte(options), &assertion); err != nil {
		t.Fatal(err)
	}
	p := assertion.Response
	if p.UserVerification != protocol.VerificationRequired {
		t.Fatal("assertion options should require UV")
	}
	client := testClientData(t, protocol.AssertCeremony, p.Challenge.String(), origin)
	data := a.authData(p.RelyingPartyID, counter, 0)
	clientHash := sha256.Sum256(client)
	digest := sha256.Sum256(append(append([]byte(nil), data...), clientHash[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return a.response(t, struct {
		AuthenticatorData string `json:"authenticatorData"`
		ClientDataJSON    string `json:"clientDataJSON"`
		Signature         string `json:"signature"`
		UserHandle        string `json:"userHandle"`
	}{base64.RawURLEncoding.EncodeToString(data), base64.RawURLEncoding.EncodeToString(client), base64.RawURLEncoding.EncodeToString(sig), base64.RawURLEncoding.EncodeToString(a.userHandle)})
}

func (a *testAuthenticator) authData(rpID string, counter uint32, extraFlags protocol.AuthenticatorFlags) []byte {
	rpHash := sha256.Sum256([]byte(rpID))
	return binary.BigEndian.AppendUint32(append(rpHash[:], byte(a.flags|extraFlags)), counter)
}

func (a *testAuthenticator) response(t *testing.T, response any) string {
	t.Helper()
	id := base64.RawURLEncoding.EncodeToString(a.credentialID)
	raw, err := json.Marshal(struct {
		ID       string                  `json:"id"`
		RawID    string                  `json:"rawId"`
		Response any                     `json:"response"`
		Type     protocol.CredentialType `json:"type"`
	}{id, id, response, protocol.PublicKeyCredentialType})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func testClientData(t *testing.T, typ protocol.CeremonyType, challenge, origin string) []byte {
	t.Helper()
	data, err := json.Marshal(struct {
		Challenge string                `json:"challenge"`
		Origin    string                `json:"origin"`
		Type      protocol.CeremonyType `json:"type"`
	}{challenge, origin, typ})
	if err != nil {
		t.Fatal(err)
	}
	return data
}
