package organisation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testKeyring(t *testing.T) *Keyring {
	t.Helper()
	k, err := NewKeyring("k1", map[string][]byte{
		"k1": bytes.Repeat([]byte{0x11}, 32),
		"k2": bytes.Repeat([]byte{0x22}, 32),
	})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return k
}

func testOutboxAAD() AAD {
	hash := sha256.Sum256([]byte(base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x55}, 32))))
	return AAD{
		KeyVersion:     "k1",
		OutboxID:       "01900000-0000-7000-8000-000000000001",
		InvitationID:   "01900000-0000-7000-8000-000000000002",
		OrganisationID: "01900000-0000-7000-8000-000000000003",
		TokenHash:      hash,
		Email:          "member@example.com",
		Role:           "member",
		CreatedAt:      time.Date(2026, 12, 30, 10, 0, 0, 123456000, time.UTC),
		ExpiresAt:      time.Date(2026, 12, 31, 10, 0, 0, 123456000, time.UTC),
	}
}

func testToken(t *testing.T) string {
	t.Helper()
	token, err := generateInvitationToken()
	if err != nil {
		t.Fatalf("generateInvitationToken: %v", err)
	}
	return token
}

func TestOutboxEncryptionRoundTripAndAADBinding(t *testing.T) {
	keyring := testKeyring(t)
	token := testToken(t)
	aad := testOutboxAAD()
	aad.TokenHash = hashInvitationToken(token)

	ciphertext, version, err := EncryptInvitationToken(keyring, aad, token)
	if err != nil {
		t.Fatalf("EncryptInvitationToken: %v", err)
	}
	if version != "k1" {
		t.Fatalf("version = %q, want k1", version)
	}
	if len(ciphertext) != EncryptedTokenBytes || EncryptedTokenBytes != 71 {
		t.Fatalf("ciphertext length = %d, want 71", len(ciphertext))
	}
	if bytes.Contains(ciphertext, []byte(token)) {
		t.Fatal("ciphertext contains raw invitation token")
	}

	got, err := DecryptInvitationToken(keyring, aad, version, ciphertext)
	if err != nil {
		t.Fatalf("DecryptInvitationToken: %v", err)
	}
	if got != token {
		t.Fatalf("decrypted token mismatch")
	}

	// Fresh nonces must make every encryption distinct.
	second, _, err := EncryptInvitationToken(keyring, aad, token)
	if err != nil {
		t.Fatalf("second EncryptInvitationToken: %v", err)
	}
	if bytes.Equal(second, ciphertext) {
		t.Fatal("repeated encryption reused a nonce")
	}

	mutations := map[string]func(*AAD){
		"outbox id":       func(a *AAD) { a.OutboxID = "01900000-0000-7000-8000-000000000099" },
		"invitation id":   func(a *AAD) { a.InvitationID = "01900000-0000-7000-8000-000000000099" },
		"organisation id": func(a *AAD) { a.OrganisationID = "01900000-0000-7000-8000-000000000099" },
		"token hash":      func(a *AAD) { a.TokenHash[0] ^= 0xff },
		"email":           func(a *AAD) { a.Email = "other@example.com" },
		"role":            func(a *AAD) { a.Role = "admin" },
		"created at":      func(a *AAD) { a.CreatedAt = a.CreatedAt.Add(time.Microsecond) },
		"expires at":      func(a *AAD) { a.ExpiresAt = a.ExpiresAt.Add(time.Microsecond) },
	}
	for name, mutate := range mutations {
		t.Run("tamper "+name, func(t *testing.T) {
			other := aad
			mutate(&other)
			if _, err := DecryptInvitationToken(keyring, other, version, ciphertext); !errors.Is(err, ErrOutboxPayloadInvalid) {
				t.Fatalf("DecryptInvitationToken with tampered %s = %v, want ErrOutboxPayloadInvalid", name, err)
			}
		})
	}

	// Cross-row ciphertext substitution must fail even under the same key.
	otherRow := aad
	otherRow.OutboxID = "01900000-0000-7000-8000-0000000000ff"
	otherCiphertext, _, err := EncryptInvitationToken(keyring, otherRow, token)
	if err != nil {
		t.Fatalf("EncryptInvitationToken for other row: %v", err)
	}
	if _, err := DecryptInvitationToken(keyring, aad, version, otherCiphertext); !errors.Is(err, ErrOutboxPayloadInvalid) {
		t.Fatalf("cross-row decrypt = %v, want ErrOutboxPayloadInvalid", err)
	}

	// Byte flips and truncation must fail closed.
	tampered := append([]byte(nil), ciphertext...)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := DecryptInvitationToken(keyring, aad, version, tampered); !errors.Is(err, ErrOutboxPayloadInvalid) {
		t.Fatalf("tampered ciphertext = %v, want ErrOutboxPayloadInvalid", err)
	}
	if _, err := DecryptInvitationToken(keyring, aad, version, ciphertext[:len(ciphertext)-1]); !errors.Is(err, ErrOutboxPayloadInvalid) {
		t.Fatalf("truncated ciphertext = %v, want ErrOutboxPayloadInvalid", err)
	}

	// Missing key version and invalid token strings fail closed.
	if _, err := DecryptInvitationToken(keyring, aad, "k9", ciphertext); !errors.Is(err, ErrOutboxKeyUnavailable) {
		t.Fatalf("missing key decrypt = %v, want ErrOutboxKeyUnavailable", err)
	}
	// key_version is authoritative from the database column, not caller AAD.
	if _, err := DecryptInvitationToken(keyring, aad, "k2", ciphertext); !errors.Is(err, ErrOutboxPayloadInvalid) {
		t.Fatalf("wrong key version decrypt = %v, want ErrOutboxPayloadInvalid", err)
	}
	utcAAD := aad
	zonedAAD := aad
	zonedAAD.CreatedAt = aad.CreatedAt.In(time.FixedZone("IST", 5*3600+1800))
	if !bytes.Equal(utcAAD.Encode(), zonedAAD.Encode()) {
		t.Fatal("equivalent instants in different timezones produced different AAD")
	}
	if _, _, err := EncryptInvitationToken(keyring, aad, "not-a-token"); !errors.Is(err, ErrOutboxPayloadInvalid) {
		t.Fatalf("invalid token encrypt = %v, want ErrOutboxPayloadInvalid", err)
	}
	missingKeyAAD := aad
	missingKeyAAD.KeyVersion = "missing"
	if _, _, err := EncryptInvitationToken(testKeyring(t), missingKeyAAD, token); !errors.Is(err, ErrOutboxKeyUnavailable) {
		t.Fatalf("missing key encrypt = %v, want ErrOutboxKeyUnavailable", err)
	}
}

func TestOutboxKeyRotation(t *testing.T) {
	k1 := testKeyring(t)
	token := testToken(t)
	aad := testOutboxAAD()
	aad.TokenHash = hashInvitationToken(token)
	oldCiphertext, _, err := EncryptInvitationToken(k1, aad, token)
	if err != nil {
		t.Fatalf("encrypt under k1: %v", err)
	}

	rotated, err := NewKeyring("k2", map[string][]byte{
		"k1": bytes.Repeat([]byte{0x11}, 32),
		"k2": bytes.Repeat([]byte{0x22}, 32),
	})
	if err != nil {
		t.Fatalf("NewKeyring rotated: %v", err)
	}
	got, err := DecryptInvitationToken(rotated, aad, "k1", oldCiphertext)
	if err != nil || got != token {
		t.Fatalf("decrypt old k1 row after rotation = %q, %v", got, err)
	}
	rotatedAAD := aad
	rotatedAAD.KeyVersion = "k2"
	newCiphertext, version, err := EncryptInvitationToken(rotated, rotatedAAD, token)
	if err != nil || version != "k2" {
		t.Fatalf("encrypt under k2 = %q, %v", version, err)
	}
	got, err = DecryptInvitationToken(rotated, rotatedAAD, version, newCiphertext)
	if err != nil || got != token {
		t.Fatalf("decrypt k2 row = %q, %v", got, err)
	}
	retired, err := NewKeyring("k2", map[string][]byte{"k2": bytes.Repeat([]byte{0x22}, 32)})
	if err != nil {
		t.Fatalf("NewKeyring retired: %v", err)
	}
	if _, err := DecryptInvitationToken(retired, aad, "k1", oldCiphertext); !errors.Is(err, ErrOutboxKeyUnavailable) {
		t.Fatalf("decrypt retired key = %v, want ErrOutboxKeyUnavailable", err)
	}
}

func TestOutboxAADCanonicalEncoding(t *testing.T) {
	a := testOutboxAAD()
	b := a
	b.Email = "admin@example.com"
	b.Role = "owner"
	if bytes.Equal(a.Encode(), b.Encode()) {
		t.Fatal("distinct field tuples produced the same canonical AAD")
	}
	// Length prefixes prevent concatenation ambiguity.
	c := a
	c.Email = "member@example.comx"
	c.Role = "member"
	if bytes.Equal(a.Encode(), c.Encode()) {
		t.Fatal("AAD is not length-prefixed")
	}
}

func TestLoadKeyring(t *testing.T) {
	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x33}, 32))
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return path
	}
	valid := write("valid.json", `{"current":"k1","keys":{"k1":"`+key+`"}}`, 0o400)
	kr, err := LoadKeyring(valid, "")
	if err != nil || kr.ActiveVersion() != "k1" {
		t.Fatalf("LoadKeyring valid = %v, %v", kr, err)
	}
	if override, err := LoadKeyring(valid, "k1"); err != nil || override.ActiveVersion() != "k1" {
		t.Fatalf("LoadKeyring override = %v, %v", override, err)
	}

	cases := []struct {
		name    string
		content string
		mode    os.FileMode
		active  string
	}{
		{"missing", "", 0o400, ""},
		{"group readable", `{"current":"k1","keys":{"k1":"` + key + `"}}`, 0o440, ""},
		{"world readable", `{"current":"k1","keys":{"k1":"` + key + `"}}`, 0o444, ""},
		{"invalid json", "{", 0o400, ""},
		{"unknown field", `{"current":"k1","keys":{"k1":"` + key + `"},"extra":1}`, 0o400, ""},
		{"trailing data", `{"current":"k1","keys":{"k1":"` + key + `"}} {}`, 0o400, ""},
		{"no keys", `{"current":"k1","keys":{}}`, 0o400, ""},
		{"short key", `{"current":"k1","keys":{"k1":"AAAA"}}`, 0o400, ""},
		{"bad version", `{"current":"k.1","keys":{"k.1":"` + key + `"}}`, 0o400, ""},
		{"missing active", `{"current":"k1","keys":{"k1":"` + key + `"}}`, 0o400, "k2"},
		{"empty current", `{"keys":{"k1":"` + key + `"}}`, 0o400, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "_")+".json")
			if tc.name != "missing" {
				if err := os.WriteFile(path, []byte(tc.content), tc.mode); err != nil {
					t.Fatalf("write fixture: %v", err)
				}
			}
			if _, err := LoadKeyring(path, tc.active); err == nil {
				t.Fatal("LoadKeyring succeeded, want error")
			}
		})
	}
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyring(filepath.Join(dir, "subdir"), ""); err == nil {
		t.Fatal("LoadKeyring accepted a directory")
	}
}

func TestLoadOutboxKeyringFromEnv(t *testing.T) {
	key := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x44}, 32))
	path := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.WriteFile(path, []byte(`{"current":"k1","keys":{"k1":"`+key+`"}}`), 0o400); err != nil {
		t.Fatalf("write keyring: %v", err)
	}
	t.Setenv(envOutboxKeyringFile, path)
	t.Setenv(envOutboxKeyVersion, "")
	if kr, err := LoadOutboxKeyring(); err != nil || kr.ActiveVersion() != "k1" {
		t.Fatalf("LoadOutboxKeyring = %v, %v", kr, err)
	}
	t.Setenv(envOutboxKeyVersion, "missing")
	if _, err := LoadOutboxKeyring(); err == nil {
		t.Fatal("LoadOutboxKeyring accepted unknown active version")
	}
}

func TestWorkerConfig(t *testing.T) {
	t.Setenv(envWorkerPollInterval, "")
	t.Setenv(envWorkerLeaseSeconds, "")
	t.Setenv(envWorkerBatchSize, "")
	t.Setenv(envWorkerConcurrency, "")
	t.Setenv(envWorkerID, "")
	cfg, err := LoadWorkerConfig()
	if err != nil || cfg.Validate() != nil {
		t.Fatalf("default LoadWorkerConfig = %+v, %v", cfg, err)
	}
	if cfg.LeaseSeconds != 60 || cfg.BatchSize != 10 || cfg.Concurrency != 4 || cfg.PollInterval != time.Second {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	for _, tc := range []struct{ key, value string }{
		{envWorkerPollInterval, "10ms"},
		{envWorkerPollInterval, "bad"},
		{envWorkerLeaseSeconds, "4"},
		{envWorkerLeaseSeconds, "3601"},
		{envWorkerBatchSize, "0"},
		{envWorkerBatchSize, "101"},
		{envWorkerConcurrency, "0"},
		{envWorkerConcurrency, "33"},
		{envWorkerConcurrency, "bad"},
		{envWorkerID, strings.Repeat("x", 129)},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			if _, err := LoadWorkerConfig(); err == nil {
				t.Fatal("LoadWorkerConfig accepted invalid value")
			}
		})
	}
}

func TestClassifyDeliveryErrorAndBackoff(t *testing.T) {
	cases := []struct {
		err       error
		class     string
		retryable bool
	}{
		{&DeliveryError{Class: "transient", Retryable: true}, "transient", true},
		{&DeliveryError{Class: "rate_limited", Retryable: true}, "rate_limited", true},
		{&DeliveryError{Class: "timeout", Retryable: true}, "timeout", true},
		{&DeliveryError{Class: "auth", Retryable: true}, "auth", false},
		{&DeliveryError{Class: "invalid_recipient", Retryable: true}, "invalid_recipient", false},
		{&DeliveryError{Class: "permanent", Retryable: true}, "permanent", false},
		{context.DeadlineExceeded, "timeout", true},
		{errors.New("boom " + hex.EncodeToString(bytes.Repeat([]byte{0xaa}, 16))), "transient", true},
	}
	for _, tc := range cases {
		class, retryable := classifyDeliveryError(tc.err)
		if class != tc.class || retryable != tc.retryable {
			t.Errorf("classifyDeliveryError(%v) = (%q, %v), want (%q, %v)", tc.err, class, retryable, tc.class, tc.retryable)
		}
	}
	for attempts := 1; attempts <= 8; attempts++ {
		delay := backoffSeconds(attempts)
		min := 30
		max := 3600 * 5 / 4
		for i := 1; i < attempts && min < 3600; i++ {
			min *= 2
		}
		if min > 3600 {
			min = 3600
		}
		if delay < min || delay > max {
			t.Errorf("backoffSeconds(%d) = %d, want [%d, %d]", attempts, delay, min, max)
		}
	}
}
