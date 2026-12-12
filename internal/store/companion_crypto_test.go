package store

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func companionTestKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

// TestCompanionTokenMintParseAndVerify proves the token form
// cv_cmp_<companion id>_<64 hex characters>, a fresh salt each time, a
// verifier that holds neither the token nor its secret, and a constant-time
// comparison that refuses any other token (req-security-boundaries AC-2.9;
// component-companions invariant 4).
func TestCompanionTokenMintParseAndVerify(t *testing.T) {
	id, err := NewCompanionID()
	if err != nil {
		t.Fatal(err)
	}
	token, salt, hash, err := MintCompanionToken(id)
	if err != nil {
		t.Fatal(err)
	}
	secret, ok := strings.CutPrefix(token, CompanionTokenPrefix+id+"_")
	if !ok || len(secret) != 64 {
		t.Fatal("token is not cv_cmp_<companion id>_<64 hex characters>")
	}
	if raw, err := hex.DecodeString(secret); err != nil || len(raw) != 32 {
		t.Fatalf("secret holds %d bytes err=%v, want 32", len(raw), err)
	}
	if len(salt) != 32 || len(hash) != 32 {
		t.Fatalf("salt %d bytes, hash %d bytes, want 32 each", len(salt), len(hash))
	}
	for _, stored := range [][]byte{salt, hash} {
		if bytes.Contains(stored, []byte(token)) || bytes.Contains(stored, []byte(secret)) {
			t.Fatal("stored material holds the token or its secret")
		}
	}
	parsed, ok := ParseCompanionToken(token)
	if !ok || parsed != id {
		t.Fatalf("parsed ID %q ok=%v, want %q", parsed, ok, id)
	}
	if !VerifyCompanionTokenHash(salt, hash, token) {
		t.Fatal("the minted token does not verify")
	}
	second, secondSalt, secondHash, err := MintCompanionToken(id)
	if err != nil {
		t.Fatal(err)
	}
	if second == token || bytes.Equal(secondSalt, salt) || bytes.Equal(secondHash, hash) {
		t.Fatal("two mints share a token, salt, or verifier")
	}
	if VerifyCompanionTokenHash(salt, hash, second) || VerifyCompanionTokenHash(secondSalt, secondHash, token) {
		t.Fatal("a token verifies against another token's verifier")
	}
	if VerifyCompanionTokenHash(salt[:31], hash, token) || VerifyCompanionTokenHash(salt, hash[:31], token) {
		t.Fatal("a short salt or verifier verifies")
	}
	upper := CompanionTokenPrefix + id + "_" + strings.ToUpper(secret)
	for _, malformed := range []string{
		"", token + "0", strings.TrimSuffix(token, secret[len(secret)-1:]), CompanionTokenPrefix + "cmp_x_" + secret,
		"cv_reply_" + id + "_" + secret, CompanionTokenPrefix + id + secret, upper, CompanionTokenPrefix + id + "_" + strings.Repeat("g", 64),
	} {
		if _, ok := ParseCompanionToken(malformed); ok {
			t.Fatalf("malformed token parsed (length %d)", len(malformed))
		}
	}
}

// TestCompanionWebhookSecretEnvelope proves the signing secret is sealed with
// AES-256-GCM under the process key, bound to its workspace, connection, and
// purpose, with a fixed-size envelope that never holds the plaintext, and
// that a missing, short, or other key opens nothing (component-companions
// invariant 4).
func TestCompanionWebhookSecretEnvelope(t *testing.T) {
	key := companionTestKey(t)
	secret, envelope, err := MintCompanionWebhookSecret(key, "ws-a", "cmp_000000000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := hex.DecodeString(secret); err != nil || len(raw) != 32 {
		t.Fatalf("signing secret holds %d bytes err=%v, want 32", len(raw), err)
	}
	if len(envelope) != CompanionEnvelopeSize || bytes.Contains(envelope, []byte(secret)) {
		t.Fatalf("envelope is %d bytes or holds the plaintext, want %d sealed bytes", len(envelope), CompanionEnvelopeSize)
	}
	opened, err := OpenCompanionWebhookSecret(key, "ws-a", "cmp_000000000000000000000001", envelope)
	if err != nil || opened != secret {
		t.Fatalf("open = err %v, matches=%v", err, opened == secret)
	}
	again, err := SealCompanionWebhookSecret(key, "ws-a", "cmp_000000000000000000000001", secret)
	if err != nil || bytes.Equal(again, envelope) {
		t.Fatalf("a second seal reused the nonce or failed: %v", err)
	}
	tampered := bytes.Clone(envelope)
	tampered[len(tampered)-1] ^= 1
	for name, open := range map[string]func() (string, error){
		"other key": func() (string, error) {
			return OpenCompanionWebhookSecret(companionTestKey(t), "ws-a", "cmp_000000000000000000000001", envelope)
		},
		"other workspace": func() (string, error) {
			return OpenCompanionWebhookSecret(key, "ws-b", "cmp_000000000000000000000001", envelope)
		},
		"other connection": func() (string, error) {
			return OpenCompanionWebhookSecret(key, "ws-a", "cmp_000000000000000000000002", envelope)
		},
		"tampered": func() (string, error) {
			return OpenCompanionWebhookSecret(key, "ws-a", "cmp_000000000000000000000001", tampered)
		},
		"short": func() (string, error) {
			return OpenCompanionWebhookSecret(key, "ws-a", "cmp_000000000000000000000001", envelope[:10])
		},
		"no key": func() (string, error) {
			return OpenCompanionWebhookSecret(nil, "ws-a", "cmp_000000000000000000000001", envelope)
		},
		"version": func() (string, error) {
			changed := bytes.Clone(envelope)
			changed[0] = 2
			return OpenCompanionWebhookSecret(key, "ws-a", "cmp_000000000000000000000001", changed)
		},
	} {
		if value, err := open(); !errors.Is(err, ErrCompanionSigningKeyUnavailable) || value != "" {
			t.Fatalf("%s opened the envelope: err=%v", name, err)
		}
	}
	for _, bad := range [][]byte{nil, make([]byte, 16), make([]byte, 31), make([]byte, 33)} {
		if secret, envelope, err := MintCompanionWebhookSecret(bad, "ws-a", "cmp_000000000000000000000001"); !errors.Is(err, ErrCompanionSigningKeyUnavailable) || secret != "" || envelope != nil {
			t.Fatalf("a %d-byte key minted a secret: err=%v", len(bad), err)
		}
	}
}
