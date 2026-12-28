package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

const tokenBytes = 32 // 256 bits of entropy

// generateToken returns a cryptographically random opaque token encoded as
// base64url without padding.
func generateToken() (string, error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// hashToken returns the SHA-256 digest stored in PostgreSQL for an opaque
// high-entropy token. SHA-256 is used as a lookup/index hash, not as a
// password-hashing function.
func hashToken(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}
