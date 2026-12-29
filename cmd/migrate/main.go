// Command migrate applies and rolls back Setu's versioned SQL migrations.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/golang-migrate/migrate/v4"

	"example.com/setu/internal/platform/database"
)

const usage = `Usage: migrate [-path DIR] <command> [arguments]

Apply and roll back Setu database migrations. Requires SETU_MIGRATION_DATABASE_URL.

Commands:
  up [N]         Apply all pending migrations, or the next N migrations
  down N         Roll back the last N migrations (N is required)
  version        Print the current migration version
  force VERSION  Set the migration version without running SQL (recovery only;
                 use -1 to clear the version)

Flags:
  -path DIR      Directory containing migration files (default "migrations")
`

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	path := fs.String("path", "migrations", "directory containing migration files")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
	}
	cmd, err := parseCommand(rest)
	if err != nil {
		return err
	}

	cfg, err := database.LoadMigrationConfig()
	if err != nil {
		return err
	}

	m, err := database.NewMigrator(cfg, *path)
	if err != nil {
		return redacted(err, cfg)
	}

	cmdErr := runCommand(m, cmd, stdout)
	srcErr, dbErr := m.Close()
	if cmdErr != nil {
		return redacted(cmdErr, cfg)
	}
	if err := errors.Join(srcErr, dbErr); err != nil {
		return redacted(fmt.Errorf("close migrator: %w", err), cfg)
	}
	return nil
}

type command struct {
	name    string
	steps   int // up: 0 means all pending; down: positive number of migrations
	version int // force
}

// parseCommand validates arguments before any database connection is opened.
func parseCommand(args []string) (command, error) {
	if len(args) == 0 {
		return command{}, errors.New("missing command")
	}
	name, rest := args[0], args[1:]
	switch name {
	case "up":
		if len(rest) > 1 {
			return command{}, errors.New("up accepts at most one argument: number of migrations")
		}
		if len(rest) == 0 {
			return command{name: name}, nil
		}
		n, err := parsePositiveInt(rest[0], "number of migrations")
		if err != nil {
			return command{}, err
		}
		return command{name: name, steps: n}, nil
	case "down":
		if len(rest) != 1 {
			return command{}, errors.New("down requires a number of migrations")
		}
		n, err := parsePositiveInt(rest[0], "number of migrations")
		if err != nil {
			return command{}, err
		}
		return command{name: name, steps: n}, nil
	case "version":
		if len(rest) != 0 {
			return command{}, errors.New("version takes no arguments")
		}
		return command{name: name}, nil
	case "force":
		if len(rest) != 1 {
			return command{}, errors.New("force requires exactly one argument: version")
		}
		v, err := strconv.Atoi(rest[0])
		if err != nil || v < -1 {
			return command{}, errors.New("version must be a non-negative whole number, or -1 to clear the version")
		}
		return command{name: name, version: v}, nil
	default:
		return command{}, fmt.Errorf("unknown command %q", name)
	}
}

func runCommand(m *migrate.Migrate, cmd command, stdout io.Writer) error {
	switch cmd.name {
	case "up":
		return runUp(m, cmd.steps, stdout)
	case "down":
		return runDown(m, cmd.steps, stdout)
	case "version":
		return printVersion(m, stdout)
	case "force":
		return runForce(m, cmd.version, stdout)
	default:
		return fmt.Errorf("unknown command %q", cmd.name)
	}
}

func runUp(m *migrate.Migrate, steps int, stdout io.Writer) error {
	var err error
	if steps == 0 {
		err = m.Up()
	} else {
		err = m.Steps(steps)
	}
	if errors.Is(err, migrate.ErrNoChange) {
		fmt.Fprintln(stdout, "no change")
		return nil
	}
	if err != nil {
		return fmt.Errorf("migrate up: %w", err)
	}
	return printVersion(m, stdout)
}

func runDown(m *migrate.Migrate, steps int, stdout io.Writer) error {
	if err := m.Steps(-steps); errors.Is(err, migrate.ErrNoChange) {
		fmt.Fprintln(stdout, "no change")
		return nil
	} else if err != nil {
		return fmt.Errorf("migrate down: %w", err)
	}
	return printVersion(m, stdout)
}

func runForce(m *migrate.Migrate, version int, stdout io.Writer) error {
	if err := m.Force(version); err != nil {
		return fmt.Errorf("force version: %w", err)
	}
	fmt.Fprintf(stdout, "forced version %d\n", version)
	return nil
}

func printVersion(m *migrate.Migrate, stdout io.Writer) error {
	v, dirty, err := m.Version()
	if errors.Is(err, migrate.ErrNilVersion) {
		fmt.Fprintln(stdout, "no migrations applied")
		return nil
	}
	if err != nil {
		return fmt.Errorf("read migration version: %w", err)
	}
	if dirty {
		fmt.Fprintf(stdout, "version %d (dirty)\n", v)
		return nil
	}
	fmt.Fprintf(stdout, "version %d\n", v)
	return nil
}

func parsePositiveInt(s, what string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be a positive whole number", what)
	}
	return n, nil
}

func redacted(err error, cfg database.Config) error {
	if err == nil {
		return nil
	}
	return errors.New(cfg.Redact(err.Error()))
}
