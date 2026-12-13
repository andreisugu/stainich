package oidc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Bounds on what a JWKS may talk us into allocating, and on the RSA key sizes
// accepted. Anything outside them is not a key an ID token should be signed
// with.
const (
	minRSABits           = 2048
	maxRSABits           = 8192
	maxRSAPublicExponent = (1 << 31) - 1
)

// algorithm is one of the asymmetric JWS algorithms this package verifies.
type algorithm int

const (
	algRS256 algorithm = iota + 1
	algES256
	algES384
)

// algName returns the JOSE name of a.
func (a algorithm) algName() string {
	switch a {
	case algRS256:
		return "RS256"
	case algES256:
		return "ES256"
	case algES384:
		return "ES384"
	}
	return ""
}

// keyBytes is the byte length of one half of an ECDSA signature.
func (a algorithm) keyBytes() int {
	switch a {
	case algES256:
		return 32
	case algES384:
		return 48
	}
	return 0
}

// parseAlgorithm maps a JOSE alg header to a supported algorithm. Unsecured
// tokens ("none"), symmetric HMAC algorithms and anything else are refused
// here, before any key is looked at: accepting them is how algorithm
// confusion and token forgery become possible.
func parseAlgorithm(name string) (algorithm, error) {
	switch name {
	case "RS256":
		return algRS256, nil
	case "ES256":
		return algES256, nil
	case "ES384":
		return algES384, nil
	case "", "none", "None", "NONE":
		return 0, fmt.Errorf("%w: token algorithm %q is not a signed algorithm", ErrInvalidToken, name)
	}
	if strings.HasPrefix(strings.ToUpper(name), "HS") {
		return 0, fmt.Errorf("%w: symmetric algorithm %q is not accepted", ErrInvalidToken, name)
	}
	return 0, fmt.Errorf("%w: unsupported algorithm %q", ErrInvalidToken, name)
}

// verificationKey is one usable key from a JWKS. Exactly one of rsa and ec is
// set.
type verificationKey struct {
	kid string
	alg string // the JWK's own alg, when it declares one
	crv string // EC curve name
	rsa *rsa.PublicKey
	ec  *ecdsa.PublicKey
}

// supports reports whether the key can verify signatures made with a.
func (k *verificationKey) supports(a algorithm) bool {
	if k.alg != "" && k.alg != a.algName() {
		return false
	}
	switch a {
	case algRS256:
		return k.rsa != nil
	case algES256:
		return k.ec != nil && k.crv == "P-256"
	case algES384:
		return k.ec != nil && k.crv == "P-384"
	}
	return false
}

// verify checks sig over signingInput.
func (k *verificationKey) verify(a algorithm, signingInput, sig []byte) error {
	switch a {
	case algRS256:
		sum := sha256.Sum256(signingInput)
		if err := rsa.VerifyPKCS1v15(k.rsa, crypto.SHA256, sum[:], sig); err != nil {
			return fmt.Errorf("%w: RS256 signature does not verify", ErrInvalidToken)
		}
		return nil
	case algES256:
		sum := sha256.Sum256(signingInput)
		return verifyECDSA(k.ec, sum[:], sig, a.keyBytes())
	case algES384:
		sum := sha512.Sum384(signingInput)
		return verifyECDSA(k.ec, sum[:], sig, a.keyBytes())
	}
	return fmt.Errorf("%w: unsupported algorithm %q", ErrInvalidToken, a.algName())
}

// verifyECDSA checks a JOSE ECDSA signature: raw r || s, each half exactly
// size bytes, as RFC 7518 §3.4 requires (not ASN.1 DER).
func verifyECDSA(pub *ecdsa.PublicKey, digest, sig []byte, size int) error {
	if size == 0 || len(sig) != 2*size {
		return fmt.Errorf("%w: ECDSA signature must be %d bytes, got %d", ErrInvalidToken, 2*size, len(sig))
	}
	r := new(big.Int).SetBytes(sig[:size])
	s := new(big.Int).SetBytes(sig[size:])
	if !ecdsa.Verify(pub, digest, r, s) {
		return fmt.Errorf("%w: ECDSA signature does not verify", ErrInvalidToken)
	}
	return nil
}

// Claims is the verified identity carried by an ID token.
type Claims struct {
	Subject           string
	Email             string
	EmailVerified     bool
	Name              string
	PreferredUsername string
}

// jwsHeader is the part of a JOSE header this package reads.
type jwsHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

// rawClaims is an ID token payload before validation. Numeric dates are
// pointers so a missing exp is distinguishable from exp == 0.
type rawClaims struct {
	Issuer            string          `json:"iss"`
	Subject           string          `json:"sub"`
	Audience          json.RawMessage `json:"aud"`
	AuthorizedParty   string          `json:"azp"`
	Expiry            *float64        `json:"exp"`
	NotBefore         *float64        `json:"nbf"`
	IssuedAt          *float64        `json:"iat"`
	Nonce             string          `json:"nonce"`
	Email             string          `json:"email"`
	EmailVerified     bool            `json:"email_verified"`
	Name              string          `json:"name"`
	PreferredUsername string          `json:"preferred_username"`
}

// jwk is one key from a JWKS document.
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// jwksSnapshot is a set of keys and the time it was fetched, so a caller can
// tell whether a forced refresh actually happened.
type jwksSnapshot struct {
	keys    []*verificationKey
	fetched time.Time
}

// VerifyIDToken verifies rawIDToken's signature against the provider's JWKS
// and validates its standard claims, returning the identity it asserts.
//
// expectedNonce is required: without it a token minted for another session
// would be accepted, which is exactly what the nonce exists to prevent.
func (c *Client) VerifyIDToken(ctx context.Context, rawIDToken, expectedNonce string) (*Claims, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if expectedNonce == "" {
		return nil, fmt.Errorf("%w: expected nonce is empty", ErrInvalidToken)
	}
	parts := strings.Split(rawIDToken, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: token is not a compact JWS", ErrInvalidToken)
	}
	headerJSON, err := b64.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("%w: decode header: %w", ErrInvalidToken, err)
	}
	var header jwsHeader
	if err := json.Unmarshal(headerJSON, &header); err != nil {
		return nil, fmt.Errorf("%w: decode header: %w", ErrInvalidToken, err)
	}
	alg, err := parseAlgorithm(header.Alg)
	if err != nil {
		return nil, err
	}
	if parts[2] == "" {
		return nil, fmt.Errorf("%w: token carries no signature", ErrInvalidToken)
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		return nil, fmt.Errorf("%w: decode signature: %w", ErrInvalidToken, err)
	}
	payloadJSON, err := b64.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: decode payload: %w", ErrInvalidToken, err)
	}
	d, err := c.discover(ctx)
	if err != nil {
		return nil, err
	}
	key, err := c.verificationKey(ctx, d.JWKSURI, header.Kid, alg)
	if err != nil {
		return nil, err
	}
	if err := key.verify(alg, []byte(parts[0]+"."+parts[1]), sig); err != nil {
		return nil, err
	}
	var raw rawClaims
	if err := json.Unmarshal(payloadJSON, &raw); err != nil {
		return nil, fmt.Errorf("%w: decode claims: %w", ErrInvalidToken, err)
	}
	if err := c.validateClaims(&raw, expectedNonce); err != nil {
		return nil, err
	}
	return &Claims{
		Subject:           raw.Subject,
		Email:             raw.Email,
		EmailVerified:     raw.EmailVerified,
		Name:              raw.Name,
		PreferredUsername: raw.PreferredUsername,
	}, nil
}

// validateClaims applies OIDC Core §3.1.3.7 to a decoded payload.
func (c *Client) validateClaims(raw *rawClaims, expectedNonce string) error {
	if normaliseIssuer(raw.Issuer) != c.issuer {
		return fmt.Errorf("%w: issuer %q is not %q", ErrInvalidToken, truncate(raw.Issuer, 128), c.issuer)
	}
	audiences, err := parseAudience(raw.Audience)
	if err != nil {
		return err
	}
	ours := false
	for _, audience := range audiences {
		if subtle.ConstantTimeCompare([]byte(audience), []byte(c.clientID)) == 1 {
			ours = true
			break
		}
	}
	if !ours {
		return fmt.Errorf("%w: audience %v does not contain %q", ErrInvalidToken, audiences, c.clientID)
	}
	// §3.1.3.7: with more than one audience azp is required and must name us;
	// with exactly one it is optional but, if present, must still be us.
	if len(audiences) > 1 && raw.AuthorizedParty == "" {
		return fmt.Errorf("%w: multiple audiences without azp", ErrInvalidToken)
	}
	if raw.AuthorizedParty != "" && subtle.ConstantTimeCompare([]byte(raw.AuthorizedParty), []byte(c.clientID)) != 1 {
		return fmt.Errorf("%w: azp %q is not %q", ErrInvalidToken, truncate(raw.AuthorizedParty, 128), c.clientID)
	}
	if raw.Expiry == nil {
		return fmt.Errorf("%w: claim exp is missing", ErrInvalidToken)
	}
	now := c.now()
	if !time.Unix(int64(*raw.Expiry), 0).After(now.Add(-clockSkew)) {
		return fmt.Errorf("%w: token expired at %s", ErrInvalidToken, time.Unix(int64(*raw.Expiry), 0).UTC().Format(time.RFC3339))
	}
	if raw.NotBefore != nil && time.Unix(int64(*raw.NotBefore), 0).After(now.Add(clockSkew)) {
		return fmt.Errorf("%w: token is not valid before %s", ErrInvalidToken, time.Unix(int64(*raw.NotBefore), 0).UTC().Format(time.RFC3339))
	}
	if subtle.ConstantTimeCompare([]byte(raw.Nonce), []byte(expectedNonce)) != 1 {
		return fmt.Errorf("%w: nonce does not match the authorization request", ErrInvalidToken)
	}
	if strings.TrimSpace(raw.Subject) == "" {
		return fmt.Errorf("%w: claim sub is empty", ErrInvalidToken)
	}
	return nil
}

// parseAudience decodes aud, which RFC 7519 §4.1.3 allows to be either a
// single string or an array of strings.
func parseAudience(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil, fmt.Errorf("%w: claim aud is missing", ErrInvalidToken)
	}
	switch trimmed[0] {
	case '"':
		var single string
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, fmt.Errorf("%w: decode aud: %w", ErrInvalidToken, err)
		}
		if single == "" {
			return nil, fmt.Errorf("%w: claim aud is empty", ErrInvalidToken)
		}
		return []string{single}, nil
	case '[':
		var many []string
		if err := json.Unmarshal(trimmed, &many); err != nil {
			return nil, fmt.Errorf("%w: decode aud: %w", ErrInvalidToken, err)
		}
		if len(many) == 0 {
			return nil, fmt.Errorf("%w: claim aud is empty", ErrInvalidToken)
		}
		return many, nil
	}
	return nil, fmt.Errorf("%w: claim aud is neither a string nor an array", ErrInvalidToken)
}

// verificationKey returns the key that should verify a token with this kid and
// algorithm. An unknown kid triggers at most one forced cache refresh, and
// only if the last forced refresh is older than minForcedJWKSRefresh: key
// rotation must work without a restart, but a token naming a random kid must
// not become a fetch amplifier.
func (c *Client) verificationKey(ctx context.Context, jwksURI, kid string, alg algorithm) (*verificationKey, error) {
	snapshot, err := c.cachedKeys(ctx, jwksURI)
	if err != nil {
		return nil, err
	}
	if key := selectKey(snapshot.keys, kid, alg); key != nil {
		return key, nil
	}
	refreshed, err := c.refreshKeys(ctx, jwksURI, snapshot)
	if err != nil {
		return nil, err
	}
	if key := selectKey(refreshed.keys, kid, alg); key != nil {
		return key, nil
	}
	return nil, fmt.Errorf("%w: kid %q with alg %s", ErrUnknownKey, truncate(kid, 128), alg.algName())
}

// selectKey finds a key that matches both the token's kid (when it has one)
// and its algorithm, so a token cannot be verified with a key of another type.
func selectKey(keys []*verificationKey, kid string, alg algorithm) *verificationKey {
	for _, key := range keys {
		if kid != "" && key.kid != kid {
			continue
		}
		if key.supports(alg) {
			return key
		}
	}
	return nil
}

// cachedKeys returns the key snapshot for jwksURI, fetching it when the cache
// is empty, points at another URI, or has expired.
func (c *Client) cachedKeys(ctx context.Context, jwksURI string) (jwksSnapshot, error) {
	c.jwksMu.Lock()
	defer c.jwksMu.Unlock()
	now := c.now()
	if c.jwksKeys != nil && c.jwksURI == jwksURI && now.Sub(c.jwksAt) < jwksTTL {
		return jwksSnapshot{keys: c.jwksKeys, fetched: c.jwksAt}, nil
	}
	return c.fetchKeysLocked(ctx, jwksURI, now)
}

// refreshKeys forces one reload of the key cache. It is called only after a
// kid miss, and is rate limited to one reload per minForcedJWKSRefresh. A
// concurrent caller that already refreshed wins: its snapshot is returned
// without another request.
func (c *Client) refreshKeys(ctx context.Context, jwksURI string, previous jwksSnapshot) (jwksSnapshot, error) {
	c.jwksMu.Lock()
	defer c.jwksMu.Unlock()
	now := c.now()
	if c.jwksKeys != nil && c.jwksURI == jwksURI && c.jwksAt.After(previous.fetched) {
		return jwksSnapshot{keys: c.jwksKeys, fetched: c.jwksAt}, nil
	}
	if !c.jwksForcedAt.IsZero() && now.Sub(c.jwksForcedAt) < minForcedJWKSRefresh {
		return previous, nil
	}
	c.jwksForcedAt = now
	return c.fetchKeysLocked(ctx, jwksURI, now)
}

// fetchKeysLocked downloads and parses a JWKS. The caller holds jwksMu. Keys
// that cannot be parsed are skipped rather than failing the whole set; a set
// with no usable key is an error, because that can only be a provider fault.
func (c *Client) fetchKeysLocked(ctx context.Context, jwksURI string, now time.Time) (jwksSnapshot, error) {
	var document struct {
		Keys []jwk `json:"keys"`
	}
	if err := c.getJSON(ctx, jwksURI, nil, &document); err != nil {
		return jwksSnapshot{}, err
	}
	keys := make([]*verificationKey, 0, len(document.Keys))
	for _, raw := range document.Keys {
		key, err := parseJWK(raw)
		if err != nil || key == nil {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return jwksSnapshot{}, fmt.Errorf("%w: %q contains no usable signing key", ErrUnknownKey, truncate(jwksURI, 128))
	}
	c.jwksKeys = keys
	c.jwksURI = jwksURI
	c.jwksAt = now
	return jwksSnapshot{keys: keys, fetched: now}, nil
}

// parseJWK converts one JWK into a verification key. It returns (nil, nil) for
// a key this package cannot use (another key type, another curve, or an
// encryption key) so the caller can skip it.
func parseJWK(raw jwk) (*verificationKey, error) {
	if raw.Use != "" && raw.Use != "sig" {
		return nil, nil
	}
	if raw.Kid == "" {
		return nil, nil
	}
	switch raw.Kty {
	case "RSA":
		modulusBytes, err := b64.DecodeString(raw.N)
		if err != nil {
			return nil, fmt.Errorf("%w: decode RSA modulus: %w", ErrUnknownKey, err)
		}
		exponentBytes, err := b64.DecodeString(raw.E)
		if err != nil {
			return nil, fmt.Errorf("%w: decode RSA exponent: %w", ErrUnknownKey, err)
		}
		modulus := new(big.Int).SetBytes(modulusBytes)
		exponent := new(big.Int).SetBytes(exponentBytes)
		if bits := modulus.BitLen(); bits < minRSABits || bits > maxRSABits {
			return nil, fmt.Errorf("%w: RSA modulus of %d bits is outside %d-%d",
				ErrUnknownKey, bits, minRSABits, maxRSABits)
		}
		if exponent.BitLen() > 31 || exponent.Int64() < 3 || exponent.Int64()%2 == 0 || exponent.Int64() > maxRSAPublicExponent {
			return nil, fmt.Errorf("%w: RSA public exponent is not acceptable", ErrUnknownKey)
		}
		return &verificationKey{
			kid: raw.Kid,
			alg: raw.Alg,
			rsa: &rsa.PublicKey{N: modulus, E: int(exponent.Int64())},
		}, nil
	case "EC":
		var curve elliptic.Curve
		var size int
		switch raw.Crv {
		case "P-256":
			curve, size = elliptic.P256(), 32
		case "P-384":
			curve, size = elliptic.P384(), 48
		default:
			return nil, nil
		}
		xBytes, err := b64.DecodeString(raw.X)
		if err != nil {
			return nil, fmt.Errorf("%w: decode EC x: %w", ErrUnknownKey, err)
		}
		yBytes, err := b64.DecodeString(raw.Y)
		if err != nil {
			return nil, fmt.Errorf("%w: decode EC y: %w", ErrUnknownKey, err)
		}
		if len(xBytes) != size || len(yBytes) != size {
			return nil, fmt.Errorf("%w: EC point is %d/%d bytes, %s wants %d",
				ErrUnknownKey, len(xBytes), len(yBytes), raw.Crv, size)
		}
		x := new(big.Int).SetBytes(xBytes)
		y := new(big.Int).SetBytes(yBytes)
		if !curve.IsOnCurve(x, y) {
			return nil, fmt.Errorf("%w: EC point is not on %s", ErrUnknownKey, raw.Crv)
		}
		return &verificationKey{
			kid: raw.Kid,
			alg: raw.Alg,
			crv: raw.Crv,
			ec:  &ecdsa.PublicKey{Curve: curve, X: x, Y: y},
		}, nil
	}
	return nil, nil
}
