// Package migrate brings a PostgreSQL database up to date with an application's
// SQL files. goose applies them. This package adds what goose's own command
// doesn't do: one run at a time, only as the role that owns the database, and
// never past a file that changed after it was applied.
//
// goose keeps its history as it always does, so its own command can go on with
// the same database.
package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strings"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// A Result is what a run did.
type Result struct {
	// Applied names the migrations this run applied, in order.
	Applied []string
}

// lockSeconds is how long a run waits for another one to end.
const lockSeconds = 300

// Up applies the files at the top of files that the database behind db does not
// have yet, each in a transaction of its own. After an error, Result still says
// what was applied before it. A database that has more than files is left alone,
// so an older version of an application can come back.
func Up(ctx context.Context, db *sql.DB, files fs.FS) (Result, error) {
	var result Result
	all, err := read(files)
	if err != nil {
		return result, err
	}
	if err := checkOwner(ctx, db); err != nil {
		return result, err
	}
	history, err := newStore(all)
	if err != nil {
		return result, err
	}
	// Tries once a second. It holds the lock on the connection that migrates, so
	// the lock can't outlive the migration, nor the migration the lock.
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockTimeout(1, lockSeconds))
	if err != nil {
		return result, err
	}
	provider, err := goose.NewProvider(goose.DialectCustom, db, files,
		goose.WithStore(history), goose.WithSessionLocker(locker), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return result, err
	}
	done, err := provider.Up(ctx)
	var partial *goose.PartialError
	if errors.As(err, &partial) {
		done = partial.Applied
		err = fmt.Errorf("%s: %w", name(partial.Failed.Source.Path), partial.Err)
	}
	for _, m := range done {
		result.Applied = append(result.Applied, name(m.Source.Path))
	}
	return result, err
}

// checkOwner refuses to run as anyone but the database's owner, since tables
// belong to whoever creates them.
func checkOwner(ctx context.Context, db *sql.DB) error {
	var user, owner string
	err := db.QueryRowContext(ctx, `SELECT current_user, pg_get_userbyid(datdba)
		FROM pg_database WHERE datname = current_database()`).Scan(&user, &owner)
	if err != nil {
		return err
	}
	if user != owner {
		return fmt.Errorf("connected as %s, but %s owns the database, and tables belong to whoever creates them", user, owner)
	}
	return nil
}

var (
	fileName = regexp.MustCompile(`^[0-9]{4}_[a-z0-9_]*[a-z0-9]\.sql$`)
	// goose reads every comment line with +goose in it, in any case.
	gooseLine = regexp.MustCompile(`(?m)^[ \t]*--.*\+goose[ \t]*(.*?)[ \t\r]*$`)
	comment   = regexp.MustCompile(`(?s)/\*.*?\*/|--[^\n]*`)
	// A function's body, which may have a COMMIT of its own.
	body = regexp.MustCompile(`(?s)-- \+goose StatementBegin.*?-- \+goose StatementEnd`)
	// END does the same as COMMIT, but also ends a CASE. See store.Insert.
	endOfTransaction = regexp.MustCompile(
		`(?im)(?:^|;)\s*(?:commit|rollback|abort)(?:\s+(?:work|transaction))?(?:\s+and\s+(?:no\s+)?chain)?\s*;`)
)

// migrations are an application's files, the first being number 1.
type migrations []migration

type migration struct {
	name string
	// digest is the SHA-256 of the file.
	digest string
}

func name(file string) string { return strings.TrimSuffix(path.Base(file), ".sql") }

// read returns the migrations in files, if each follows the rules.
func read(files fs.FS) (migrations, error) {
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return nil, err
	}
	var all migrations
	for _, entry := range entries {
		file := entry.Name()
		switch strings.ToLower(path.Ext(file)) {
		case ".sql":
		case ".go":
			return nil, fmt.Errorf("%s: a migration is SQL", file)
		default:
			continue
		}
		if !fileName.MatchString(file) {
			return nil, fmt.Errorf("%s: a migration is named like 0001_first_tables.sql", file)
		}
		if number := len(all) + 1; !strings.HasPrefix(file, fmt.Sprintf("%04d_", number)) {
			return nil, fmt.Errorf("%s is not number %d: the numbers have no gap and none twice", file, number)
		}
		content, err := fs.ReadFile(files, file)
		if err != nil {
			return nil, err
		}
		if err := checkContent(string(content)); err != nil {
			return nil, fmt.Errorf("%s %w", file, err)
		}
		all = append(all, migration{name: name(file), digest: digest(content)})
	}
	if len(all) == 0 {
		return nil, errors.New("no migrations: is this the right directory?")
	}
	return all, nil
}

// checkContent refuses what goose would accept and this package can't: anything
// that keeps a file from running once, in one transaction.
func checkContent(sql string) error {
	ups := 0
	for _, line := range gooseLine.FindAllStringSubmatch(sql, -1) {
		annotation := line[1]
		switch strings.TrimRight(line[0], " \t\r") {
		case "-- +goose Up":
			ups++
			continue
		case "-- +goose StatementBegin", "-- +goose StatementEnd":
			continue
		}
		switch {
		case strings.EqualFold(annotation, "down"):
			return errors.New("has a +goose Down part: to take something back, write a new migration")
		default:
			return fmt.Errorf("has +goose %s: only Up, StatementBegin and StatementEnd are read here, written like -- +goose Up", annotation)
		}
	}
	if ups != 1 {
		return fmt.Errorf(`has %d lines "-- +goose Up", not one`, ups)
	}
	// As it is too, since what looks like a comment can be in a text.
	sql = body.ReplaceAllString(sql, "")
	if endOfTransaction.MatchString(sql) || endOfTransaction.MatchString(comment.ReplaceAllString(sql, " ")) {
		return errors.New("ends its transaction: each file is one, so that one that fails leaves nothing")
	}
	return nil
}
