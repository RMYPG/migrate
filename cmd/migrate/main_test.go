package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RMYPG/migrate/internal/postgrestest"
)

func directory(t *testing.T, sql string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "0001_a.sql"), []byte("-- +goose Up\n"+sql), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func execute(t *testing.T, address string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(t.Context(), args, func(string) string { return address }, &out)
	return out.String(), err
}

func TestRun(t *testing.T) {
	db := postgrestest.New(t)
	dir := directory(t, "CREATE TABLE a AS SELECT current_setting('lock_timeout') l, current_setting('statement_timeout') s;")
	out, err := execute(t, db.URL(postgrestest.Owner), "-dir", dir)
	if err != nil || out != "applied 0001_a\n" {
		t.Fatalf("%q, %v", out, err)
	}
	var limits string
	if err := db.Connect(t, postgrestest.Owner).QueryRow(t.Context(), "SELECT l || ' ' || s FROM a").Scan(&limits); err != nil {
		t.Fatal(err)
	}
	if limits != "5s 5min" {
		t.Errorf("limits %q", limits)
	}
	if out, err = execute(t, db.URL(postgrestest.Owner), "-dir", dir); err != nil || out != "nothing to apply\n" {
		t.Errorf("%q, %v", out, err)
	}
}

// A waiting migration holds up everyone who comes after it, so it gives up.
func TestGivesUpOnALock(t *testing.T) {
	db := postgrestest.New(t)
	reader := db.Connect(t, postgrestest.Owner)
	for _, statement := range []string{"CREATE TABLE b(i int)", "BEGIN", "SELECT * FROM b"} {
		if _, err := reader.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	}
	_, err := execute(t, db.URL(postgrestest.Owner), "-dir", directory(t, "ALTER TABLE b ADD COLUMN j int;"), "-lock-timeout", "200ms")
	if err == nil || !strings.Contains(err.Error(), "lock timeout") {
		t.Errorf("got %v", err)
	}
}

func TestRefusesAnAddressItCannotTrust(t *testing.T) {
	dir := directory(t, "SELECT 1;")
	for address, reason := range map[string]string{
		"":                                      "DATABASE_URL: not set",
		"postgres://o:hunter2@db.example.com/x": "certificate",
		"postgres://o:hunter2@db.example.com/x?sslmode=disable":   "certificate",
		"postgres://o:hunter2@db.example.com/x?sslmode=require":   "certificate",
		"postgres://o:hunter2@db.example.com/x?sslmode=verify-ca": "certificate",
		"postgres://o:hunter2@127.0.0.1,db.example.com/x":         "certificate",
		"host=db.example.com password=hunter2":                    "not a postgres:// URL",
		"postgres://o:hunter2@db.example.com:port/x":              "not a postgres:// URL",
		"postgres://o:hunter2@db.example.com/x?sslmode=hunter3":   "sslmode",
		// Passwords that were not encoded.
		"postgres://o:pre@hunter2@db.example.com/x?sslmode=verify-full":   "percent-encoded",
		"postgres://o:/hunter2@db.example.com/x?sslmode=verify-full":      "percent-encoded",
		"postgres://o:47/hunter2@db.example.com/x?sslmode=verify-full":    "percent-encoded",
		"postgres://o:ab@cd/hunter2@db.example.com/x?sslmode=verify-full": "percent-encoded",
		"postgres://o:47?hunter2@db.example.com/x?sslmode=verify-full":    "percent-encoded",
		"postgres://o:47#hunter2@db.example.com/x?sslmode=verify-full":    "percent-encoded",
		"postgres://o:pre%40hunter2@db.example.com/x?sslmode=disable":     "certificate",
		"postgres://o:hunter2%zz@db.example.com/x":                        "not a postgres:// URL",
	} {
		_, err := execute(t, address, "-dir", dir)
		if err == nil || !strings.Contains(err.Error(), reason) {
			t.Errorf("%q: got %v, want %q", address, err, reason)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error shows the password: %v", err)
		}
	}
}

func TestDoesNotRepeatAnArgument(t *testing.T) {
	_, err := execute(t, "", "postgres://o:hunter2@db.example.com/x")
	if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Errorf("got %v", err)
	}
}

// The password stays out of the errors of a database that doesn't answer, too.
func TestAnUnreachableDatabase(t *testing.T) {
	_, err := execute(t, "postgres://o:hunter2@127.0.0.1:1/x?connect_timeout=1", "-dir", directory(t, "SELECT 1;"))
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("got %v", err)
	}
}

func TestVerifiesAnAddressItCanTrust(t *testing.T) {
	if _, err := configuration("postgres://o:hunter2@db.example.com/x?sslmode=verify-full"); err != nil {
		t.Error(err)
	}
}
