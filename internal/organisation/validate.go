package organisation

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxNameLength  = 200
	minSlugLength  = 3
	maxSlugLength  = 63
	maxEmailLength = 254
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

// normaliseInvitationEmail validates an invitation email and returns the
// lowercase canonical value stored by organisation_invitations. It matches the
// basic shape of the users email constraint without provider-specific rules.
func normaliseInvitationEmail(raw string) (string, error) {
	email := strings.TrimSpace(raw)
	if email == "" {
		return "", validationError("email is required")
	}
	if !utf8.ValidString(email) || strings.ContainsRune(email, 0) {
		return "", validationError("email is invalid")
	}
	if utf8.RuneCountInString(email) > maxEmailLength {
		return "", validationError("email is too long")
	}
	if strings.Count(email, "@") != 1 {
		return "", validationError("email is invalid")
	}
	for _, r := range email {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", validationError("email is invalid")
		}
	}
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" {
		return "", validationError("email is invalid")
	}
	return strings.ToLower(email), nil
}

func normaliseInvitationRole(raw string) (Role, error) {
	role := strings.ToLower(strings.TrimSpace(raw))
	switch Role(role) {
	case RoleAdmin:
		return RoleAdmin, nil
	case RoleMember:
		return RoleMember, nil
	case "":
		return "", validationError("role is required")
	case RoleOwner:
		return "", validationError("owner role cannot be invited")
	default:
		return "", validationError("role must be admin or member")
	}
}

func normaliseMemberRole(raw string) (Role, error) {
	role := strings.ToLower(strings.TrimSpace(raw))
	switch Role(role) {
	case RoleAdmin:
		return RoleAdmin, nil
	case RoleMember:
		return RoleMember, nil
	case "":
		return "", validationError("role is required")
	case RoleOwner:
		return "", validationError("role cannot be changed to owner; use ownership transfer")
	default:
		return "", validationError("role must be admin or member")
	}
}

func normaliseUUID(raw, what string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", validationError(what + " id is required")
	}
	if !uuidPattern.MatchString(id) {
		return "", validationError(what + " id is invalid")
	}
	return strings.ToLower(id), nil
}
