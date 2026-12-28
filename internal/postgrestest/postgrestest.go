// Package postgrestest gives a test a database of its own on a real
// PostgreSQL, the one mise.toml pins. Only tests import it.
package postgrestest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The roles that exist. Owner owns each test's database, and Other may connect
// to it and create tables there, which is what makes it dangerous to migrate as.
const (
	Superuser = "postgres"
	Owner     = "app_owner"
	Other     = "app_other"
)

const startTimeout = time.Minute

// A Database is one test's own.
type Database struct {
	server *server
	name   string
}

// New returns an empty database that belongs to Owner, and drops it when the
// test ends.
func New(t testing.TB) *Database {
	t.Helper()
	s, err := started()
	if err != nil {
		t.Fatalf("starting PostgreSQL: %v", err)
	}
	// A name that SQL has to quote.
	db := &Database{server: s, name: fmt.Sprintf("test-%d", s.databases.Add(1))}
	name := pgx.Identifier{db.name}.Sanitize()
	if err := s.exec("postgres", fmt.Sprintf("CREATE DATABASE %s OWNER %s TEMPLATE template0", name, Owner)); err != nil {
		t.Fatalf("creating the test's database: %v", err)
	}
	t.Cleanup(func() {
		// Forced, since a failed test may leave a connection open.
		if err := s.exec("postgres", fmt.Sprintf("DROP DATABASE %s WITH (FORCE)", name)); err != nil {
			t.Errorf("dropping the test's database: %v", err)
		}
	})
	if err := s.exec(db.name, "GRANT CREATE ON SCHEMA public TO "+Other); err != nil {
		t.Fatalf("preparing the test's database: %v", err)
	}
	return db
}

// URL is the address of the database for role.
func (db *Database) URL(role string) string { return db.server.url(role, db.name) }

// Connect returns a connection as role that closes when the test ends.
func (db *Database) Connect(t testing.TB, role string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), db.URL(role))
	if err != nil {
		t.Fatalf("connecting as %s: %v", role, err)
	}
	// The test's own context is done by then.
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

type server struct {
	// dir holds its files and its socket.
	dir string
	// alive is the end of a pipe that only this process holds. See supervise.
	alive     io.Closer
	databases atomic.Int64
}

var started = sync.OnceValues(start)

func start() (*server, error) {
	dir, err := os.MkdirTemp(socketRoot(), "migrate-pg-")
	if err != nil {
		return nil, err
	}
	s := &server{dir: dir}
	if err := s.run(); err != nil {
		if s.alive != nil {
			_ = s.alive.Close()
		}
		return nil, errors.Join(err, os.RemoveAll(dir))
	}
	return s, nil
}

// socketRoot is the temporary directory, unless its path is too long: a Unix
// socket's fits in about 100 bytes.
func socketRoot() string {
	if dir := os.TempDir(); len(dir) <= 60 {
		return dir
	}
	return "/tmp"
}

// supervise runs PostgreSQL until its standard input ends, which happens when
// the test process ends, even killed. A test's own clean-up would not run then.
const supervise = `
postgres -D "$1/data" -k "$1" \
  -c listen_addresses= -c max_connections=100 -c shared_buffers=32MB \
  -c fsync=off -c synchronous_commit=off -c full_page_writes=off \
  >"$1/log" 2>&1 </dev/null &
read -r _
kill -QUIT $!
wait
rm -rf "$1"
`

func (s *server) run() error {
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	if _, err := exec.LookPath("initdb"); err != nil {
		return fmt.Errorf("%w: run the tests through mise, which installs PostgreSQL", err)
	}
	initdb := exec.CommandContext(ctx, "initdb", "--pgdata", filepath.Join(s.dir, "data"), //nolint:gosec // The directory is ours.
		"--username", Superuser, "--auth", "trust", "--encoding", "UTF8", "--no-locale", "--no-sync")
	if out, err := initdb.CombinedOutput(); err != nil {
		return fmt.Errorf("initdb: %w\n%s", err, out)
	}

	// It must outlive ctx, and this function.
	supervisor := exec.CommandContext(context.Background(), "sh", "-c", supervise, "sh", s.dir) //nolint:gosec // The directory is ours.
	// Its own process group: Ctrl-C ends the tests, and their end ends it.
	supervisor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	alive, err := supervisor.StdinPipe()
	if err != nil {
		return err
	}
	s.alive = alive
	if err := supervisor.Start(); err != nil {
		return err
	}
	for {
		err := s.exec("postgres", "SELECT 1")
		if err == nil {
			break
		}
		select {
		case <-ctx.Done():
			log, _ := os.ReadFile(filepath.Join(s.dir, "log"))
			return fmt.Errorf("no answer after %v: %w\n%s", startTimeout, err, log)
		case <-time.After(50 * time.Millisecond):
		}
	}
	return s.exec("postgres", fmt.Sprintf("CREATE ROLE %s LOGIN; CREATE ROLE %s LOGIN", Owner, Other))
}

func (s *server) url(role, name string) string {
	return (&url.URL{
		Scheme: "postgres", User: url.User(role), Path: "/" + name,
		RawQuery: url.Values{"host": {s.dir}}.Encode(),
	}).String()
}

// exec runs a statement on the database name as the superuser.
func (s *server) exec(name, statement string) error {
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, s.url(Superuser, name))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	_, err = conn.Exec(ctx, statement)
	return err
}
