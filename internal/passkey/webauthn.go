package passkey

import (
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"strings"
)

// COSE algorithm identifiers this package verifies.
const (
	AlgES256 int64 = -7   // ECDSA over P-256 with SHA-256
	AlgRS256 int64 = -257 // RSASSA-PKCS1-v1_5 with SHA-256
	AlgEdDSA int64 = -8   // Ed25519
)

// COSE key types and curves.
const (
	coseKtyOKP int64 = 1
	coseKtyEC2 int64 = 2
	coseKtyRSA int64 = 3

	coseCurveP256    int64 = 1
	coseCurveEd25519 int64 = 6

	// minRSABits is NIST's floor for RSA keys and RFC 8230's for COSE RSA.
	minRSABits = 2048
	// maxRSABits caps the modulus: verification is a modexp, so an unbounded
	// modulus would let one registration buy an expensive verification forever.
	maxRSABits = 8192
	// maxRSAPublicExponent keeps a hostile e from making modexp expensive.
	maxRSAPublicExponent = 1<<31 - 1
)

// Authenticator data layout and flag bits, WebAuthn Level 2 §6.1.
const (
	minAuthDataLen = 37

	flagUserPresent         byte = 0x01
	flagUserVerified        byte = 0x04
	flagBackupEligible      byte = 0x08
	flagBackupState         byte = 0x10
	flagAttestedCredential  byte = 0x40
	flagExtensionData       byte = 0x80
	maxCredentialIDLen           = 1023
	authDataAAGUIDLen            = 16
	authDataCredIDLenOffset      = 16
)

// Client data types, WebAuthn Level 2 §5.8.1.
const (
	clientDataTypeCreate = "webauthn.create"
	clientDataTypeGet    = "webauthn.get"
)

// attestationFormats are the attestation statement formats whose authData this
// package trusts in self-attested mode. The statement itself is not verified:
// consumer passkey servers request attestation "none" and bind the credential
// from authData, so an attestation CA chain would add a network dependency
// without adding a security decision this server makes.
var attestationFormats = map[string]bool{
	"none":        true,
	"packed":      true,
	"apple":       true,
	"fido-u2f":    true,
	"android-key": true,
}

// knownTransports are the transport hints WebAuthn defines, plus the legacy
// name for hybrid.
var knownTransports = map[string]bool{
	"usb":        true,
	"nfc":        true,
	"ble":        true,
	"smart-card": true,
	"hybrid":     true,
	"internal":   true,
	"cable":      true,
}

// Verification errors. Every failure mode worth distinguishing has its own
// sentinel so callers can map them to a status code without string matching.
var (
	ErrConfig               = errors.New("passkey: relying-party configuration is invalid")
	ErrMalformed            = errors.New("passkey: response is malformed")
	ErrClientDataType       = errors.New("passkey: client data type is wrong")
	ErrChallenge            = errors.New("passkey: challenge does not match")
	ErrOrigin               = errors.New("passkey: origin is not allowed")
	ErrRPID                 = errors.New("passkey: RP ID hash does not match")
	ErrFlags                = errors.New("passkey: authenticator flags are incomplete")
	ErrAttestation          = errors.New("passkey: attestation object is not acceptable")
	ErrPublicKey            = errors.New("passkey: public key is invalid")
	ErrUnsupportedAlgorithm = errors.New("passkey: algorithm is not supported")
	ErrSignature            = errors.New("passkey: signature does not verify")
	ErrSignCount            = errors.New("passkey: sign counter did not advance")
	ErrCredentialID         = errors.New("passkey: credential ID does not match")
)

// RPConfig is the relying party the server presents to authenticators.
type RPConfig struct {
	// RPID is the effective domain of the origin, a bare lowercase hostname.
	RPID string
	// RPName is the human-readable name shown in authenticator prompts.
	RPName string
	// AllowedOrigins are the full origins that may create or use credentials.
	AllowedOrigins []string
	// RequireUserVerification rejects authenticators that set UP but not UV.
	RequireUserVerification bool
}

// Credential is the durable record of one registered passkey.
type Credential struct {
	// ID is the raw credential ID, the handle an assertion names.
	ID []byte
	// PublicKeyCOSE is the credential public key exactly as the authenticator
	// encoded it, so a store can keep it verbatim and re-parse it later.
	PublicKeyCOSE []byte
	// AAGUID identifies the authenticator model.
	AAGUID []byte
	// SignCount is the signature counter observed at registration.
	SignCount uint32
	// BackupEligible and BackupState mirror the BE and BS authenticator flags,
	// which is how a synced passkey differs from a device-bound one.
	BackupEligible bool
	BackupState    bool
	// UserVerified reports whether the authenticator proved a user gesture that
	// verified the user, not merely a presence touch.
	UserVerified bool
	// Transports are the client's transport hints, filtered to known values.
	Transports []string
	// AttestationFormat is the format string from the attestation object.
	AttestationFormat string
}

// RegistrationResponse is what the browser sends after a create() ceremony, with
// the binary members base64url encoded as WebAuthn's JSON form does.
type RegistrationResponse struct {
	// ID is the credential ID as base64url; when set it must match authData.
	ID string
	// ClientDataJSON is the base64url clientDataJSON.
	ClientDataJSON string
	// AttestationObject is the base64url attestationObject.
	AttestationObject string
	// Transports are the client's transport hints, if it sent any.
	Transports []string
}

// AssertionResponse is what the browser sends after a get() ceremony.
type AssertionResponse struct {
	// ID is the credential ID as base64url; when set it must match cred.ID.
	ID string
	// ClientDataJSON is the base64url clientDataJSON.
	ClientDataJSON string
	// AuthenticatorData is the base64url authenticatorData.
	AuthenticatorData string
	// Signature is the base64url signature over authData||sha256(clientDataJSON).
	Signature string
	// UserHandle is the base64url user handle, empty for a discoverable choice
	// the server cannot attribute.
	UserHandle string
}

// VerifyRegistration checks a create() ceremony end to end and returns the
// credential to persist. The attestation statement is not verified; the
// credential public key, the RP ID hash, the flags and the client data are.
func VerifyRegistration(cfg RPConfig, expectedChallenge string, resp RegistrationResponse) (*Credential, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if expectedChallenge == "" {
		return nil, fmt.Errorf("%w: no challenge was issued", ErrChallenge)
	}

	clientRaw, err := decodeBase64URL("clientDataJSON", resp.ClientDataJSON)
	if err != nil {
		return nil, err
	}
	clientData, err := parseClientData(clientRaw)
	if err != nil {
		return nil, err
	}
	if err := checkClientData(cfg, expectedChallenge, clientData, clientDataTypeCreate); err != nil {
		return nil, err
	}

	attRaw, err := decodeBase64URL("attestationObject", resp.AttestationObject)
	if err != nil {
		return nil, err
	}
	attestation, err := parseAttestationObject(attRaw)
	if err != nil {
		return nil, err
	}

	auth, err := parseAuthenticatorData(attestation.authData)
	if err != nil {
		return nil, err
	}
	if err := checkRPIDHash(cfg.RPID, auth.rpIDHash); err != nil {
		return nil, err
	}
	if auth.flags&flagUserPresent == 0 {
		return nil, fmt.Errorf("%w: user presence is not asserted", ErrFlags)
	}
	if cfg.RequireUserVerification && auth.flags&flagUserVerified == 0 {
		return nil, fmt.Errorf("%w: user verification is not asserted", ErrFlags)
	}
	if auth.flags&flagAttestedCredential == 0 {
		return nil, fmt.Errorf("%w: no attested credential data", ErrFlags)
	}
	if len(auth.credentialPublicKey) == 0 {
		return nil, fmt.Errorf("%w: no credential public key", ErrFlags)
	}
	// Parsing here, not only at assertion time, so a registration cannot store a
	// key that will never verify.
	if _, err := ParseCOSEKey(auth.credentialPublicKey); err != nil {
		return nil, err
	}

	credentialID := append([]byte(nil), auth.credentialID...)
	if resp.ID != "" {
		claimed, err := decodeBase64URL("id", resp.ID)
		if err != nil {
			return nil, err
		}
		if !equalConstantTime(claimed, credentialID) {
			return nil, ErrCredentialID
		}
	}

	return &Credential{
		ID:                credentialID,
		PublicKeyCOSE:     append([]byte(nil), auth.credentialPublicKey...),
		AAGUID:            append([]byte(nil), auth.aaguid...),
		SignCount:         auth.signCount,
		BackupEligible:    auth.flags&flagBackupEligible != 0,
		BackupState:       auth.flags&flagBackupState != 0,
		UserVerified:      auth.flags&flagUserVerified != 0,
		Transports:        normalizeTransports(resp.Transports),
		AttestationFormat: attestation.format,
	}, nil
}

// VerifyAssertion checks a get() ceremony and returns the sign counter the store
// should persist.
func VerifyAssertion(cfg RPConfig, expectedChallenge string, cred Credential, resp AssertionResponse) (uint32, error) {
	if err := cfg.validate(); err != nil {
		return 0, err
	}
	if expectedChallenge == "" {
		return 0, fmt.Errorf("%w: no challenge was issued", ErrChallenge)
	}
	if len(cred.PublicKeyCOSE) == 0 {
		return 0, fmt.Errorf("%w: credential has no public key", ErrPublicKey)
	}

	clientRaw, err := decodeBase64URL("clientDataJSON", resp.ClientDataJSON)
	if err != nil {
		return 0, err
	}
	clientData, err := parseClientData(clientRaw)
	if err != nil {
		return 0, err
	}
	if err := checkClientData(cfg, expectedChallenge, clientData, clientDataTypeGet); err != nil {
		return 0, err
	}

	if resp.ID != "" {
		claimed, err := decodeBase64URL("id", resp.ID)
		if err != nil {
			return 0, err
		}
		if !equalConstantTime(claimed, cred.ID) {
			return 0, ErrCredentialID
		}
	}

	authRaw, err := decodeBase64URL("authenticatorData", resp.AuthenticatorData)
	if err != nil {
		return 0, err
	}
	auth, err := parseAuthenticatorData(authRaw)
	if err != nil {
		return 0, err
	}
	if err := checkRPIDHash(cfg.RPID, auth.rpIDHash); err != nil {
		return 0, err
	}
	if auth.flags&flagUserPresent == 0 {
		return 0, fmt.Errorf("%w: user presence is not asserted", ErrFlags)
	}
	if cfg.RequireUserVerification && auth.flags&flagUserVerified == 0 {
		return 0, fmt.Errorf("%w: user verification is not asserted", ErrFlags)
	}

	signature, err := decodeBase64URL("signature", resp.Signature)
	if err != nil {
		return 0, err
	}
	key, err := ParseCOSEKey(cred.PublicKeyCOSE)
	if err != nil {
		return 0, err
	}
	clientDigest := sha256.Sum256(clientRaw)
	signed := make([]byte, 0, len(authRaw)+len(clientDigest))
	signed = append(signed, authRaw...)
	signed = append(signed, clientDigest[:]...)
	if err := key.Verify(signed, signature); err != nil {
		return 0, err
	}

	// A synced passkey reports 0 forever; WebAuthn Level 2 §7.2 allows 0 -> 0 and
	// requires a strictly increasing counter everywhere else.
	if cred.SignCount > 0 || auth.signCount > 0 {
		if auth.signCount <= cred.SignCount {
			return 0, fmt.Errorf("%w: %d after %d", ErrSignCount, auth.signCount, cred.SignCount)
		}
	}
	return auth.signCount, nil
}

// COSEKey is a parsed credential public key. Raw keeps the exact bytes the
// authenticator sent so a store can persist them verbatim.
type COSEKey struct {
	Raw []byte
	Kty int64
	Alg int64
	Crv int64

	ecKey  *ecdsa.PublicKey
	rsaKey *rsa.PublicKey
	edKey  ed25519.PublicKey
}

// ParseCOSEKey parses a COSE_Key map (RFC 8152) for ES256, RS256 or EdDSA and
// validates the key material before any of it is used for verification.
func ParseCOSEKey(raw []byte) (*COSEKey, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty COSE key", ErrPublicKey)
	}
	val, err := Decode(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPublicKey, err)
	}
	m, ok := val.(map[any]any)
	if !ok {
		return nil, fmt.Errorf("%w: COSE key is %T, want a map", ErrPublicKey, val)
	}

	key := &COSEKey{Raw: append([]byte(nil), raw...)}
	if key.Kty, err = coseInt(m, 1); err != nil {
		return nil, err
	}
	if key.Alg, err = coseInt(m, 3); err != nil {
		return nil, err
	}

	switch key.Kty {
	case coseKtyEC2:
		if key.Alg != AlgES256 {
			return nil, fmt.Errorf("%w: kty EC2 with alg %d", ErrUnsupportedAlgorithm, key.Alg)
		}
		if err := key.parseEC2(m); err != nil {
			return nil, err
		}
	case coseKtyRSA:
		if key.Alg != AlgRS256 {
			return nil, fmt.Errorf("%w: kty RSA with alg %d", ErrUnsupportedAlgorithm, key.Alg)
		}
		if err := key.parseRSA(m); err != nil {
			return nil, err
		}
	case coseKtyOKP:
		if key.Alg != AlgEdDSA {
			return nil, fmt.Errorf("%w: kty OKP with alg %d", ErrUnsupportedAlgorithm, key.Alg)
		}
		if err := key.parseOKP(m); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: kty %d", ErrUnsupportedAlgorithm, key.Kty)
	}
	return key, nil
}

func (k *COSEKey) parseEC2(m map[any]any) error {
	crv, err := coseInt(m, -1)
	if err != nil {
		return err
	}
	if crv != coseCurveP256 {
		return fmt.Errorf("%w: curve %d", ErrUnsupportedAlgorithm, crv)
	}
	k.Crv = crv
	x, err := coseBytes(m, -2)
	if err != nil {
		return err
	}
	y, err := coseBytes(m, -3)
	if err != nil {
		return err
	}
	if len(x) != 32 || len(y) != 32 {
		return fmt.Errorf("%w: P-256 coordinates are %d and %d bytes", ErrPublicKey, len(x), len(y))
	}
	// crypto/ecdh validates the encoding: it rejects a point that is not on
	// P-256, which a coordinate pair alone does not guarantee.
	point := make([]byte, 65)
	point[0] = 4
	copy(point[1:33], x)
	copy(point[33:], y)
	if _, err := ecdh.P256().NewPublicKey(point); err != nil {
		return fmt.Errorf("%w: P-256 point is not on the curve", ErrPublicKey)
	}
	k.ecKey = &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(x),
		Y:     new(big.Int).SetBytes(y),
	}
	return nil
}

func (k *COSEKey) parseRSA(m map[any]any) error {
	modulus, err := coseBytes(m, -1)
	if err != nil {
		return err
	}
	exponent, err := coseBytes(m, -2)
	if err != nil {
		return err
	}
	n := new(big.Int).SetBytes(modulus)
	if n.BitLen() < minRSABits {
		return fmt.Errorf("%w: RSA modulus is %d bits, need at least %d", ErrPublicKey, n.BitLen(), minRSABits)
	}
	if n.BitLen() > maxRSABits {
		return fmt.Errorf("%w: RSA modulus is %d bits, the ceiling is %d", ErrPublicKey, n.BitLen(), maxRSABits)
	}
	if len(exponent) == 0 || len(exponent) > 8 {
		return fmt.Errorf("%w: RSA exponent is %d bytes", ErrPublicKey, len(exponent))
	}
	e := new(big.Int).SetBytes(exponent)
	if !e.IsInt64() || e.Int64() > maxRSAPublicExponent {
		return fmt.Errorf("%w: RSA exponent is out of range", ErrPublicKey)
	}
	if e.Bit(0) == 0 || e.Int64() < 3 {
		return fmt.Errorf("%w: RSA exponent must be an odd value above 1", ErrPublicKey)
	}
	k.rsaKey = &rsa.PublicKey{N: n, E: int(e.Int64())}
	return nil
}

func (k *COSEKey) parseOKP(m map[any]any) error {
	crv, err := coseInt(m, -1)
	if err != nil {
		return err
	}
	if crv != coseCurveEd25519 {
		return fmt.Errorf("%w: curve %d", ErrUnsupportedAlgorithm, crv)
	}
	k.Crv = crv
	x, err := coseBytes(m, -2)
	if err != nil {
		return err
	}
	if len(x) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: Ed25519 key is %d bytes", ErrPublicKey, len(x))
	}
	k.edKey = ed25519.PublicKey(append([]byte(nil), x...))
	return nil
}

// Verify checks sig over message with the key's declared algorithm.
func (k *COSEKey) Verify(message, sig []byte) error {
	if len(sig) == 0 {
		return fmt.Errorf("%w: signature is empty", ErrSignature)
	}
	switch k.Alg {
	case AlgES256:
		if k.ecKey == nil {
			return fmt.Errorf("%w: no EC2 key", ErrPublicKey)
		}
		digest := sha256.Sum256(message)
		if !ecdsa.VerifyASN1(k.ecKey, digest[:], sig) {
			return ErrSignature
		}
		return nil
	case AlgRS256:
		if k.rsaKey == nil {
			return fmt.Errorf("%w: no RSA key", ErrPublicKey)
		}
		digest := sha256.Sum256(message)
		if err := rsa.VerifyPKCS1v15(k.rsaKey, crypto.SHA256, digest[:], sig); err != nil {
			return fmt.Errorf("%w: %v", ErrSignature, err)
		}
		return nil
	case AlgEdDSA:
		if k.edKey == nil {
			return fmt.Errorf("%w: no Ed25519 key", ErrPublicKey)
		}
		if !ed25519.Verify(k.edKey, message, sig) {
			return ErrSignature
		}
		return nil
	}
	return fmt.Errorf("%w: algorithm %d", ErrUnsupportedAlgorithm, k.Alg)
}

// clientData is the subset of the collected client data this server checks.
type clientData struct {
	Type        string `json:"type"`
	Challenge   string `json:"challenge"`
	Origin      string `json:"origin"`
	TopOrigin   string `json:"topOrigin"`
	CrossOrigin bool   `json:"crossOrigin"`
}

func parseClientData(raw []byte) (*clientData, error) {
	var cd clientData
	if err := json.Unmarshal(raw, &cd); err != nil {
		return nil, fmt.Errorf("%w: clientDataJSON is not JSON: %v", ErrMalformed, err)
	}
	if cd.Type == "" || cd.Challenge == "" || cd.Origin == "" {
		return nil, fmt.Errorf("%w: clientDataJSON is missing a required field", ErrMalformed)
	}
	return &cd, nil
}

// checkClientData enforces the type, challenge and origin binding. The challenge
// comparison is constant time so response timing says nothing about how much of
// a guessed challenge matched.
func checkClientData(cfg RPConfig, expectedChallenge string, cd *clientData, wantType string) error {
	if cd.Type != wantType {
		return fmt.Errorf("%w: %q, want %q", ErrClientDataType, cd.Type, wantType)
	}
	if !equalConstantTime([]byte(cd.Challenge), []byte(expectedChallenge)) {
		return ErrChallenge
	}
	origin, ok := normalizeOrigin(cd.Origin)
	if !ok {
		return fmt.Errorf("%w: %q is not an origin", ErrOrigin, cd.Origin)
	}
	for _, allowed := range cfg.AllowedOrigins {
		norm, ok := normalizeOrigin(allowed)
		if !ok {
			continue
		}
		if norm == origin {
			return nil
		}
	}
	return fmt.Errorf("%w: %q", ErrOrigin, cd.Origin)
}

// normalizeOrigin reduces an origin to lowercase scheme://host[:port] with the
// default port for the scheme dropped, so https://a.example and
// https://a.example:443 compare equal.
func normalizeOrigin(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return "", false
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, true
	}
	return scheme + "://" + host, true
}

// attestationObject is the subset of the attestation object that binds the
// credential. The statement itself is kept out of the verification decision.
type attestationObject struct {
	format   string
	authData []byte
}

func parseAttestationObject(raw []byte) (*attestationObject, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty attestation object", ErrAttestation)
	}
	val, err := Decode(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAttestation, err)
	}
	m, ok := val.(map[any]any)
	if !ok {
		return nil, fmt.Errorf("%w: attestation object is %T, want a map", ErrAttestation, val)
	}
	format, ok := m["fmt"].(string)
	if !ok {
		return nil, fmt.Errorf("%w: attestation format is missing", ErrAttestation)
	}
	authData, ok := m["authData"].([]byte)
	if !ok {
		return nil, fmt.Errorf("%w: authData is missing", ErrAttestation)
	}
	statement, ok := m["attStmt"].(map[any]any)
	if !ok {
		return nil, fmt.Errorf("%w: attStmt is missing", ErrAttestation)
	}
	if !attestationFormats[format] {
		return nil, fmt.Errorf("%w: format %q is unsupported", ErrAttestation, format)
	}
	if format == "none" && len(statement) != 0 {
		return nil, fmt.Errorf("%w: format none carries a statement", ErrAttestation)
	}
	return &attestationObject{format: format, authData: authData}, nil
}

// authenticatorData is the parsed credential binding of authData.
type authenticatorData struct {
	rpIDHash            []byte
	flags               byte
	signCount           uint32
	aaguid              []byte
	credentialID        []byte
	credentialPublicKey []byte
	extensions          []byte
}

func parseAuthenticatorData(raw []byte) (*authenticatorData, error) {
	if len(raw) < minAuthDataLen {
		return nil, fmt.Errorf("%w: authenticator data is %d bytes, need at least %d", ErrMalformed, len(raw), minAuthDataLen)
	}
	auth := &authenticatorData{
		rpIDHash:  raw[:32],
		flags:     raw[32],
		signCount: binary.BigEndian.Uint32(raw[33:minAuthDataLen]),
	}
	rest := raw[minAuthDataLen:]
	if auth.flags&flagAttestedCredential != 0 {
		if len(rest) < authDataCredIDLenOffset+2 {
			return nil, fmt.Errorf("%w: attested credential data is truncated", ErrMalformed)
		}
		auth.aaguid = rest[:authDataAAGUIDLen]
		credIDLen := int(binary.BigEndian.Uint16(rest[authDataCredIDLenOffset:]))
		rest = rest[authDataCredIDLenOffset+2:]
		if credIDLen == 0 || credIDLen > maxCredentialIDLen {
			return nil, fmt.Errorf("%w: credential ID is %d bytes", ErrMalformed, credIDLen)
		}
		if len(rest) < credIDLen {
			return nil, fmt.Errorf("%w: credential ID is truncated", ErrMalformed)
		}
		auth.credentialID = rest[:credIDLen]
		rest = rest[credIDLen:]
		// The COSE key is self-describing and its length is not recorded, so the
		// decoder tells us where it ended and where the extensions begin.
		_, tail, err := DecodeOne(rest)
		if err != nil {
			return nil, fmt.Errorf("%w: credential public key: %v", ErrMalformed, err)
		}
		consumed := len(rest) - len(tail)
		if consumed <= 0 {
			return nil, fmt.Errorf("%w: credential public key is empty", ErrMalformed)
		}
		auth.credentialPublicKey = rest[:consumed]
		rest = tail
	}
	if auth.flags&flagExtensionData != 0 {
		auth.extensions = rest
	}
	return auth, nil
}

func checkRPIDHash(rpID string, hash []byte) error {
	sum := sha256.Sum256([]byte(rpID))
	if !equalConstantTime(sum[:], hash) {
		return ErrRPID
	}
	return nil
}

func (cfg RPConfig) validate() error {
	if cfg.RPID == "" {
		return fmt.Errorf("%w: RPID is empty", ErrConfig)
	}
	if strings.ContainsAny(cfg.RPID, "/:#") || cfg.RPID != strings.ToLower(cfg.RPID) {
		return fmt.Errorf("%w: RPID %q must be a lowercase bare hostname", ErrConfig, cfg.RPID)
	}
	if len(cfg.AllowedOrigins) == 0 {
		return fmt.Errorf("%w: no allowed origins", ErrConfig)
	}
	for _, origin := range cfg.AllowedOrigins {
		if _, ok := normalizeOrigin(origin); !ok {
			return fmt.Errorf("%w: origin %q is not a scheme://host[:port]", ErrConfig, origin)
		}
	}
	return nil
}

// RPIDFromURL derives the relying-party ID from the URL the server is served on,
// falling back to a host header. WebAuthn wants a bare lowercase hostname with no
// port, so that is what this returns; it returns "" when neither input has a host.
func RPIDFromURL(publicURL, fallbackHost string) string {
	for _, candidate := range []string{publicURL, fallbackHost} {
		if id := hostnameOf(candidate); id != "" {
			return id
		}
	}
	return ""
}

func hostnameOf(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	// A bare "host:port" parses as scheme "host", so give the URL parser a
	// scheme-relative form it can turn into a host.
	parseable := trimmed
	if !strings.Contains(trimmed, "://") {
		parseable = "//" + trimmed
	}
	host := ""
	if u, err := url.Parse(parseable); err == nil {
		host = u.Hostname()
	}
	if host == "" {
		host = trimmed
		if i := strings.Index(host, ":"); i >= 0 {
			host = host[:i]
		}
		host = strings.Trim(host, "[]/")
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" {
		return ""
	}
	return host
}

// normalizeTransports keeps the transport hints this server knows, lowercases
// them, drops duplicates and caps the list so a client cannot flood the store.
func normalizeTransports(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, transport := range raw {
		name := strings.ToLower(strings.TrimSpace(transport))
		if !knownTransports[name] || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
		if len(out) == 8 {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func decodeBase64URL(field, value string) ([]byte, error) {
	if value == "" {
		return nil, fmt.Errorf("%w: %s is empty", ErrMalformed, field)
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		// Browsers emit unpadded base64url, but a hand-rolled client may pad it.
		raw, err = base64.URLEncoding.DecodeString(value)
		if err != nil {
			return nil, fmt.Errorf("%w: %s is not base64url", ErrMalformed, field)
		}
	}
	return raw, nil
}

// equalConstantTime compares two byte strings without an early exit. Length is
// compared first and is not secret: it is fixed by the protocol.
func equalConstantTime(a, b []byte) bool {
	return len(a) == len(b) && subtle.ConstantTimeCompare(a, b) == 1
}

// coseInt reads an integer COSE label. Both integer encodings are accepted
// because CBOR keeps non-negative labels unsigned and negative ones signed.
func coseInt(m map[any]any, label int64) (int64, error) {
	val, ok := coseField(m, label)
	if !ok {
		return 0, fmt.Errorf("%w: COSE label %d is missing", ErrPublicKey, label)
	}
	switch v := val.(type) {
	case int64:
		return v, nil
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("%w: COSE label %d is out of range", ErrPublicKey, label)
		}
		return int64(v), nil
	}
	return 0, fmt.Errorf("%w: COSE label %d is %T, want an integer", ErrPublicKey, label, val)
}

func coseBytes(m map[any]any, label int64) ([]byte, error) {
	val, ok := coseField(m, label)
	if !ok {
		return nil, fmt.Errorf("%w: COSE label %d is missing", ErrPublicKey, label)
	}
	raw, ok := val.([]byte)
	if !ok {
		return nil, fmt.Errorf("%w: COSE label %d is %T, want a byte string", ErrPublicKey, label, val)
	}
	return raw, nil
}

func coseField(m map[any]any, label int64) (any, bool) {
	if val, ok := m[label]; ok {
		return val, true
	}
	if label >= 0 {
		if val, ok := m[uint64(label)]; ok {
			return val, true
		}
	}
	return nil, false
}
