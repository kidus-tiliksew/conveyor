package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
)

// Companion credential material (req-security-boundaries AC-2.9;
// component-companions invariant 4). A bearer token is
// cv_cmp_<companion id>_<64 hex characters> and is stored only as a salted
// SHA-256 verifier. A webhook signing secret is 64 hex characters and is
// stored only as an AES-256-GCM envelope under the process key that
// CONVEYOR_GITHUB_APP_KEY_ENCRYPTION_KEY supplies.

// CompanionTokenPrefix opens every Companion bearer token.
const CompanionTokenPrefix = "cv_cmp_"

const (
	companionSecretBytes  = 32
	companionSaltBytes    = 32
	companionHashBytes    = sha256.Size
	companionKeyBytes     = 32
	companionNonceBytes   = 12
	companionEnvelopeV1   = byte(1)
	companionSigningAAD   = "conveyor/companion/webhook-signing-secret/v1"
	companionSecretHexLen = 2 * companionSecretBytes
)

// CompanionEnvelopeSize is the fixed size of a sealed signing secret: one
// version byte, the nonce, and the sealed 64-character secret with its tag.
const CompanionEnvelopeSize = 1 + companionNonceBytes + companionSecretHexLen + 16

func companionRandom(size int) ([]byte, error) {
	random := make([]byte, size)
	if _, err := rand.Read(random); err != nil {
		return nil, fmt.Errorf("generate companion secret: %w", err)
	}
	return random, nil
}

// MintCompanionToken mints a bearer token for companionID with a fresh salt
// and returns the token, the salt, and the verifier to store.
func MintCompanionToken(companionID string) (token string, salt, hash []byte, err error) {
	secret, err := companionRandom(companionSecretBytes)
	if err != nil {
		return "", nil, nil, err
	}
	salt, err = companionRandom(companionSaltBytes)
	if err != nil {
		return "", nil, nil, err
	}
	token = CompanionTokenPrefix + companionID + "_" + hex.EncodeToString(secret)
	return token, salt, CompanionTokenVerifier(salt, token), nil
}

// CompanionTokenVerifier is SHA-256 over the salt and the whole token.
func CompanionTokenVerifier(salt []byte, token string) []byte {
	digest := sha256.New()
	digest.Write(salt)
	digest.Write([]byte(token))
	return digest.Sum(nil)
}

// ParseCompanionToken returns the connection ID a well-formed token names.
// It reads no secret: the caller still verifies the whole token.
func ParseCompanionToken(token string) (string, bool) {
	rest, ok := strings.CutPrefix(token, CompanionTokenPrefix)
	if !ok {
		return "", false
	}
	cut := strings.LastIndexByte(rest, '_')
	if cut <= 0 {
		return "", false
	}
	id, secret := rest[:cut], rest[cut+1:]
	if !ValidCompanionID(id) || len(secret) != companionSecretHexLen {
		return "", false
	}
	if _, err := hex.DecodeString(secret); err != nil || strings.ToLower(secret) != secret {
		return "", false
	}
	return id, true
}

// VerifyCompanionTokenHash compares the presented token with the stored
// verifier in constant time.
func VerifyCompanionTokenHash(salt, hash []byte, token string) bool {
	if len(salt) != companionSaltBytes || len(hash) != companionHashBytes {
		return false
	}
	return subtle.ConstantTimeCompare(CompanionTokenVerifier(salt, token), hash) == 1
}

func companionAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != companionKeyBytes {
		return nil, ErrCompanionSigningKeyUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrCompanionSigningKeyUnavailable
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrCompanionSigningKeyUnavailable
	}
	return aead, nil
}

// companionSigningAdditionalData binds a ciphertext to its workspace, its
// connection, and the webhook-signing purpose, so no other ciphertext under
// the same key opens as a signing secret (component-companions invariant 4).
func companionSigningAdditionalData(workspaceID, companionID string) []byte {
	return []byte(companionSigningAAD + "\x00" + workspaceID + "\x00" + companionID)
}

// MintCompanionWebhookSecret mints a signing secret and seals it. Without a
// usable key it returns ErrCompanionSigningKeyUnavailable and mints nothing.
func MintCompanionWebhookSecret(key []byte, workspaceID, companionID string) (string, []byte, error) {
	if _, err := companionAEAD(key); err != nil {
		return "", nil, err
	}
	random, err := companionRandom(companionSecretBytes)
	if err != nil {
		return "", nil, err
	}
	secret := hex.EncodeToString(random)
	envelope, err := SealCompanionWebhookSecret(key, workspaceID, companionID, secret)
	if err != nil {
		return "", nil, err
	}
	return secret, envelope, nil
}

// SealCompanionWebhookSecret seals secret under key with a fresh nonce.
func SealCompanionWebhookSecret(key []byte, workspaceID, companionID, secret string) ([]byte, error) {
	aead, err := companionAEAD(key)
	if err != nil {
		return nil, err
	}
	nonce, err := companionRandom(companionNonceBytes)
	if err != nil {
		return nil, err
	}
	envelope := make([]byte, 0, 1+companionNonceBytes+len(secret)+aead.Overhead())
	envelope = append(envelope, companionEnvelopeV1)
	envelope = append(envelope, nonce...)
	return aead.Seal(envelope, nonce, []byte(secret), companionSigningAdditionalData(workspaceID, companionID)), nil
}

// OpenCompanionWebhookSecret opens an envelope that SealCompanionWebhookSecret
// built for the same workspace and connection. Any other key, scope, or
// envelope is ErrCompanionSigningKeyUnavailable.
func OpenCompanionWebhookSecret(key []byte, workspaceID, companionID string, envelope []byte) (string, error) {
	aead, err := companionAEAD(key)
	if err != nil {
		return "", err
	}
	if len(envelope) < 1+companionNonceBytes+aead.Overhead() || envelope[0] != companionEnvelopeV1 {
		return "", ErrCompanionSigningKeyUnavailable
	}
	nonce, sealed := envelope[1:1+companionNonceBytes], envelope[1+companionNonceBytes:]
	secret, err := aead.Open(nil, nonce, sealed, companionSigningAdditionalData(workspaceID, companionID))
	if err != nil {
		return "", ErrCompanionSigningKeyUnavailable
	}
	return string(secret), nil
}
