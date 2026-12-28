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
	"sync"
	"syscall"
	"time"

	"github.com/RMYPG/migrate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// stopWithin is how long a run may go on after a signal. Kubernetes kills it after
// 30 seconds by default, and pgx tries to cancel a statement for 15.
const stopWithin = 20 * time.Second

func main() {
	// Kubernetes ends a pod with SIGTERM. PostgreSQL then rolls back.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Not everything heeds ctx: goose gives its lock back without a limit.
	context.AfterFunc(ctx, func() {
		time.Sleep(stopWithin)
		fmt.Fprintln(os.Stderr, "migrate: stopped without an answer after", stopWithin)
		os.Exit(1)
	})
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
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		// Not repeated here, since goose's own command takes the address as one.
		return errors.New("it takes no arguments but options: the database's address goes in DATABASE_URL")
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
	// When ctx ends during a statement, pgx returns at once and asks PostgreSQL to
	// cancel it in the background. If the process ended before that, the statement
	// would go on and keep its locks. So this waits until every connection is
	// closed, for which pgx takes 15 seconds at most.
	var connections sync.WaitGroup
	db := stdlib.OpenDB(*cfg, stdlib.OptionAfterConnect(func(_ context.Context, conn *pgx.Conn) error {
		connections.Go(func() { <-conn.PgConn().CleanupDone() })
		return nil
	}))
	defer connections.Wait()
	defer func() { _ = db.Close() }()

	result, err := migrate.Up(ctx, db, os.DirFS(*dir))
	for _, name := range result.Applied {
		_, _ = fmt.Fprintln(out, "applied", name)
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
	// Checked here first, since an error of pgx quotes what it takes for the host
	// or the database's name. That is a part of the password if a character in it
	// that means something in a URL was not encoded.
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, errors.New("not a postgres:// URL")
	}
	if u.User == nil || strings.Count(address, "@") != 1 {
		return nil, errors.New("not postgres://ROLE:PASSWORD@HOST/DATABASE, where a special character in the password is percent-encoded")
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
