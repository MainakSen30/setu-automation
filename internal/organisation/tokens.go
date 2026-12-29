package organisation

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
)

const invitationTokenBytes = 32

// generateInvitationToken returns a cryptographically random opaque token
// encoded as base64url without padding.
func generateInvitationToken() (string, error) {
	b := make([]byte, invitationTokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// hashInvitationToken returns the SHA-256 digest stored for an invitation
// token. SHA-256 is used as a lookup hash for a high-entropy token.
func hashInvitationToken(token string) [32]byte {
	return sha256.Sum256([]byte(token))
}
