package organisation

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	envInvitationTTL = "SETU_INVITATION_TTL"
	// DefaultInvitationTTL is the default invitation lifetime.
	DefaultInvitationTTL = 7 * 24 * time.Hour
	// MaxInvitationTTL bounds invitation lifetimes in both application config
	// and the database functions.
	MaxInvitationTTL = 30 * 24 * time.Hour
)

// LoadInvitationTTL reads SETU_INVITATION_TTL as a Go duration. It defaults to
// DefaultInvitationTTL and rejects non-positive or over-long lifetimes.
func LoadInvitationTTL() (time.Duration, error) {
	ttl := DefaultInvitationTTL
	if v := strings.TrimSpace(os.Getenv(envInvitationTTL)); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return 0, fmt.Errorf("%s must be a Go duration such as 168h", envInvitationTTL)
		}
		ttl = d
	}
	if err := validateInvitationTTL(ttl); err != nil {
		return 0, err
	}
	return ttl, nil
}

func validateInvitationTTL(ttl time.Duration) error {
	if ttl <= 0 || ttl > MaxInvitationTTL {
		return fmt.Errorf("%s must be greater than zero and at most %s", envInvitationTTL, MaxInvitationTTL)
	}
	return nil
}
