// Command migrate applies an application's SQL migrations and ends.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/RMYPG/migrate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// version is the release, set when the image is built.
var version = "dev"

func main() {
	// Kubernetes ends a pod with SIGTERM. PostgreSQL then rolls back.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:], os.Getenv, os.Stdout)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "migrate:", err)
		stop()
		os.Exit(1) //nolint:gocritic // stop has run.
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	flags := flag.NewFlagSet("migrate", flag.ContinueOnError)
	flags.Usage = func() {
		_, _ = fmt.Fprintln(flags.Output(), "migrate applies the SQL files that the database in DATABASE_URL does not have yet.")
		flags.PrintDefaults()
	}
	dir := flags.String("dir", "/migrations", "the directory of the SQL files")
	lockTimeout := flags.Duration("lock-timeout", 5*time.Second,
		"how long a statement may wait for a lock, since everyone after it waits too")
	statementTimeout := flags.Duration("statement-timeout", 5*time.Minute, "how long a statement may run")
	showVersion := flags.Bool("version", false, "print the version and end")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *showVersion {
		_, err := fmt.Fprintln(out, version)
		return err
	}
	// PostgreSQL reads 0 as no limit at all.
	if *lockTimeout < time.Millisecond || *statementTimeout < time.Millisecond {
		return errors.New("a timeout is at least 1ms")
	}

	cfg, err := configuration(getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("DATABASE_URL: %w", err)
	}
	cfg.RuntimeParams["lock_timeout"] = milliseconds(*lockTimeout)
	cfg.RuntimeParams["statement_timeout"] = milliseconds(*statementTimeout)
	db := stdlib.OpenDB(*cfg)
	defer func() { _ = db.Close() }()

	result, err := migrate.Up(ctx, db, os.DirFS(*dir))
	for _, name := range result.Applied {
		_, _ = fmt.Fprintln(out, "applied", name)
	}
	for _, name := range result.Unchecked {
		_, _ = fmt.Fprintln(out, "not checked for changes, since something else applied it:", name)
	}
	if err == nil && len(result.Applied) == 0 {
		_, _ = fmt.Fprintln(out, "nothing to apply")
	}
	return err
}

func milliseconds(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

// configuration reads the URL of a database that can be trusted with its owner's
// password: one whose certificate and name are verified, or on this machine.
func configuration(address string) (*pgx.ConnConfig, error) {
	if address == "" {
		return nil, errors.New("not set")
	}
	// Parsed here first, since the error of a URL that isn't one quotes it.
	if u, err := url.Parse(address); err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, errors.New("not a postgres:// URL")
	}
	cfg, err := pgx.ParseConfig(address)
	if err != nil {
		// What is wrong, without the URL that pgx puts before it.
		if cause := errors.Unwrap(err); cause != nil {
			return nil, cause
		}
		return nil, errors.New("not a PostgreSQL URL")
	}
	trusted := local(cfg.Host) || (cfg.TLSConfig != nil && !cfg.TLSConfig.InsecureSkipVerify)
	for _, other := range cfg.Fallbacks {
		trusted = trusted && (local(other.Host) || (other.TLSConfig != nil && !other.TLSConfig.InsecureSkipVerify))
	}
	if !trusted {
		return nil, errors.New("the server's certificate has to be verified: use sslmode=verify-full")
	}
	if cfg.ConnectTimeout == 0 {
		// Otherwise it waits as long as the system does, some minutes.
		cfg.ConnectTimeout = 10 * time.Second
	}
	return cfg, nil
}

// local tells whether host is a Unix socket's directory or this machine.
func local(host string) bool {
	return strings.HasPrefix(host, "/") || host == "localhost" || net.ParseIP(host).IsLoopback()
}
