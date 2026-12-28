package auth

import (
	"strings"
	"testing"
)

func TestNormalizeEmail(t *testing.T) {
	valid := []struct {
		name string
		in   string
		want string
	}{
		{"trimmed", "  user@example.com\t", "user@example.com"},
		{"case preserved", "User.Name+Tag@Example.COM", "User.Name+Tag@Example.COM"},
		{"short domain", "a@b", "a@b"},
		{"unicode local", "üser@example.com", "üser@example.com"},
		{"max length", strings.Repeat("a", 242) + "@example.com", strings.Repeat("a", 242) + "@example.com"},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeEmail(tc.in)
			if err != nil {
				t.Fatalf("normalizeEmail() error = %v", err)
			}
			if got != tc.want {
				t.Errorf("normalizeEmail() = %q, want %q", got, tc.want)
			}
		})
	}

	invalid := map[string]string{
		"empty":          "",
		"whitespace":     "   ",
		"no at":          "userexample.com",
		"double at":      "a@@b.com",
		"missing local":  "@example.com",
		"missing domain": "user@",
		"internal space": "us er@example.com",
		"domain space":   "user@exa mple.com",
		"newline":        "user\n@example.com",
		"control":        "user\x00@example.com",
		"too long":       strings.Repeat("a", 243) + "@example.com",
		"invalid utf8":   string([]byte{0xff, '@', 'b'}),
	}
	for name, input := range invalid {
		t.Run(name, func(t *testing.T) {
			if got, err := normalizeEmail(input); err == nil || got != "" {
				t.Errorf("normalizeEmail(%q) = (%q, %v), want validation error", input, got, err)
			} else if !IsValidationError(err) {
				t.Errorf("normalizeEmail(%q) error = %T, want *ValidationError", input, err)
			}
		})
	}
}

func TestNormalizeDisplayName(t *testing.T) {
	got, err := normalizeDisplayName("  Ada Lovelace  ")
	if err != nil || got != "Ada Lovelace" {
		t.Errorf("normalizeDisplayName() = (%q, %v), want (Ada Lovelace, nil)", got, err)
	}
	invalid := map[string]string{
		"empty":      "",
		"whitespace": "  \t ",
		"control":    "Ada\nLovelace",
		"too long":   strings.Repeat("a", 201),
		"invalid":    string([]byte{0xff}),
	}
	for name, input := range invalid {
		t.Run(name, func(t *testing.T) {
			if _, err := normalizeDisplayName(input); !IsValidationError(err) {
				t.Errorf("normalizeDisplayName(%q) error = %v, want ValidationError", input, err)
			}
		})
	}
}

func TestValidateNewPassword(t *testing.T) {
	valid := []string{
		"twelve chars",
		"            a",
		strings.Repeat("a", 128),
		strings.Repeat("😀", 128),
	}
	for _, password := range valid {
		if err := validateNewPassword(password); err != nil {
			t.Errorf("validateNewPassword(%q...) error = %v, want nil", password[:min(len(password), 12)], err)
		}
	}
	invalid := map[string]string{
		"empty":      "",
		"short":      "elevenchars",
		"too long":   strings.Repeat("a", 129),
		"whitespace": "            ",
		"invalid":    string([]byte{0xff, 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i', 'j', 'k', 'l'}),
	}
	for name, password := range invalid {
		t.Run(name, func(t *testing.T) {
			if err := validateNewPassword(password); !IsValidationError(err) {
				t.Errorf("validateNewPassword() error = %v, want ValidationError", err)
			}
		})
	}
}

func TestValidateLoginPassword(t *testing.T) {
	if err := validateLoginPassword("any-nonempty-password"); err != nil {
		t.Errorf("validateLoginPassword(valid) error = %v", err)
	}
	for name, input := range map[string]string{
		"empty":    "",
		"too long": strings.Repeat("a", 129),
		"invalid":  string([]byte{0xff}),
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateLoginPassword(input); !IsValidationError(err) {
				t.Errorf("validateLoginPassword() error = %v, want ValidationError", err)
			}
		})
	}
}
