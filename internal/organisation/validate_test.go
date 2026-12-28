package organisation

import (
	"strings"
	"testing"
)

func TestNormaliseName(t *testing.T) {
	valid := map[string]string{
		"ordinary":         "Acme Manufacturing",
		"trims whitespace": "  Acme Manufacturing  ",
		"unicode":          "Café Works",
		"200 runes":        strings.Repeat("é", 200),
	}
	for name, raw := range valid {
		t.Run(name, func(t *testing.T) {
			got, err := normaliseName(raw)
			if err != nil {
				t.Fatalf("normaliseName(%q) error = %v", raw, err)
			}
			if got != strings.TrimSpace(raw) {
				t.Errorf("normaliseName(%q) = %q, want trimmed input", raw, got)
			}
		})
	}

	invalid := map[string]string{
		"empty":          "",
		"whitespace":     "   \t\n",
		"nul":            "Acme\x00Corp",
		"control char":   "Acme\nCorp",
		"invalid utf8":   string([]byte{0xff, 0xfe}),
		"over 200 runes": strings.Repeat("é", 201),
	}
	for name, raw := range invalid {
		t.Run(name, func(t *testing.T) {
			_, err := normaliseName(raw)
			if !IsValidationError(err) {
				t.Fatalf("normaliseName(%q) error = %v, want *ValidationError", raw, err)
			}
		})
	}
}

func TestCanonicaliseSlug(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "plain", raw: "acme", want: "acme"},
		{name: "digits", raw: "plant-42", want: "plant-42"},
		{name: "trims and lowercases", raw: "  Acme-Manufacturing  ", want: "acme-manufacturing"},
		{name: "underscore to hyphen", raw: "ACME_CORP", want: "acme-corp"},
		{name: "spaces to hyphen", raw: "Acme  Manufacturing", want: "acme-manufacturing"},
		{name: "collapses and trims hyphens", raw: "---Acme---Corp---", want: "acme-corp"},
		{name: "collapses double hyphen", raw: "a--b", want: "a-b"},
		{name: "minimum length", raw: "a1b", want: "a1b"},
		{name: "maximum length", raw: strings.Repeat("a", 63), want: strings.Repeat("a", 63)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := canonicaliseSlug(tt.raw)
			if err != nil {
				t.Fatalf("canonicaliseSlug(%q) error = %v", tt.raw, err)
			}
			if got != tt.want {
				t.Errorf("canonicaliseSlug(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}

	invalid := map[string]string{
		"empty":               "",
		"whitespace":          "   ",
		"too short":           "ab",
		"only punctuation":    "---",
		"too long":            strings.Repeat("a", 64),
		"too long after trim": strings.Repeat("a", 64) + "----",
		"symbol":              "acme!",
		"slash":               "acme/corp",
		"dot":                 "acme.corp",
		"at sign":             "acme@corp",
		"non ascii":           "acmé",
		"nul":                 "acme\x00corp",
		"invalid utf8":        string([]byte{0xff, 0xfe, 0xfd}),
	}
	for name, raw := range invalid {
		t.Run(name, func(t *testing.T) {
			_, err := canonicaliseSlug(raw)
			if !IsValidationError(err) {
				t.Fatalf("canonicaliseSlug(%q) error = %v, want *ValidationError", raw, err)
			}
		})
	}
}

func TestNewServiceRequiresPool(t *testing.T) {
	if _, err := NewService(nil); err == nil {
		t.Fatal("NewService(nil) error = nil, want error")
	}
}
