package organisation

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	envOutboxKeyringFile    = "SETU_OUTBOX_KEYRING_FILE"
	envOutboxKeyVersion     = "SETU_OUTBOX_KEY_VERSION"
	outboxKeyBytes          = 32
	outboxNonceBytes        = 12
	outboxGCMTagBytes       = 16
	invitationTokenStrBytes = 43 // base64.RawURLEncoding.EncodedLen(32)
	// EncryptedTokenBytes = 12-byte nonce + 43-byte base64url token + 16-byte GCM tag.
	EncryptedTokenBytes = outboxNonceBytes + invitationTokenStrBytes + outboxGCMTagBytes
	outboxAADDomain     = "setu.invitation-outbox.v1"
)

var (
	// ErrOutboxKeyUnavailable indicates the key version stored with an outbox
	// row is absent from the active keyring. No plaintext fallback is allowed.
	ErrOutboxKeyUnavailable = errors.New("outbox encryption key unavailable")
	// ErrOutboxPayloadInvalid indicates malformed ciphertext, nonce or AAD.
	ErrOutboxPayloadInvalid = errors.New("outbox encrypted payload invalid")
	keyVersionPattern       = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
)

// Keyring holds versioned 256-bit AES-GCM keys for invitation outbox payloads.
// It is dedicated to invitation delivery; keys are never logged or persisted
// in the database.
type Keyring struct {
	activeVersion string
	keys          map[string][]byte
}

type keyringFile struct {
	Current string            `json:"current"`
	Keys    map[string]string `json:"keys"`
}

// LoadKeyring reads and strictly validates a versioned keyring secret file.
// activeVersion may be empty to use the file's "current" version. The file
// must not be group- or world-readable.
func LoadKeyring(path, activeVersion string) (*Keyring, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("%s is required", envOutboxKeyringFile)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat outbox keyring file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("outbox keyring path must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("outbox keyring file must not be group- or world-readable")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read outbox keyring file: %w", err)
	}
	var file keyringFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, errors.New("outbox keyring file is not valid JSON")
	}
	if dec.More() {
		return nil, errors.New("outbox keyring file contains trailing data")
	}
	if len(file.Keys) == 0 {
		return nil, errors.New("outbox keyring contains no keys")
	}
	keys := make(map[string][]byte, len(file.Keys))
	for version, encoded := range file.Keys {
		if !keyVersionPattern.MatchString(version) {
			return nil, errors.New("outbox keyring contains an invalid key version")
		}
		key, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil || len(key) != outboxKeyBytes {
			return nil, fmt.Errorf("outbox key version %q must decode to %d bytes", version, outboxKeyBytes)
		}
		keys[version] = key
	}
	active := strings.TrimSpace(activeVersion)
	if active == "" {
		active = strings.TrimSpace(file.Current)
	}
	if !keyVersionPattern.MatchString(active) {
		return nil, errors.New("outbox keyring active version is invalid")
	}
	if _, ok := keys[active]; !ok {
		return nil, errors.New("outbox keyring active version is not present in keys")
	}
	return &Keyring{activeVersion: active, keys: keys}, nil
}

// NewKeyring constructs a versioned keyring from in-memory 32-byte keys.
// Keys are copied so callers cannot mutate the keyring after construction.
func NewKeyring(activeVersion string, keys map[string][]byte) (*Keyring, error) {
	if !keyVersionPattern.MatchString(activeVersion) {
		return nil, errors.New("outbox keyring active version is invalid")
	}
	if len(keys) == 0 {
		return nil, errors.New("outbox keyring contains no keys")
	}
	copied := make(map[string][]byte, len(keys))
	for version, key := range keys {
		if !keyVersionPattern.MatchString(version) {
			return nil, errors.New("outbox keyring contains an invalid key version")
		}
		if len(key) != outboxKeyBytes {
			return nil, fmt.Errorf("outbox key version %q must be %d bytes", version, outboxKeyBytes)
		}
		k := make([]byte, outboxKeyBytes)
		copy(k, key)
		copied[version] = k
	}
	if _, ok := copied[activeVersion]; !ok {
		return nil, errors.New("outbox keyring active version is not present in keys")
	}
	return &Keyring{activeVersion: activeVersion, keys: copied}, nil
}

// ActiveVersion returns the key version used for new encryptions.
func (k *Keyring) ActiveVersion() string {
	return k.activeVersion
}

// Key returns a copy of the key for version, if present.
func (k *Keyring) Key(version string) ([]byte, bool) {
	if k == nil {
		return nil, false
	}
	key, ok := k.keys[version]
	if !ok {
		return nil, false
	}
	out := make([]byte, len(key))
	copy(out, key)
	return out, true
}

// AAD contains the exact persisted values bound to an outbox ciphertext.
// Every field is supplied by the API before encryption and reconstructed from
// authoritative database rows before decryption.
type AAD struct {
	KeyVersion     string
	OutboxID       string
	InvitationID   string
	OrganisationID string
	TokenHash      [32]byte
	Email          string
	Role           string
	CreatedAt      time.Time
	ExpiresAt      time.Time
}

// Encode produces a canonical length-prefixed byte representation so that no
// two distinct field tuples can produce the same AAD.
func (a AAD) Encode() []byte {
	var buf bytes.Buffer
	writeField := func(s string) {
		_ = binary.Write(&buf, binary.BigEndian, uint32(len(s)))
		buf.WriteString(s)
	}
	writeField(outboxAADDomain)
	writeField(a.KeyVersion)
	writeField(a.OutboxID)
	writeField(a.InvitationID)
	writeField(a.OrganisationID)
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(a.TokenHash)))
	buf.Write(a.TokenHash[:])
	writeField(a.Email)
	writeField(a.Role)
	_ = binary.Write(&buf, binary.BigEndian, a.CreatedAt.UTC().UnixMicro())
	_ = binary.Write(&buf, binary.BigEndian, a.ExpiresAt.UTC().UnixMicro())
	return buf.Bytes()
}

// NewUUID generates a random RFC 4122 version 4 UUID string.
func NewUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate outbox uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // UUID version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func validateInvitationTokenString(token string) error {
	if len(token) != invitationTokenStrBytes {
		return ErrOutboxPayloadInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) != invitationTokenBytes || base64.RawURLEncoding.EncodeToString(raw) != token {
		return ErrOutboxPayloadInvalid
	}
	return nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != outboxKeyBytes {
		return nil, ErrOutboxKeyUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// EncryptInvitationToken encrypts the exact base64url invitation token string
// with AES-256-GCM and a fresh crypto/rand nonce, returning nonce||ciphertext.
func EncryptInvitationToken(keyring *Keyring, aad AAD, token string) ([]byte, string, error) {
	if err := validateInvitationTokenString(token); err != nil {
		return nil, "", err
	}
	version := aad.KeyVersion
	key, ok := keyring.Key(version)
	if !ok {
		return nil, "", ErrOutboxKeyUnavailable
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, "", err
	}
	nonce := make([]byte, outboxNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return nil, "", fmt.Errorf("generate outbox nonce: %w", err)
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(token), aad.Encode())
	if len(ciphertext) != EncryptedTokenBytes {
		return nil, "", ErrOutboxPayloadInvalid
	}
	return ciphertext, version, nil
}

// DecryptInvitationToken recovers the exact base64url invitation token string
// using the key version stored with the outbox row. AAD binds the ciphertext
// to its persisted row; any mismatch is a permanent per-row failure.
func DecryptInvitationToken(keyring *Keyring, aad AAD, keyVersion string, ciphertext []byte) (string, error) {
	aad.KeyVersion = keyVersion
	key, ok := keyring.Key(keyVersion)
	if !ok {
		return "", ErrOutboxKeyUnavailable
	}
	if len(ciphertext) != EncryptedTokenBytes {
		return "", ErrOutboxPayloadInvalid
	}
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := ciphertext[:outboxNonceBytes]
	plaintext, err := gcm.Open(nil, nonce, ciphertext[outboxNonceBytes:], aad.Encode())
	if err != nil {
		return "", ErrOutboxPayloadInvalid
	}
	token := string(plaintext)
	if err := validateInvitationTokenString(token); err != nil {
		return "", err
	}
	return token, nil
}
