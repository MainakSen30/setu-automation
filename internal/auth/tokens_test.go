package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

func TestGenerateToken(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 32; i++ {
		token, err := generateToken()
		if err != nil {
			t.Fatalf("generateToken() error = %v", err)
		}
		if len(token) != 43 {
			t.Fatalf("len(token) = %d, want 43", len(token))
		}
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			t.Fatalf("decode token: %v", err)
		}
		if len(raw) != 32 {
			t.Fatalf("decoded bytes = %d, want 32 (256 bits)", len(raw))
		}
		if bytes.Equal(raw, make([]byte, 32)) {
			t.Fatal("token decoded to all zero bytes")
		}
		if seen[token] {
			t.Fatal("generateToken() returned a duplicate token")
		}
		seen[token] = true
	}
}

func TestHashToken(t *testing.T) {
	token := "test-opaque-token"
	got := hashToken(token)
	want := sha256.Sum256([]byte(token))
	if got != want {
		t.Errorf("hashToken() = %x, want %x", got, want)
	}
	if len(got) != 32 {
		t.Errorf("len(hashToken()) = %d, want 32", len(got))
	}
	if other := hashToken(token + "x"); other == got {
		t.Error("different tokens produced the same hash")
	}
}
