package organisation

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxNameLength = 200
	minSlugLength = 3
	maxSlugLength = 63
)

func normaliseName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", validationError("organisation name is required")
	}
	if !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return "", validationError("organisation name is invalid")
	}
	if utf8.RuneCountInString(name) > maxNameLength {
		return "", validationError("organisation name is too long")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", validationError("organisation name is invalid")
		}
	}
	return name, nil
}

// canonicaliseSlug applies a predictable canonical form that satisfies the
// organisations_slug_format_check database constraint: lower-case ASCII
// letters/digits separated by single hyphens, trimmed, 3-63 characters.
func canonicaliseSlug(raw string) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", validationError("organisation slug is invalid")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", validationError("organisation slug is required")
	}

	var b strings.Builder
	lastHyphen := false
	for _, r := range trimmed {
		switch {
		case r >= 'A' && r <= 'Z':
			b.WriteByte(byte(r - 'A' + 'a'))
			lastHyphen = false
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastHyphen = false
		case r == '-' || r == '_' || unicode.IsSpace(r):
			if b.Len() > 0 && !lastHyphen {
				b.WriteByte('-')
				lastHyphen = true
			}
		default:
			return "", validationError("organisation slug may only contain letters, numbers, spaces, underscores or hyphens")
		}
	}

	slug := strings.TrimRight(b.String(), "-")
	if len(slug) < minSlugLength || len(slug) > maxSlugLength {
		return "", validationError("organisation slug must be between 3 and 63 characters")
	}
	return slug, nil
}
