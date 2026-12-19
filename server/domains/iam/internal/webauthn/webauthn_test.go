package webauthn_test

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/v2"
	"slices"
	"testing"
	"time"
	"uuid"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/webauthn"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
)

const (
	testRPID   = "app.memoh.example"
	testOrigin = "https://app.memoh.example"
)

type parsedCreationOptions struct {
	PublicKey struct {
		Challenge        string                         `json:"challenge"`
		PubKeyCredParams []protocol.CredentialParameter `json:"pubKeyCredParams"`
	} `json:"publicKey"`
}

func TestWebAuthnPQCCredentialParametersAndRegistrationPolicy(t *testing.T) {
	t.Parallel()

	user := public.User{
		ID:          public.NewUserID(),
		Email:       "pqc@example.test",
		DisplayName: "PQC User",
	}

	t.Run("default_allows_legacy_es256_after_pqc_and_cnsa_excludes_eddsa", func(t *testing.T) {
		t.Parallel()

		prov, err := webauthn.New(webauthn.Config{
			RPID:             testRPID,
			RPDisplayName:    "Memoh",
			RPOrigins:        []string{testOrigin},
			ChallengeTimeout: 5 * time.Minute,
			AllowLegacyES256: true,
		})
		if err != nil {
			t.Fatalf("webauthn.New failed: %v", err)
		}

		sessionID := uuid.NewV7()
		rawOpts, _, err := prov.BeginRegistration(user, nil, &sessionID)
		if err != nil {
			t.Fatalf("BeginRegistration failed: %v", err)
		}

		algs := extractCredParamAlgs(t, rawOpts)
		want := []webauthncose.COSEAlgorithmIdentifier{
			webauthncose.AlgMLDSA87,
			webauthncose.AlgMLDSA65,
			webauthncose.AlgMLDSA44,
			webauthncose.AlgES384,
			webauthncose.AlgES512,
			webauthncose.AlgRS384,
			webauthncose.AlgPS384,
			webauthncose.AlgRS256,
			webauthncose.AlgES256,
		}
		if !slices.Equal(algs, want) {
			t.Fatalf("pubKeyCredParams algs = %v, want %v", algs, want)
		}
		if slices.Contains(algs, webauthncose.AlgEdDSA) {
			t.Fatalf("EdDSA (-8) must be excluded from pubKeyCredParams: %v", algs)
		}

		// ML-DSA-87, ML-DSA-65, ML-DSA-44, ES384, and legacy ES256 are accepted.
		for _, tc := range []struct {
			name    string
			keyCBOR []byte
			wantAlg string
		}{
			{"ML-DSA-87", encodeMLDSACOSEKey(t, webauthncose.AlgMLDSA87, mldsa.MLDSA87()), "ML-DSA-87"},
			{"ML-DSA-65", encodeMLDSACOSEKey(t, webauthncose.AlgMLDSA65, mldsa.MLDSA65()), "ML-DSA-65"},
			{"ML-DSA-44", encodeMLDSACOSEKey(t, webauthncose.AlgMLDSA44, mldsa.MLDSA44()), "ML-DSA-44"},
			{"ES384", encodeECDSACOSEKey(t, webauthncose.AlgES384, webauthncose.P384, elliptic.P384()), "ES384"},
			{"ES256", encodeECDSACOSEKey(t, webauthncose.AlgES256, webauthncose.P256, elliptic.P256()), "ES256"},
		} {
			optsJSON, stateJSON, beginErr := prov.BeginRegistration(user, nil, &sessionID)
			if beginErr != nil {
				t.Fatalf("%s BeginRegistration failed: %v", tc.name, beginErr)
			}
			challenge := extractChallenge(t, optsJSON)
			respJSON := buildNoneAttestationResponse(t, challenge, tc.keyCBOR)
			res, finErr := prov.FinishRegistration(user, nil, stateJSON, &sessionID, respJSON)
			if finErr != nil {
				t.Fatalf("%s FinishRegistration unexpectedly failed: %v", tc.name, finErr)
			}
			if res.COSEAlgorithm != tc.wantAlg {
				t.Fatalf("%s COSEAlgorithm = %q, want %q", tc.name, res.COSEAlgorithm, tc.wantAlg)
			}
		}

		// EdDSA (-8) must be rejected at registration even when legacy ES256 is enabled.
		optsJSON, stateJSON, err := prov.BeginRegistration(user, nil, &sessionID)
		if err != nil {
			t.Fatalf("EdDSA BeginRegistration failed: %v", err)
		}
		edResp := buildNoneAttestationResponse(t, extractChallenge(t, optsJSON), encodeEdDSACOSEKey(t))
		if _, finErr := prov.FinishRegistration(user, nil, stateJSON, &sessionID, edResp); finErr == nil {
			t.Fatal("expected EdDSA registration to be rejected")
		}
	})

	t.Run("strict_pqc_disables_legacy_es256_in_options_and_rejects_at_registration", func(t *testing.T) {
		t.Parallel()

		prov, err := webauthn.New(webauthn.Config{
			RPID:             testRPID,
			RPDisplayName:    "Memoh",
			RPOrigins:        []string{testOrigin},
			ChallengeTimeout: 5 * time.Minute,
			AllowLegacyES256: false,
		})
		if err != nil {
			t.Fatalf("webauthn.New failed: %v", err)
		}

		sessionID := uuid.NewV7()
		optsJSON, stateJSON, err := prov.BeginRegistration(user, nil, &sessionID)
		if err != nil {
			t.Fatalf("BeginRegistration failed: %v", err)
		}

		algs := extractCredParamAlgs(t, optsJSON)
		want := []webauthncose.COSEAlgorithmIdentifier{
			webauthncose.AlgMLDSA87,
			webauthncose.AlgMLDSA65,
			webauthncose.AlgMLDSA44,
			webauthncose.AlgES384,
			webauthncose.AlgES512,
			webauthncose.AlgRS384,
			webauthncose.AlgPS384,
			webauthncose.AlgRS256,
		}
		if !slices.Equal(algs, want) {
			t.Fatalf("strict pubKeyCredParams algs = %v, want %v", algs, want)
		}
		if slices.Contains(algs, webauthncose.AlgES256) || slices.Contains(algs, webauthncose.AlgEdDSA) {
			t.Fatalf("strict mode must omit ES256 and EdDSA from pubKeyCredParams: %v", algs)
		}

		// Attempting to register an ES256 credential must be rejected by FinishRegistration.
		es256Resp := buildNoneAttestationResponse(
			t,
			extractChallenge(t, optsJSON),
			encodeECDSACOSEKey(t, webauthncose.AlgES256, webauthncose.P256, elliptic.P256()),
		)
		if _, finErr := prov.FinishRegistration(user, nil, stateJSON, &sessionID, es256Resp); finErr == nil {
			t.Fatal("expected ES256 registration to be rejected when AllowLegacyES256 is false")
		}

		// ML-DSA-87 and ES384 still register cleanly in strict mode.
		for _, tc := range []struct {
			name    string
			keyCBOR []byte
			wantAlg string
		}{
			{"ML-DSA-87", encodeMLDSACOSEKey(t, webauthncose.AlgMLDSA87, mldsa.MLDSA87()), "ML-DSA-87"},
			{"ES384", encodeECDSACOSEKey(t, webauthncose.AlgES384, webauthncose.P384, elliptic.P384()), "ES384"},
		} {
			oJSON, sJSON, beginErr := prov.BeginRegistration(user, nil, &sessionID)
			if beginErr != nil {
				t.Fatalf("strict %s BeginRegistration failed: %v", tc.name, beginErr)
			}
			resp := buildNoneAttestationResponse(t, extractChallenge(t, oJSON), tc.keyCBOR)
			res, finErr := prov.FinishRegistration(user, nil, sJSON, &sessionID, resp)
			if finErr != nil {
				t.Fatalf("strict %s FinishRegistration failed: %v", tc.name, finErr)
			}
			if res.COSEAlgorithm != tc.wantAlg {
				t.Fatalf("strict %s COSEAlgorithm = %q, want %q", tc.name, res.COSEAlgorithm, tc.wantAlg)
			}
		}
	})
}

func extractCredParamAlgs(t *testing.T, rawOpts string) []webauthncose.COSEAlgorithmIdentifier {
	t.Helper()
	var parsed parsedCreationOptions
	if err := json.Unmarshal([]byte(rawOpts), &parsed); err != nil {
		t.Fatalf("unmarshal registration options: %v", err)
	}
	out := make([]webauthncose.COSEAlgorithmIdentifier, 0, len(parsed.PublicKey.PubKeyCredParams))
	for _, p := range parsed.PublicKey.PubKeyCredParams {
		if p.Type != protocol.PublicKeyCredentialType {
			t.Fatalf("unexpected credential param type %q", p.Type)
		}
		out = append(out, p.Algorithm)
	}
	return out
}

func extractChallenge(t *testing.T, rawOpts string) string {
	t.Helper()
	var parsed parsedCreationOptions
	if err := json.Unmarshal([]byte(rawOpts), &parsed); err != nil {
		t.Fatalf("unmarshal registration options: %v", err)
	}
	if parsed.PublicKey.Challenge == "" {
		t.Fatal("missing challenge in registration options")
	}
	return parsed.PublicKey.Challenge
}

func encodeMLDSACOSEKey(t *testing.T, alg webauthncose.COSEAlgorithmIdentifier, params mldsa.Parameters) []byte {
	t.Helper()
	sk, err := mldsa.GenerateKey(params)
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(%s): %v", alg, err)
	}
	raw, err := webauthncbor.Marshal(webauthncose.AKPPublicKeyData{
		KeyType:   int64(webauthncose.AKP),
		Algorithm: int64(alg),
		PublicKey: sk.PublicKey().Bytes(),
	})
	if err != nil {
		t.Fatalf("marshal AKP COSE key: %v", err)
	}
	return raw
}

func encodeECDSACOSEKey(t *testing.T, alg webauthncose.COSEAlgorithmIdentifier, crv webauthncose.COSEEllipticCurve, curve elliptic.Curve) []byte {
	t.Helper()
	sk, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey(%s): %v", alg, err)
	}
	uncompressed, err := sk.PublicKey.Bytes()
	if err != nil {
		t.Fatalf("ecdsa.PublicKey.Bytes(%s): %v", alg, err)
	}
	coordLen := (len(uncompressed) - 1) / 2
	raw, err := webauthncbor.Marshal(webauthncose.EC2PublicKeyData{
		KeyType:   int64(webauthncose.EllipticKey),
		Algorithm: int64(alg),
		Curve:     int64(crv),
		XCoord:    uncompressed[1 : 1+coordLen],
		YCoord:    uncompressed[1+coordLen:],
	})
	if err != nil {
		t.Fatalf("marshal EC2 COSE key: %v", err)
	}
	return raw
}

func encodeEdDSACOSEKey(t *testing.T) []byte {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	raw, err := webauthncbor.Marshal(webauthncose.OKPPublicKeyData{
		KeyType:   int64(webauthncose.OctetKey),
		Algorithm: int64(webauthncose.AlgEdDSA),
		Curve:     int64(webauthncose.Ed25519),
		XCoord:    pub,
	})
	if err != nil {
		t.Fatalf("marshal OKP COSE key: %v", err)
	}
	return raw
}

func buildNoneAttestationResponse(t *testing.T, challenge string, coseKeyCBOR []byte) string {
	t.Helper()

	credID := make([]byte, 32)
	if _, err := rand.Read(credID); err != nil {
		t.Fatalf("rand credID: %v", err)
	}

	rpHash := sha256.Sum256([]byte(testRPID))
	var authData []byte
	authData = append(authData, rpHash[:]...)
	authData = append(authData, byte(protocol.FlagUserPresent|protocol.FlagUserVerified|protocol.FlagAttestedCredentialData))
	authData = binary.BigEndian.AppendUint32(authData, 0) // signCount
	authData = append(authData, make([]byte, 16)...)      // zero AAGUID
	authData = binary.BigEndian.AppendUint16(authData, uint16(len(credID)))
	authData = append(authData, credID...)
	authData = append(authData, coseKeyCBOR...)

	attObj, err := webauthncbor.Marshal(map[string]any{
		"fmt":      "none",
		"attStmt":  map[string]any{},
		"authData": authData,
	})
	if err != nil {
		t.Fatalf("marshal attestationObject: %v", err)
	}

	clientData, err := json.Marshal(map[string]any{
		"type":        "webauthn.create",
		"challenge":   challenge,
		"origin":      testOrigin,
		"crossOrigin": false,
	})
	if err != nil {
		t.Fatalf("marshal clientDataJSON: %v", err)
	}

	b64 := base64.RawURLEncoding.EncodeToString
	payload, err := json.Marshal(map[string]any{
		"id":    b64(credID),
		"rawId": b64(credID),
		"type":  "public-key",
		"response": map[string]any{
			"attestationObject": b64(attObj),
			"clientDataJSON":    b64(clientData),
		},
	})
	if err != nil {
		t.Fatalf("marshal creation response: %v", err)
	}
	return string(payload)
}

func TestBeginRegistrationFallsBackDisplayNameToEmail(t *testing.T) {
	t.Parallel()

	p, err := webauthn.New(webauthn.Config{
		RPID:             testRPID,
		RPDisplayName:    "Memoh",
		RPOrigins:        []string{testOrigin},
		ChallengeTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	user := public.User{ID: public.NewUserID(), Email: "noname@example.com", DisplayName: "   "}
	optionsJSON, _, err := p.BeginRegistration(user, nil, nil)
	if err != nil {
		t.Fatalf("BeginRegistration: %v", err)
	}
	var parsed struct {
		PublicKey struct {
			User struct {
				Name        string `json:"name"`
				DisplayName string `json:"displayName"`
			} `json:"user"`
		} `json:"publicKey"`
	}
	if unmarshalErr := json.Unmarshal([]byte(optionsJSON), &parsed); unmarshalErr != nil {
		t.Fatalf("unmarshal optionsJSON: %v", unmarshalErr)
	}
	if parsed.PublicKey.User.DisplayName != "noname@example.com" {
		t.Fatalf("WebAuthn displayName = %q, want email fallback %q", parsed.PublicKey.User.DisplayName, "noname@example.com")
	}
}
