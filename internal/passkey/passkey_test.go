package passkey

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testRPID   = "photos.example.com"
	testOrigin = "https://photos.example.com"
)

var testAAGUID = []byte{
	0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
	0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10,
}

func testConfig() RPConfig {
	return RPConfig{
		RPID:           testRPID,
		RPName:         "Example Photos",
		AllowedOrigins: []string{testOrigin},
	}
}

// testAuthenticator is a software authenticator: real key material, real
// signatures, and full control over the bytes a hostile one would vary.
type testAuthenticator struct {
	alg    int64
	credID []byte
	cose   []byte
	sign   func(message []byte) []byte
}

func newTestAuthenticator(t *testing.T, alg int64) *testAuthenticator {
	t.Helper()
	credID := make([]byte, 16)
	if _, err := rand.Read(credID); err != nil {
		t.Fatalf("credential ID: %v", err)
	}
	auth := &testAuthenticator{alg: alg, credID: credID}
	switch alg {
	case AlgES256:
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate P-256 key: %v", err)
		}
		auth.cose = cborEncode(map[any]any{
			int64(1):  int64(2),
			int64(3):  int64(AlgES256),
			int64(-1): int64(1),
			int64(-2): key.X.FillBytes(make([]byte, 32)),
			int64(-3): key.Y.FillBytes(make([]byte, 32)),
		})
		auth.sign = func(message []byte) []byte {
			digest := sha256.Sum256(message)
			sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
			if err != nil {
				panic(err)
			}
			return sig
		}
	case AlgRS256:
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate RSA key: %v", err)
		}
		auth.cose = cborEncode(map[any]any{
			int64(1):  int64(3),
			int64(3):  int64(AlgRS256),
			int64(-1): key.N.Bytes(),
			int64(-2): big.NewInt(int64(key.E)).Bytes(),
		})
		auth.sign = func(message []byte) []byte {
			digest := sha256.Sum256(message)
			sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
			if err != nil {
				panic(err)
			}
			return sig
		}
	case AlgEdDSA:
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate Ed25519 key: %v", err)
		}
		auth.cose = cborEncode(map[any]any{
			int64(1):  int64(1),
			int64(3):  int64(AlgEdDSA),
			int64(-1): int64(6),
			int64(-2): []byte(public),
		})
		auth.sign = func(message []byte) []byte { return ed25519.Sign(private, message) }
	default:
		t.Fatalf("unsupported algorithm %d", alg)
	}
	return auth
}

// authDataSpec describes the authenticator data a test wants, including the
// parts a legitimate authenticator would never produce.
type authDataSpec struct {
	rpID       string
	flags      byte
	signCount  uint32
	aaguid     []byte
	credID     []byte
	cose       []byte
	extensions []byte
}

func buildAuthData(spec authDataSpec) []byte {
	out := make([]byte, 0, 96+len(spec.credID)+len(spec.cose))
	hash := sha256.Sum256([]byte(spec.rpID))
	out = append(out, hash[:]...)
	out = append(out, spec.flags)
	var counter [4]byte
	binary.BigEndian.PutUint32(counter[:], spec.signCount)
	out = append(out, counter[:]...)
	if spec.flags&flagAttestedCredential != 0 {
		aaguid := spec.aaguid
		if aaguid == nil {
			aaguid = make([]byte, authDataAAGUIDLen)
		}
		out = append(out, aaguid...)
		var length [2]byte
		binary.BigEndian.PutUint16(length[:], uint16(len(spec.credID)))
		out = append(out, length[:]...)
		out = append(out, spec.credID...)
		out = append(out, spec.cose...)
	}
	out = append(out, spec.extensions...)
	return out
}

func clientDataRaw(t *testing.T, dataType, challenge, origin string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":        dataType,
		"challenge":   challenge,
		"origin":      origin,
		"crossOrigin": false,
	})
	if err != nil {
		t.Fatalf("marshal client data: %v", err)
	}
	return raw
}

func b64(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

func newAttestationObject(t *testing.T, format string, statement map[any]any, authData []byte) []byte {
	t.Helper()
	if statement == nil {
		statement = map[any]any{}
	}
	return cborEncode(map[any]any{
		"fmt":      format,
		"attStmt":  statement,
		"authData": authData,
	})
}

func makeRegistrationResponse(t *testing.T, credID, clientRaw, attObj []byte) RegistrationResponse {
	t.Helper()
	return RegistrationResponse{
		ID:                b64(credID),
		ClientDataJSON:    b64(clientRaw),
		AttestationObject: b64(attObj),
	}
}

func makeAssertionResponse(t *testing.T, credID, clientRaw, authData, signature []byte) AssertionResponse {
	t.Helper()
	return AssertionResponse{
		ID:                b64(credID),
		ClientDataJSON:    b64(clientRaw),
		AuthenticatorData: b64(authData),
		Signature:         b64(signature),
	}
}

func (a *testAuthenticator) signAssertion(clientRaw, authData []byte) []byte {
	digest := sha256.Sum256(clientRaw)
	message := make([]byte, 0, len(authData)+len(digest))
	message = append(message, authData...)
	message = append(message, digest[:]...)
	return a.sign(message)
}

func (a *testAuthenticator) registrationResponse(t *testing.T, challenge, origin string, spec authDataSpec) RegistrationResponse {
	t.Helper()
	if spec.credID == nil {
		spec.credID = a.credID
	}
	if spec.cose == nil {
		spec.cose = a.cose
	}
	clientRaw := clientDataRaw(t, clientDataTypeCreate, challenge, origin)
	attObj := newAttestationObject(t, "none", nil, buildAuthData(spec))
	return makeRegistrationResponse(t, spec.credID, clientRaw, attObj)
}

func (a *testAuthenticator) assertionResponse(t *testing.T, challenge, origin string, spec authDataSpec) AssertionResponse {
	t.Helper()
	clientRaw := clientDataRaw(t, clientDataTypeGet, challenge, origin)
	authData := buildAuthData(spec)
	return makeAssertionResponse(t, a.credID, clientRaw, authData, a.signAssertion(clientRaw, authData))
}

func newChallenge(t *testing.T) string {
	t.Helper()
	raw := make([]byte, challengeBytes)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("challenge: %v", err)
	}
	return b64(raw)
}

func registrationSpec(a *testAuthenticator) authDataSpec {
	return authDataSpec{
		rpID:   testRPID,
		flags:  flagUserPresent | flagUserVerified | flagAttestedCredential,
		aaguid: testAAGUID,
		credID: a.credID,
		cose:   a.cose,
	}
}

func mustRegister(t *testing.T, a *testAuthenticator) *Credential {
	t.Helper()
	challenge := newChallenge(t)
	cred, err := VerifyRegistration(testConfig(), challenge, a.registrationResponse(t, challenge, testOrigin, registrationSpec(a)))
	if err != nil {
		t.Fatalf("VerifyRegistration: %v", err)
	}
	return cred
}

func wantErr(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("error = %v, want %v", err, target)
	}
}

func TestRegistrationAndAssertionRoundTrip(t *testing.T) {
	algorithms := []struct {
		name string
		alg  int64
	}{
		{"ES256", AlgES256},
		{"RS256", AlgRS256},
		{"EdDSA", AlgEdDSA},
	}
	for _, tc := range algorithms {
		t.Run(tc.name, func(t *testing.T) {
			authenticator := newTestAuthenticator(t, tc.alg)
			cfg := testConfig()
			challenge := newChallenge(t)

			credential, err := VerifyRegistration(cfg, challenge, authenticator.registrationResponse(t, challenge, testOrigin, registrationSpec(authenticator)))
			if err != nil {
				t.Fatalf("VerifyRegistration: %v", err)
			}
			if !bytes.Equal(credential.ID, authenticator.credID) {
				t.Fatalf("credential ID = %x, want %x", credential.ID, authenticator.credID)
			}
			if !bytes.Equal(credential.PublicKeyCOSE, authenticator.cose) {
				t.Fatalf("stored COSE key does not round-trip the authenticator bytes")
			}
			if !bytes.Equal(credential.AAGUID, testAAGUID) {
				t.Fatalf("AAGUID = %x, want %x", credential.AAGUID, testAAGUID)
			}
			if credential.SignCount != 0 {
				t.Fatalf("sign count = %d, want 0", credential.SignCount)
			}
			if !credential.UserVerified {
				t.Fatalf("UV flag was not recorded")
			}
			if credential.BackupEligible || credential.BackupState {
				t.Fatalf("BE/BS flags were set on a device-bound credential")
			}
			if credential.AttestationFormat != "none" {
				t.Fatalf("attestation format = %q, want none", credential.AttestationFormat)
			}

			for _, count := range []uint32{1, 2} {
				assertionChallenge := newChallenge(t)
				spec := authDataSpec{
					rpID:      testRPID,
					flags:     flagUserPresent | flagUserVerified,
					signCount: count,
					credID:    authenticator.credID,
					cose:      authenticator.cose,
				}
				next, err := VerifyAssertion(cfg, assertionChallenge, *credential, authenticator.assertionResponse(t, assertionChallenge, testOrigin, spec))
				if err != nil {
					t.Fatalf("VerifyAssertion(%d): %v", count, err)
				}
				if next != count {
					t.Fatalf("new sign count = %d, want %d", next, count)
				}
				credential.SignCount = next
			}
		})
	}
}

func TestRegistrationRecordsBackupFlagsAndTransports(t *testing.T) {
	authenticator := newTestAuthenticator(t, AlgES256)
	spec := registrationSpec(authenticator)
	spec.flags |= flagBackupEligible | flagBackupState
	challenge := newChallenge(t)
	response := authenticator.registrationResponse(t, challenge, testOrigin, spec)
	response.Transports = []string{"Internal", " usb ", "usb", "telepathy"}

	credential, err := VerifyRegistration(testConfig(), challenge, response)
	if err != nil {
		t.Fatalf("VerifyRegistration: %v", err)
	}
	if !credential.BackupEligible || !credential.BackupState {
		t.Fatalf("BE=%v BS=%v, want both true for a synced passkey", credential.BackupEligible, credential.BackupState)
	}
	want := []string{"internal", "usb"}
	if !reflect.DeepEqual(credential.Transports, want) {
		t.Fatalf("transports = %v, want %v", credential.Transports, want)
	}
}

func TestRegistrationRejects(t *testing.T) {
	cfg := testConfig()
	challenge := newChallenge(t)

	// The authenticator is shared so the subtests fail on the check under test,
	// not on a broken fixture.
	authenticator := newTestAuthenticator(t, AlgES256)

	t.Run("wrong challenge", func(t *testing.T) {
		response := authenticator.registrationResponse(t, newChallenge(t), testOrigin, registrationSpec(authenticator))
		_, err := VerifyRegistration(cfg, challenge, response)
		wantErr(t, err, ErrChallenge)
	})

	t.Run("empty expected challenge", func(t *testing.T) {
		response := authenticator.registrationResponse(t, challenge, testOrigin, registrationSpec(authenticator))
		_, err := VerifyRegistration(cfg, "", response)
		wantErr(t, err, ErrChallenge)
	})

	t.Run("wrong client data type", func(t *testing.T) {
		spec := registrationSpec(authenticator)
		clientRaw := clientDataRaw(t, clientDataTypeGet, challenge, testOrigin)
		response := makeRegistrationResponse(t, authenticator.credID, clientRaw, newAttestationObject(t, "none", nil, buildAuthData(spec)))
		_, err := VerifyRegistration(cfg, challenge, response)
		wantErr(t, err, ErrClientDataType)
	})

	t.Run("wrong origin", func(t *testing.T) {
		response := authenticator.registrationResponse(t, challenge, "https://evil.example.net", registrationSpec(authenticator))
		_, err := VerifyRegistration(cfg, challenge, response)
		wantErr(t, err, ErrOrigin)
	})

	t.Run("rp id hash mismatch", func(t *testing.T) {
		spec := registrationSpec(authenticator)
		spec.rpID = "evil.example.net"
		response := authenticator.registrationResponse(t, challenge, testOrigin, spec)
		_, err := VerifyRegistration(cfg, challenge, response)
		wantErr(t, err, ErrRPID)
	})

	t.Run("missing user presence", func(t *testing.T) {
		spec := registrationSpec(authenticator)
		spec.flags = flagAttestedCredential
		response := authenticator.registrationResponse(t, challenge, testOrigin, spec)
		_, err := VerifyRegistration(cfg, challenge, response)
		wantErr(t, err, ErrFlags)
	})

	t.Run("missing attested credential data", func(t *testing.T) {
		spec := registrationSpec(authenticator)
		spec.flags = flagUserPresent
		response := authenticator.registrationResponse(t, challenge, testOrigin, spec)
		_, err := VerifyRegistration(cfg, challenge, response)
		wantErr(t, err, ErrFlags)
	})

	t.Run("credential id mismatch", func(t *testing.T) {
		response := authenticator.registrationResponse(t, challenge, testOrigin, registrationSpec(authenticator))
		other := make([]byte, 16)
		if _, err := rand.Read(other); err != nil {
			t.Fatalf("credential ID: %v", err)
		}
		response.ID = b64(other)
		_, err := VerifyRegistration(cfg, challenge, response)
		wantErr(t, err, ErrCredentialID)
	})

	t.Run("malformed attestation object", func(t *testing.T) {
		response := makeRegistrationResponse(t, authenticator.credID, clientDataRaw(t, clientDataTypeCreate, challenge, testOrigin), []byte{0xff, 0xff})
		_, err := VerifyRegistration(cfg, challenge, response)
		wantErr(t, err, ErrAttestation)
	})

	t.Run("no allowed origins", func(t *testing.T) {
		response := authenticator.registrationResponse(t, challenge, testOrigin, registrationSpec(authenticator))
		_, err := VerifyRegistration(RPConfig{RPID: testRPID}, challenge, response)
		wantErr(t, err, ErrConfig)
	})
}

func TestRegistrationRequiresUserVerificationWhenConfigured(t *testing.T) {
	cfg := testConfig()
	cfg.RequireUserVerification = true
	challenge := newChallenge(t)
	authenticator := newTestAuthenticator(t, AlgES256)

	spec := registrationSpec(authenticator)
	spec.flags = flagUserPresent | flagAttestedCredential
	response := authenticator.registrationResponse(t, challenge, testOrigin, spec)
	_, err := VerifyRegistration(cfg, challenge, response)
	wantErr(t, err, ErrFlags)

	spec.flags = flagUserPresent | flagUserVerified | flagAttestedCredential
	response = authenticator.registrationResponse(t, challenge, testOrigin, spec)
	if _, err := VerifyRegistration(cfg, challenge, response); err != nil {
		t.Fatalf("VerifyRegistration with UV: %v", err)
	}
}

func TestRegistrationNormalizesDefaultPort(t *testing.T) {
	cfg := testConfig()
	cfg.AllowedOrigins = []string{"HTTPS://Photos.Example.COM:443/"}
	challenge := newChallenge(t)
	authenticator := newTestAuthenticator(t, AlgES256)
	response := authenticator.registrationResponse(t, challenge, "https://photos.example.com", registrationSpec(authenticator))
	if _, err := VerifyRegistration(cfg, challenge, response); err != nil {
		t.Fatalf("VerifyRegistration: %v", err)
	}
}

func TestRegistrationAcceptsKnownAttestationFormats(t *testing.T) {
	challenge := newChallenge(t)
	authenticator := newTestAuthenticator(t, AlgES256)
	clientRaw := clientDataRaw(t, clientDataTypeCreate, challenge, testOrigin)
	authData := buildAuthData(registrationSpec(authenticator))

	for _, format := range []string{"none", "packed", "apple", "fido-u2f", "android-key"} {
		t.Run(format, func(t *testing.T) {
			statement := map[any]any{}
			if format != "none" {
				statement = map[any]any{"alg": int64(AlgES256), "sig": []byte{0x01, 0x02}}
			}
			response := makeRegistrationResponse(t, authenticator.credID, clientRaw, newAttestationObject(t, format, statement, authData))
			credential, err := VerifyRegistration(testConfig(), challenge, response)
			if err != nil {
				t.Fatalf("VerifyRegistration(%s): %v", format, err)
			}
			if credential.AttestationFormat != format {
				t.Fatalf("format = %q, want %q", credential.AttestationFormat, format)
			}
		})
	}

	t.Run("unknown format", func(t *testing.T) {
		response := makeRegistrationResponse(t, authenticator.credID, clientRaw, newAttestationObject(t, "tpm", map[any]any{"x": []byte{0}}, authData))
		_, err := VerifyRegistration(testConfig(), challenge, response)
		wantErr(t, err, ErrAttestation)
	})

	t.Run("none with a statement", func(t *testing.T) {
		response := makeRegistrationResponse(t, authenticator.credID, clientRaw, newAttestationObject(t, "none", map[any]any{"sig": []byte{0x01}}, authData))
		_, err := VerifyRegistration(testConfig(), challenge, response)
		wantErr(t, err, ErrAttestation)
	})
}

func TestAssertionRejects(t *testing.T) {
	cfg := testConfig()
	authenticator := newTestAuthenticator(t, AlgES256)
	credential := mustRegister(t, authenticator)

	baseSpec := authDataSpec{
		rpID:      testRPID,
		flags:     flagUserPresent | flagUserVerified,
		signCount: 1,
	}

	t.Run("wrong challenge", func(t *testing.T) {
		response := authenticator.assertionResponse(t, newChallenge(t), testOrigin, baseSpec)
		_, err := VerifyAssertion(cfg, newChallenge(t), *credential, response)
		wantErr(t, err, ErrChallenge)
	})

	t.Run("registration client data type", func(t *testing.T) {
		challenge := newChallenge(t)
		clientRaw := clientDataRaw(t, clientDataTypeCreate, challenge, testOrigin)
		authData := buildAuthData(baseSpec)
		response := makeAssertionResponse(t, authenticator.credID, clientRaw, authData, authenticator.signAssertion(clientRaw, authData))
		_, err := VerifyAssertion(cfg, challenge, *credential, response)
		wantErr(t, err, ErrClientDataType)
	})

	t.Run("wrong origin", func(t *testing.T) {
		challenge := newChallenge(t)
		response := authenticator.assertionResponse(t, challenge, "https://evil.example.net", baseSpec)
		_, err := VerifyAssertion(cfg, challenge, *credential, response)
		wantErr(t, err, ErrOrigin)
	})

	t.Run("rp id hash mismatch", func(t *testing.T) {
		challenge := newChallenge(t)
		spec := baseSpec
		spec.rpID = "evil.example.net"
		response := authenticator.assertionResponse(t, challenge, testOrigin, spec)
		_, err := VerifyAssertion(cfg, challenge, *credential, response)
		wantErr(t, err, ErrRPID)
	})

	t.Run("missing user presence", func(t *testing.T) {
		challenge := newChallenge(t)
		spec := baseSpec
		spec.flags = flagUserVerified
		response := authenticator.assertionResponse(t, challenge, testOrigin, spec)
		_, err := VerifyAssertion(cfg, challenge, *credential, response)
		wantErr(t, err, ErrFlags)
	})

	t.Run("tampered signature", func(t *testing.T) {
		challenge := newChallenge(t)
		response := authenticator.assertionResponse(t, challenge, testOrigin, baseSpec)
		signature, err := base64.RawURLEncoding.DecodeString(response.Signature)
		if err != nil {
			t.Fatalf("decode signature: %v", err)
		}
		signature[len(signature)/2] ^= 0xff
		response.Signature = b64(signature)
		_, err = VerifyAssertion(cfg, challenge, *credential, response)
		wantErr(t, err, ErrSignature)
	})

	t.Run("tampered authenticator data", func(t *testing.T) {
		challenge := newChallenge(t)
		clientRaw := clientDataRaw(t, clientDataTypeGet, challenge, testOrigin)
		authData := buildAuthData(baseSpec)
		signature := authenticator.signAssertion(clientRaw, authData)
		tampered := append([]byte(nil), authData...)
		tampered[32] |= flagUserVerified
		tampered[35] = 0x07
		response := makeAssertionResponse(t, authenticator.credID, clientRaw, tampered, signature)
		_, err := VerifyAssertion(cfg, challenge, *credential, response)
		wantErr(t, err, ErrSignature)
	})

	t.Run("credential id mismatch", func(t *testing.T) {
		challenge := newChallenge(t)
		response := authenticator.assertionResponse(t, challenge, testOrigin, baseSpec)
		other := make([]byte, 16)
		if _, err := rand.Read(other); err != nil {
			t.Fatalf("credential ID: %v", err)
		}
		response.ID = b64(other)
		_, err := VerifyAssertion(cfg, challenge, *credential, response)
		wantErr(t, err, ErrCredentialID)
	})

	t.Run("truncated authenticator data", func(t *testing.T) {
		challenge := newChallenge(t)
		response := authenticator.assertionResponse(t, challenge, testOrigin, baseSpec)
		response.AuthenticatorData = b64(make([]byte, 12))
		_, err := VerifyAssertion(cfg, challenge, *credential, response)
		wantErr(t, err, ErrMalformed)
	})

	t.Run("credential without a public key", func(t *testing.T) {
		challenge := newChallenge(t)
		response := authenticator.assertionResponse(t, challenge, testOrigin, baseSpec)
		_, err := VerifyAssertion(cfg, challenge, Credential{ID: authenticator.credID}, response)
		wantErr(t, err, ErrPublicKey)
	})
}

func TestAssertionSignCount(t *testing.T) {
	cfg := testConfig()
	authenticator := newTestAuthenticator(t, AlgES256)
	credential := mustRegister(t, authenticator)
	credential.SignCount = 5

	spec := authDataSpec{rpID: testRPID, flags: flagUserPresent, signCount: 4}
	challenge := newChallenge(t)
	_, err := VerifyAssertion(cfg, challenge, *credential, authenticator.assertionResponse(t, challenge, testOrigin, spec))
	wantErr(t, err, ErrSignCount)

	spec.signCount = 5
	challenge = newChallenge(t)
	_, err = VerifyAssertion(cfg, challenge, *credential, authenticator.assertionResponse(t, challenge, testOrigin, spec))
	wantErr(t, err, ErrSignCount)

	spec.signCount = 0
	challenge = newChallenge(t)
	_, err = VerifyAssertion(cfg, challenge, *credential, authenticator.assertionResponse(t, challenge, testOrigin, spec))
	wantErr(t, err, ErrSignCount)

	spec.signCount = 6
	challenge = newChallenge(t)
	count, err := VerifyAssertion(cfg, challenge, *credential, authenticator.assertionResponse(t, challenge, testOrigin, spec))
	if err != nil {
		t.Fatalf("VerifyAssertion(6): %v", err)
	}
	if count != 6 {
		t.Fatalf("sign count = %d, want 6", count)
	}
}

func TestAssertionAllowsSyncedPasskeyZeroCounter(t *testing.T) {
	cfg := testConfig()
	authenticator := newTestAuthenticator(t, AlgES256)
	credential := mustRegister(t, authenticator)
	credential.BackupEligible = true
	credential.BackupState = true
	credential.SignCount = 0

	spec := authDataSpec{rpID: testRPID, flags: flagUserPresent | flagUserVerified | flagBackupEligible | flagBackupState, signCount: 0}
	for i := 0; i < 3; i++ {
		challenge := newChallenge(t)
		count, err := VerifyAssertion(cfg, challenge, *credential, authenticator.assertionResponse(t, challenge, testOrigin, spec))
		if err != nil {
			t.Fatalf("VerifyAssertion(0 -> 0, attempt %d): %v", i, err)
		}
		if count != 0 {
			t.Fatalf("sign count = %d, want 0", count)
		}
	}
}

func TestAssertionFirstUseAdvancesFromZero(t *testing.T) {
	cfg := testConfig()
	authenticator := newTestAuthenticator(t, AlgES256)
	credential := mustRegister(t, authenticator)

	spec := authDataSpec{rpID: testRPID, flags: flagUserPresent, signCount: 9}
	challenge := newChallenge(t)
	count, err := VerifyAssertion(cfg, challenge, *credential, authenticator.assertionResponse(t, challenge, testOrigin, spec))
	if err != nil {
		t.Fatalf("VerifyAssertion(0 -> 9): %v", err)
	}
	if count != 9 {
		t.Fatalf("sign count = %d, want 9", count)
	}
}

func TestChallengeStoreIssueAndConsumeOnce(t *testing.T) {
	store := NewChallengeStore()
	challenge, err := store.Issue("user-1", ChallengeKindRegistration)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if len(challenge) != 43 {
		t.Fatalf("challenge is %d characters, want 43", len(challenge))
	}
	raw, err := base64.RawURLEncoding.DecodeString(challenge)
	if err != nil {
		t.Fatalf("challenge is not base64url: %v", err)
	}
	if len(raw) != challengeBytes {
		t.Fatalf("challenge is %d bytes, want %d", len(raw), challengeBytes)
	}
	if strings.ContainsAny(challenge, "+/=") {
		t.Fatalf("challenge %q is not URL-safe and unpadded", challenge)
	}

	record, ok := store.Consume(challenge, ChallengeKindRegistration)
	if !ok {
		t.Fatalf("Consume rejected a live challenge")
	}
	if record.UserID != "user-1" || record.Kind != ChallengeKindRegistration {
		t.Fatalf("record = %+v, want user-1/registration", record)
	}
	if _, ok := store.Consume(challenge, ChallengeKindRegistration); ok {
		t.Fatalf("Consume accepted a replayed challenge")
	}
	if store.Len() != 0 {
		t.Fatalf("store holds %d entries after consumption", store.Len())
	}
}

func TestChallengeStoreRejectsKindMismatch(t *testing.T) {
	store := NewChallengeStore()
	challenge, err := store.Issue("user-1", ChallengeKindRegistration)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if _, ok := store.Consume(challenge, ChallengeKindAuthentication); ok {
		t.Fatalf("Consume accepted a registration challenge as authentication")
	}
	if _, ok := store.Consume(challenge, ChallengeKindRegistration); ok {
		t.Fatalf("a kind mismatch left the challenge reusable")
	}
}

func TestChallengeStoreRejectsUnknownAndEmpty(t *testing.T) {
	store := NewChallengeStore()
	if _, ok := store.Consume("never-issued", ChallengeKindRegistration); ok {
		t.Fatalf("Consume accepted an unknown challenge")
	}
	if _, ok := store.Consume("", ChallengeKindRegistration); ok {
		t.Fatalf("Consume accepted an empty challenge")
	}
}

func TestChallengeStoreExpires(t *testing.T) {
	clock := newFakeClock()
	store := NewChallengeStoreWithClock(clock.now)

	challenge, err := store.Issue("user-1", ChallengeKindRegistration)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	clock.advance(defaultChallengeTTL - time.Second)
	if _, ok := store.Consume(challenge, ChallengeKindRegistration); !ok {
		t.Fatalf("Consume rejected a challenge inside its TTL")
	}

	challenge, err = store.Issue("user-1", ChallengeKindRegistration)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	clock.advance(defaultChallengeTTL)
	if _, ok := store.Consume(challenge, ChallengeKindRegistration); ok {
		t.Fatalf("Consume accepted an expired challenge")
	}
	if store.Len() != 0 {
		t.Fatalf("store holds %d entries after expiry", store.Len())
	}
}

func TestChallengeStoreEvictsOldestAtCap(t *testing.T) {
	clock := newFakeClock()
	store := NewChallengeStoreWithClock(clock.now)
	store.MaxEntries = 8

	var issued []string
	for i := 0; i < 20; i++ {
		challenge, err := store.Issue(fmt.Sprintf("user-%d", i), ChallengeKindRegistration)
		if err != nil {
			t.Fatalf("Issue: %v", err)
		}
		issued = append(issued, challenge)
	}
	if store.Len() != 8 {
		t.Fatalf("store holds %d entries, want the cap of 8", store.Len())
	}
	for _, challenge := range issued[:12] {
		if _, ok := store.Consume(challenge, ChallengeKindRegistration); ok {
			t.Fatalf("the oldest challenge survived the cap")
		}
	}
	for _, challenge := range issued[12:] {
		if _, ok := store.Consume(challenge, ChallengeKindRegistration); !ok {
			t.Fatalf("the newest challenges were evicted")
		}
	}
}

func TestChallengeStoreDefaultCapHolds(t *testing.T) {
	store := NewChallengeStore()
	for i := 0; i < defaultChallengeMaxEntries+50; i++ {
		if _, err := store.Issue("user-1", ChallengeKindAuthentication); err != nil {
			t.Fatalf("Issue: %v", err)
		}
	}
	if store.Len() > defaultChallengeMaxEntries {
		t.Fatalf("store holds %d entries, cap is %d", store.Len(), defaultChallengeMaxEntries)
	}
}

func TestChallengeStoreIssuesDistinctChallenges(t *testing.T) {
	store := NewChallengeStore()
	seen := make(map[string]bool)
	for i := 0; i < 64; i++ {
		challenge, err := store.Issue("user-1", ChallengeKindAuthentication)
		if err != nil {
			t.Fatalf("Issue: %v", err)
		}
		if seen[challenge] {
			t.Fatalf("challenge repeated: %q", challenge)
		}
		seen[challenge] = true
	}
}

func TestChallengeStoreSurvivesExpiredFlood(t *testing.T) {
	clock := newFakeClock()
	store := NewChallengeStoreWithClock(clock.now)
	store.MaxEntries = 4

	for round := 0; round < 5; round++ {
		for i := 0; i < 10; i++ {
			if _, err := store.Issue("user-1", ChallengeKindRegistration); err != nil {
				t.Fatalf("Issue: %v", err)
			}
		}
		clock.advance(defaultChallengeTTL + time.Second)
	}
	if _, err := store.Issue("user-1", ChallengeKindRegistration); err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if store.Len() != 1 {
		t.Fatalf("store holds %d entries, want 1 after expiry swept everything", store.Len())
	}
}

func TestRPIDFromURL(t *testing.T) {
	cases := []struct {
		name     string
		public   string
		fallback string
		want     string
	}{
		{"public URL", "https://photos.example.com", "", "photos.example.com"},
		{"public URL with port and path", "https://photos.example.com:8443/albums/1", "", "photos.example.com"},
		{"bare host and port", "photos.example.com:2283", "", "photos.example.com"},
		{"public URL wins over fallback", "https://photos.example.com", "other.example.net", "photos.example.com"},
		{"fallback when public is empty", "", "Photos.Example.COM:2283", "photos.example.com"},
		{"IP literal", "http://203.0.113.5:2283", "", "203.0.113.5"},
		{"IPv6 literal", "[::1]:2283", "", "::1"},
		{"trailing dot", "https://photos.example.com.", "", "photos.example.com"},
		{"nothing", "", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RPIDFromURL(tc.public, tc.fallback); got != tc.want {
				t.Fatalf("RPIDFromURL(%q, %q) = %q, want %q", tc.public, tc.fallback, got, tc.want)
			}
		})
	}
}

func TestParseCOSEKeyRejectsInvalidKeys(t *testing.T) {
	es := newTestAuthenticator(t, AlgES256)
	var ecX, ecY []byte
	key, err := ParseCOSEKey(es.cose)
	if err != nil {
		t.Fatalf("ParseCOSEKey(ES256): %v", err)
	}
	ecX = key.ecKey.X.FillBytes(make([]byte, 32))
	ecY = key.ecKey.Y.FillBytes(make([]byte, 32))

	smallRSA, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}

	cases := []struct {
		name string
		raw  []byte
		want error
	}{
		{"empty", nil, ErrPublicKey},
		{"not a map", cborEncode(int64(1)), ErrPublicKey},
		{"garbage", []byte{0xff}, ErrPublicKey},
		{
			"missing alg",
			cborEncode(map[any]any{int64(1): int64(2), int64(-1): int64(1), int64(-2): ecX, int64(-3): ecY}),
			ErrPublicKey,
		},
		{
			"EC2 with RSA algorithm",
			cborEncode(map[any]any{int64(1): int64(2), int64(3): int64(AlgRS256), int64(-1): int64(1), int64(-2): ecX, int64(-3): ecY}),
			ErrUnsupportedAlgorithm,
		},
		{
			"EC2 point off the curve",
			cborEncode(map[any]any{int64(1): int64(2), int64(3): int64(AlgES256), int64(-1): int64(1), int64(-2): big.NewInt(1).FillBytes(make([]byte, 32)), int64(-3): big.NewInt(1).FillBytes(make([]byte, 32))}),
			ErrPublicKey,
		},
		{
			"EC2 short coordinate",
			cborEncode(map[any]any{int64(1): int64(2), int64(3): int64(AlgES256), int64(-1): int64(1), int64(-2): ecX[1:], int64(-3): ecY}),
			ErrPublicKey,
		},
		{
			"unsupported key type",
			cborEncode(map[any]any{int64(1): int64(4), int64(3): int64(AlgES256)}),
			ErrUnsupportedAlgorithm,
		},
		{
			"RSA modulus below 2048 bits",
			cborEncode(map[any]any{int64(1): int64(3), int64(3): int64(AlgRS256), int64(-1): smallRSA.N.Bytes(), int64(-2): big.NewInt(int64(smallRSA.E)).Bytes()}),
			ErrPublicKey,
		},
		{
			"RSA modulus above the ceiling",
			cborEncode(map[any]any{int64(1): int64(3), int64(3): int64(AlgRS256), int64(-1): new(big.Int).Lsh(big.NewInt(1), maxRSABits).Bytes(), int64(-2): []byte{0x01, 0x00, 0x01}}),
			ErrPublicKey,
		},
		{
			"RSA even exponent",
			cborEncode(map[any]any{int64(1): int64(3), int64(3): int64(AlgRS256), int64(-1): mustRSAKey(t).N.Bytes(), int64(-2): []byte{0x02, 0x00}}),
			ErrPublicKey,
		},
		{
			"RSA missing exponent",
			cborEncode(map[any]any{int64(1): int64(3), int64(3): int64(AlgRS256), int64(-1): mustRSAKey(t).N.Bytes()}),
			ErrPublicKey,
		},
		{
			"OKP with P-256 curve",
			cborEncode(map[any]any{int64(1): int64(1), int64(3): int64(AlgEdDSA), int64(-1): int64(1), int64(-2): make([]byte, 32)}),
			ErrUnsupportedAlgorithm,
		},
		{
			"OKP short key",
			cborEncode(map[any]any{int64(1): int64(1), int64(3): int64(AlgEdDSA), int64(-1): int64(6), int64(-2): make([]byte, 31)}),
			ErrPublicKey,
		},
		{
			"OKP key of the wrong type",
			cborEncode(map[any]any{int64(1): int64(1), int64(3): int64(AlgEdDSA), int64(-1): int64(6), int64(-2): "not bytes"}),
			ErrPublicKey,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCOSEKey(tc.raw); !errors.Is(err, tc.want) {
				t.Fatalf("ParseCOSEKey error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestParseCOSEKeyAcceptsAllSupportedAlgorithms(t *testing.T) {
	for _, alg := range []int64{AlgES256, AlgRS256, AlgEdDSA} {
		authenticator := newTestAuthenticator(t, alg)
		key, err := ParseCOSEKey(authenticator.cose)
		if err != nil {
			t.Fatalf("ParseCOSEKey(alg %d): %v", alg, err)
		}
		if key.Alg != alg {
			t.Fatalf("alg = %d, want %d", key.Alg, alg)
		}
		if !bytes.Equal(key.Raw, authenticator.cose) {
			t.Fatalf("raw COSE bytes were not preserved")
		}
		message := []byte("signed message")
		if err := key.Verify(message, authenticator.sign(message)); err != nil {
			t.Fatalf("Verify(alg %d): %v", alg, err)
		}
		if err := key.Verify(message, []byte{0x01, 0x02, 0x03}); err == nil {
			t.Fatalf("Verify accepted a bogus signature for alg %d", alg)
		}
	}
}

func TestVerifyRejectsEmptySignature(t *testing.T) {
	authenticator := newTestAuthenticator(t, AlgES256)
	key, err := ParseCOSEKey(authenticator.cose)
	if err != nil {
		t.Fatalf("ParseCOSEKey: %v", err)
	}
	wantErr(t, key.Verify([]byte("message"), nil), ErrSignature)
}

func TestCOSEKeyVerifyRejectsAlgorithmMismatch(t *testing.T) {
	authenticator := newTestAuthenticator(t, AlgES256)
	key, err := ParseCOSEKey(authenticator.cose)
	if err != nil {
		t.Fatalf("ParseCOSEKey: %v", err)
	}
	key.Alg = AlgEdDSA
	wantErr(t, key.Verify([]byte("message"), []byte{0x01}), ErrPublicKey)

	key.Alg = 4321
	wantErr(t, key.Verify([]byte("message"), []byte{0x01}), ErrUnsupportedAlgorithm)
}

func TestDecodeOneReturnsTheRemainder(t *testing.T) {
	cose := []byte{0xa1, 0x01, 0x02}
	input := append(append([]byte(nil), cose...), 0x00, 0x01)

	value, rest, err := DecodeOne(input)
	if err != nil {
		t.Fatalf("DecodeOne: %v", err)
	}
	if !reflect.DeepEqual(value, map[any]any{uint64(1): uint64(2)}) {
		t.Fatalf("value = %#v", value)
	}
	if !bytes.Equal(rest, []byte{0x00, 0x01}) {
		t.Fatalf("rest = %x, want 0001", rest)
	}
	if _, err := Decode(input); !errors.Is(err, ErrCBORTrailing) {
		t.Fatalf("Decode error = %v, want ErrCBORTrailing", err)
	}
}

func TestCBORDecodesScalars(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want any
	}{
		{"uint 0", []byte{0x00}, uint64(0)},
		{"uint 23", []byte{0x17}, uint64(23)},
		{"uint 24", []byte{0x18, 0x18}, uint64(24)},
		{"uint 65536", []byte{0x1a, 0x00, 0x01, 0x00, 0x00}, uint64(65536)},
		{"negative one", []byte{0x20}, int64(-1)},
		{"negative hundred", []byte{0x38, 0x63}, int64(-100)},
		{"byte string", []byte{0x43, 0x01, 0x02, 0x03}, []byte{0x01, 0x02, 0x03}},
		{"empty byte string", []byte{0x40}, []byte{}},
		{"text", []byte{0x63, 'a', 'b', 'c'}, "abc"},
		{"array", []byte{0x83, 0x01, 0x02, 0x03}, []any{uint64(1), uint64(2), uint64(3)}},
		{"map", []byte{0xa1, 0x61, 'a', 0x01}, map[any]any{"a": uint64(1)}},
		{"true", []byte{0xf5}, true},
		{"false", []byte{0xf4}, false},
		{"null", []byte{0xf6}, nil},
		{"undefined", []byte{0xf7}, SimpleValue(23)},
		{"tagged value", []byte{0xc0, 0x61, 'a'}, "a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Decode(tc.in)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Decode = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestCBORRejectsHostileInput(t *testing.T) {
	deep := bytes.Repeat([]byte{0x81}, maxCBORDepth+2)
	deep = append(deep, 0x00)

	wide := make([]byte, 0, 1+maxCBORItems*2)
	wide = append(wide, 0x99)
	wide = append(wide, 0x04, 0x00) // an array header claiming 1024 items
	wide = append(wide, 0x00)

	cases := []struct {
		name string
		in   []byte
		want error
	}{
		{"empty", nil, ErrCBORTruncated},
		{"oversized buffer", make([]byte, maxCBORInput+1), ErrCBORTooLarge},
		{"deeply nested arrays", deep, ErrCBORDepth},
		{"array header above the item cap", []byte{0x9a, 0x00, 0x00, 0x10, 0x00}, ErrCBORItems},
		{"map header above the item cap", []byte{0xba, 0x00, 0x00, 0x10, 0x00}, ErrCBORItems},
		{"array claiming more items than it holds", wide, ErrCBORTruncated},
		{"byte string longer than the buffer", []byte{0x5b, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00}, ErrCBORTruncated},
		{"text string longer than the buffer", []byte{0x7a, 0xff, 0xff, 0xff, 0xff}, ErrCBORTruncated},
		{"indefinite byte string", []byte{0x5f, 0x41, 0x00, 0xff}, ErrCBORIndefinite},
		{"indefinite text string", []byte{0x7f, 0x61, 'a', 0xff}, ErrCBORIndefinite},
		{"indefinite array", []byte{0x9f, 0x00, 0xff}, ErrCBORIndefinite},
		{"indefinite map", []byte{0xbf, 0x01, 0x02, 0xff}, ErrCBORIndefinite},
		{"trailing bytes", []byte{0x01, 0x02}, ErrCBORTrailing},
		{"float", []byte{0xfb, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}, ErrCBORType},
		{"reserved additional information", []byte{0x1c}, ErrCBORType},
		{"byte string map key", []byte{0xa1, 0x41, 0x01, 0x01}, ErrCBORKey},
		{"array map key", []byte{0xa1, 0x80, 0x01}, ErrCBORKey},
		{"duplicate map key", []byte{0xa2, 0x01, 0x01, 0x01, 0x02}, ErrCBORDuplicateKey},
		{"truncated map value", []byte{0xa1, 0x01}, ErrCBORTruncated},
		{"truncated array element", []byte{0x82, 0x01}, ErrCBORTruncated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Decode(tc.in)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Decode error = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestVerifierNeverPanics mutates every byte of a valid registration payload with
// every byte value that changes a CBOR or flag interpretation, then truncates it
// everywhere. A hostile body may be rejected; it may not crash the process.
func TestVerifierNeverPanics(t *testing.T) {
	authenticator := newTestAuthenticator(t, AlgES256)
	challenge := newChallenge(t)
	clientRaw := clientDataRaw(t, clientDataTypeCreate, challenge, testOrigin)
	attObj := newAttestationObject(t, "none", nil, buildAuthData(registrationSpec(authenticator)))
	if _, err := VerifyRegistration(testConfig(), challenge, makeRegistrationResponse(t, authenticator.credID, clientRaw, attObj)); err != nil {
		t.Fatalf("the unmutated fixture does not verify: %v", err)
	}

	mutations := []byte{0x00, 0x01, 0x1b, 0x1f, 0x3f, 0x5b, 0x5f, 0x7f, 0x81, 0x9b, 0x9f, 0xbf, 0xdb, 0xdf, 0xf4, 0xff}
	guard := func(what string, run func()) {
		t.Helper()
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panic on %s: %v", what, r)
			}
		}()
		run()
	}

	for i := 0; i < len(attObj); i++ {
		for _, mutation := range mutations {
			mutated := append([]byte(nil), attObj...)
			mutated[i] = mutation
			offset, value := i, mutation
			guard(fmt.Sprintf("mutation %d=0x%02x", offset, value), func() {
				_, _ = VerifyRegistration(testConfig(), challenge, makeRegistrationResponse(t, authenticator.credID, clientRaw, mutated))
				_, _ = Decode(mutated)
				_, _ = ParseCOSEKey(mutated)
			})
		}
	}

	for i := 0; i <= len(attObj); i++ {
		length := i
		guard(fmt.Sprintf("truncation %d", length), func() {
			_, _ = VerifyRegistration(testConfig(), challenge, makeRegistrationResponse(t, authenticator.credID, clientRaw, attObj[:length]))
			_, _ = Decode(attObj[:length])
		})
	}

	for i := 0; i < len(clientRaw); i++ {
		mutated := append([]byte(nil), clientRaw...)
		mutated[i] = 0xff
		offset := i
		guard(fmt.Sprintf("client data mutation %d", offset), func() {
			_, _ = VerifyRegistration(testConfig(), challenge, makeRegistrationResponse(t, authenticator.credID, mutated, attObj))
		})
	}
}

func TestVerifierRejectsEmptyResponses(t *testing.T) {
	authenticator := newTestAuthenticator(t, AlgES256)
	credential := mustRegister(t, authenticator)
	challenge := newChallenge(t)

	if _, err := VerifyRegistration(testConfig(), challenge, RegistrationResponse{}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("empty registration error = %v, want ErrMalformed", err)
	}
	if _, err := VerifyAssertion(testConfig(), challenge, *credential, AssertionResponse{}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("empty assertion error = %v, want ErrMalformed", err)
	}
}

// cborEncode is the test-side encoder: just enough CBOR to build the payloads a
// browser and an authenticator would send.
func cborEncode(value any) []byte {
	out, err := cborEncodeValue(value)
	if err != nil {
		panic(err)
	}
	return out
}

func cborEncodeValue(value any) ([]byte, error) {
	switch v := value.(type) {
	case nil:
		return []byte{0xf6}, nil
	case bool:
		if v {
			return []byte{0xf5}, nil
		}
		return []byte{0xf4}, nil
	case int:
		return cborEncodeValue(int64(v))
	case int64:
		if v >= 0 {
			return cborHead(0, uint64(v)), nil
		}
		return cborHead(1, uint64(-1-v)), nil
	case uint64:
		return cborHead(0, v), nil
	case []byte:
		return append(cborHead(2, uint64(len(v))), v...), nil
	case string:
		return append(cborHead(3, uint64(len(v))), v...), nil
	case []any:
		out := cborHead(4, uint64(len(v)))
		for _, item := range v {
			encoded, err := cborEncodeValue(item)
			if err != nil {
				return nil, err
			}
			out = append(out, encoded...)
		}
		return out, nil
	case map[any]any:
		out := cborHead(5, uint64(len(v)))
		for key, item := range v {
			encodedKey, err := cborEncodeValue(key)
			if err != nil {
				return nil, err
			}
			encodedValue, err := cborEncodeValue(item)
			if err != nil {
				return nil, err
			}
			out = append(out, encodedKey...)
			out = append(out, encodedValue...)
		}
		return out, nil
	}
	return nil, fmt.Errorf("cborEncodeValue: unsupported type %T", value)
}

func cborHead(major byte, value uint64) []byte {
	switch {
	case value < 24:
		return []byte{major<<5 | byte(value)}
	case value <= 0xff:
		return []byte{major<<5 | 24, byte(value)}
	case value <= 0xffff:
		return []byte{major<<5 | 25, byte(value >> 8), byte(value)}
	case value <= 0xffffffff:
		return []byte{major<<5 | 26, byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)}
	}
	out := make([]byte, 9)
	out[0] = major<<5 | 27
	binary.BigEndian.PutUint64(out[1:], value)
	return out
}

// fakeClock is an injectable time source so TTL tests do not sleep.
type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{at: time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) advance(delta time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(delta)
}

// mustRSAKey returns a 2048-bit RSA key for fixtures that only need a modulus.
func mustRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	return key
}
