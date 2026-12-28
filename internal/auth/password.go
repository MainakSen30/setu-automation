package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// ErrInvalidPasswordHash indicates that an encoded password hash is malformed
// or outside the accepted parameter bounds. The error never includes the hash.
var ErrInvalidPasswordHash = errors.New("invalid password hash")

// ErrPasswordHashingBusy indicates that the bounded concurrent-verification
// capacity is in use; callers should ask the client to retry later.
var ErrPasswordHashingBusy = errors.New("password hashing capacity reached")

// maxConcurrentPasswordHashes bounds simultaneous Argon2id derivations so a
// burst of login or registration attempts cannot exhaust memory and CPU.
// At 64 MiB per derivation this caps password-hashing memory near 256 MiB.
const maxConcurrentPasswordHashes = 4

// PasswordParams are the Argon2id parameters embedded in encoded hashes.
type PasswordParams struct {
	Memory      uint32 // KiB
	Iterations  uint32
	Parallelism uint8
	SaltLength  uint32
	KeyLength   uint32
}

const (
	defaultMemory      = 64 * 1024 // 64 MiB
	defaultIterations  = 3
	defaultParallelism = 2
	defaultSaltLength  = 16
	defaultKeyLength   = 32

	minMemory      = 8 * 1024
	maxMemory      = 512 * 1024
	minIterations  = 1
	maxIterations  = 16
	minParallelism = 1
	maxParallelism = 16
	minSaltLength  = 8
	maxSaltLength  = 64
	minKeyLength   = 16
	maxKeyLength   = 64
)

// DefaultPasswordParams returns the production Argon2id parameters:
// 64 MiB memory, 3 iterations, parallelism 2, 16-byte salt and 32-byte key.
func DefaultPasswordParams() PasswordParams {
	return PasswordParams{
		Memory:      defaultMemory,
		Iterations:  defaultIterations,
		Parallelism: defaultParallelism,
		SaltLength:  defaultSaltLength,
		KeyLength:   defaultKeyLength,
	}
}

// PasswordHasher hashes and verifies passwords using Argon2id and PHC-style
// strings: $argon2id$v=19$m=65536,t=3,p=2$<salt>$<hash>.
type PasswordHasher struct {
	params PasswordParams
	slots  chan struct{}
}

// NewPasswordHasher returns a hasher configured with DefaultPasswordParams.
func NewPasswordHasher() *PasswordHasher {
	return newPasswordHasher(DefaultPasswordParams())
}

func newPasswordHasher(params PasswordParams) *PasswordHasher {
	return &PasswordHasher{
		params: params,
		slots:  make(chan struct{}, maxConcurrentPasswordHashes),
	}
}

func (h *PasswordHasher) acquireSlot() error {
	select {
	case h.slots <- struct{}{}:
		return nil
	default:
		return ErrPasswordHashingBusy
	}
}

func (h *PasswordHasher) releaseSlot() {
	<-h.slots
}

// Hash returns an encoded Argon2id hash with a fresh random salt. Passwords
// should already be validated by the caller; this method hashes any string.
func (h *PasswordHasher) Hash(password string) (string, error) {
	if err := validateParams(h.params); err != nil {
		return "", err
	}
	if err := h.acquireSlot(); err != nil {
		return "", err
	}
	defer h.releaseSlot()

	salt := make([]byte, h.params.SaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	key := argon2.IDKey(
		[]byte(password),
		salt,
		h.params.Iterations,
		h.params.Memory,
		h.params.Parallelism,
		h.params.KeyLength,
	)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version,
		h.params.Memory,
		h.params.Iterations,
		h.params.Parallelism,
		enc.EncodeToString(salt),
		enc.EncodeToString(key),
	), nil
}

// Verify checks password against an encoded Argon2id hash using the parameters
// embedded in the hash. Malformed hashes return ErrInvalidPasswordHash. A
// well-formed but non-matching hash returns false with a nil error.
func (h *PasswordHasher) Verify(password, encoded string) (bool, error) {
	params, salt, expected, err := decodePasswordHash(encoded)
	if err != nil {
		return false, ErrInvalidPasswordHash
	}
	if err := h.acquireSlot(); err != nil {
		return false, err
	}
	defer h.releaseSlot()

	derived := argon2.IDKey(
		[]byte(password),
		salt,
		params.Iterations,
		params.Memory,
		params.Parallelism,
		uint32(len(expected)),
	)
	return subtle.ConstantTimeCompare(derived, expected) == 1, nil
}

func validateParams(p PasswordParams) error {
	if p.Memory < minMemory || p.Memory > maxMemory {
		return errors.New("argon2id memory parameter out of range")
	}
	if p.Iterations < minIterations || p.Iterations > maxIterations {
		return errors.New("argon2id iterations parameter out of range")
	}
	if p.Parallelism < minParallelism || p.Parallelism > maxParallelism {
		return errors.New("argon2id parallelism parameter out of range")
	}
	if p.SaltLength < minSaltLength || p.SaltLength > maxSaltLength {
		return errors.New("argon2id salt length out of range")
	}
	if p.KeyLength < minKeyLength || p.KeyLength > maxKeyLength {
		return errors.New("argon2id key length out of range")
	}
	return nil
}

func decodePasswordHash(encoded string) (PasswordParams, []byte, []byte, error) {
	var zero PasswordParams
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return zero, nil, nil, ErrInvalidPasswordHash
	}
	if parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return zero, nil, nil, ErrInvalidPasswordHash
	}

	// Require the exact parameter order written by Hash; reject duplicates,
	// unknown keys, trailing data or unreasonable costs.
	fields := strings.Split(parts[3], ",")
	if len(fields) != 3 ||
		!strings.HasPrefix(fields[0], "m=") ||
		!strings.HasPrefix(fields[1], "t=") ||
		!strings.HasPrefix(fields[2], "p=") {
		return zero, nil, nil, ErrInvalidPasswordHash
	}
	memory, err := parseUint32(fields[0][2:])
	if err != nil {
		return zero, nil, nil, ErrInvalidPasswordHash
	}
	iterations, err := parseUint32(fields[1][2:])
	if err != nil {
		return zero, nil, nil, ErrInvalidPasswordHash
	}
	parallelism, err := parseUint32(fields[2][2:])
	if err != nil || parallelism > 255 {
		return zero, nil, nil, ErrInvalidPasswordHash
	}
	params := PasswordParams{
		Memory:      memory,
		Iterations:  iterations,
		Parallelism: uint8(parallelism),
	}
	if err := validateParams(PasswordParams{
		Memory:      memory,
		Iterations:  iterations,
		Parallelism: uint8(parallelism),
		// Bounds for salt/key are validated after decoding below.
		SaltLength: minSaltLength,
		KeyLength:  minKeyLength,
	}); err != nil {
		return zero, nil, nil, ErrInvalidPasswordHash
	}

	enc := base64.RawStdEncoding.Strict()
	salt, err := enc.DecodeString(parts[4])
	if err != nil || len(salt) < minSaltLength || len(salt) > maxSaltLength {
		return zero, nil, nil, ErrInvalidPasswordHash
	}
	key, err := enc.DecodeString(parts[5])
	if err != nil || len(key) < minKeyLength || len(key) > maxKeyLength {
		return zero, nil, nil, ErrInvalidPasswordHash
	}
	params.SaltLength = uint32(len(salt))
	params.KeyLength = uint32(len(key))
	return params, salt, key, nil
}

func parseUint32(s string) (uint32, error) {
	if s == "" {
		return 0, errors.New("empty integer")
	}
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, err
	}
	return uint32(n), nil
}
