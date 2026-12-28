package database

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	_ "github.com/golang-migrate/migrate/v4/source/file"
)

// NewMigrator returns a migrator for the versioned SQL files in dir, run
// against the database described by cfg. The caller must call Close on the
// returned migrator when finished.
func NewMigrator(cfg Config, dir string) (*migrate.Migrate, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve migrations directory: %w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return nil, fmt.Errorf("migrations directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("migrations path %q is not a directory", absDir)
	}

	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", sanitizeError(err, cfg.URL))
	}
	u.Scheme = "pgx5"
	migrateURL := u.String()

	m, err := migrate.New("file://"+filepath.ToSlash(absDir), migrateURL)
	if err != nil {
		return nil, fmt.Errorf("initialize migrator: %w", sanitizeError(err, cfg.URL, migrateURL))
	}
	return m, nil
}
