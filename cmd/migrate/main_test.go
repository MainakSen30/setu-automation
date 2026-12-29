package main

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
)

func TestParseCommand(t *testing.T) {
	cases := []struct {
		args []string
		want command
	}{
		{args: []string{"up"}, want: command{name: "up"}},
		{args: []string{"up", "2"}, want: command{name: "up", steps: 2}},
		{args: []string{"down", "1"}, want: command{name: "down", steps: 1}},
		{args: []string{"version"}, want: command{name: "version"}},
		{args: []string{"force", "-1"}, want: command{name: "force", version: -1}},
		{args: []string{"force", "3"}, want: command{name: "force", version: 3}},
	}

	for _, tc := range cases {
		got, err := parseCommand(tc.args)
		if err != nil {
			t.Errorf("parseCommand(%q) error = %v", tc.args, err)
			continue
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("parseCommand(%q) = %+v, want %+v", tc.args, got, tc.want)
		}
	}
}

func TestRunArgumentErrors(t *testing.T) {
	// Argument errors must be reported before configuration or a connection
	// is attempted, so no database URL is needed here.
	t.Setenv("SETU_MIGRATION_DATABASE_URL", "")

	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing command", args: nil, want: "missing command"},
		{name: "unknown command", args: []string{"bogus"}, want: "unknown command"},
		{name: "up too many arguments", args: []string{"up", "1", "2"}, want: "up accepts at most one"},
		{name: "up zero", args: []string{"up", "0"}, want: "positive whole number"},
		{name: "up not a number", args: []string{"up", "one"}, want: "positive whole number"},
		{name: "down missing count", args: []string{"down"}, want: "down requires"},
		{name: "down zero", args: []string{"down", "0"}, want: "positive whole number"},
		{name: "version extra argument", args: []string{"version", "1"}, want: "version takes no arguments"},
		{name: "force missing version", args: []string{"force"}, want: "force requires"},
		{name: "force not a number", args: []string{"force", "abc"}, want: "version must be"},
		{name: "force below -1", args: []string{"force", "-2"}, want: "version must be"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := run(tc.args, &stdout, &stderr)
			if err == nil {
				t.Fatal("run() error = nil, want error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want substring %q", err, tc.want)
			}
		})
	}
}

func TestRunRequiresMigrationDatabaseURL(t *testing.T) {
	t.Setenv("SETU_DATABASE_URL", "postgres://setu:local-secret@localhost:5432/setu?sslmode=disable")
	t.Setenv("SETU_MIGRATION_DATABASE_URL", "")

	var stdout, stderr bytes.Buffer
	err := run([]string{"version"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "SETU_MIGRATION_DATABASE_URL") {
		t.Fatalf("run() error = %v, want mention of SETU_MIGRATION_DATABASE_URL", err)
	}
}

func TestRunRedactsDatabasePassword(t *testing.T) {
	const secret = "s3cr3t-password"
	t.Setenv("SETU_MIGRATION_DATABASE_URL", "postgres://setu:"+secret+"@localhost:notaport/setu")

	var stdout, stderr bytes.Buffer
	err := run([]string{"version"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("run() error = nil, want error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error leaks password: %q", err)
	}
	if !strings.Contains(err.Error(), "<redacted") {
		t.Errorf("error = %q, want redaction marker", err)
	}
}

func TestRunHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"-h"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(-h) error = %v, want nil", err)
	}
	if !strings.Contains(stderr.String(), "Usage: migrate") {
		t.Errorf("stderr = %q, want usage text", stderr.String())
	}
}
