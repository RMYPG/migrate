package main

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RMYPG/migrate/internal/postgrestest"
)

// gracePeriod is how long Kubernetes waits after SIGTERM by default. Then it kills.
const gracePeriod = 30 * time.Second

// asCommand makes the test binary the command itself. What a signal leaves behind
// only shows once the process has ended.
const asCommand = "MIGRATE_TEST_AS_COMMAND"

func TestMain(m *testing.M) {
	if os.Getenv(asCommand) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// A command is a run of its own process.
type command struct {
	*exec.Cmd
	stdout, stderr strings.Builder
}

func start(t *testing.T, address, dir string) *command {
	t.Helper()
	c := &command{Cmd: exec.CommandContext(t.Context(), os.Args[0], "-dir", dir)}
	c.Env = append(os.Environ(), asCommand+"=1", "DATABASE_URL="+address)
	c.Stdout, c.Stderr = &c.stdout, &c.stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	return c
}

// terminate sends SIGTERM and returns how long the command took to end. It has to
// end as a failure, with one line that begins with reason and doesn't show the
// address.
func (c *command) terminate(t *testing.T, reason string) time.Duration {
	t.Helper()
	begin := time.Now()
	if err := c.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	kill := time.AfterFunc(gracePeriod, func() { _ = c.Process.Kill() })
	defer kill.Stop()
	_ = c.Wait()
	took := time.Since(begin)
	if code := c.ProcessState.ExitCode(); code != 1 {
		t.Errorf("exit code %d after %v, want 1", code, took)
	}
	line := c.stderr.String()
	if !strings.HasPrefix(line, reason) || strings.Index(line, "\n") != len(line)-1 {
		t.Errorf("stderr is %q, want one line that begins with %q", line, reason)
	}
	if strings.Contains(line, "postgres:") || strings.Contains(line, postgrestest.Password) {
		t.Errorf("stderr shows the address: %q", line)
	}
	if out := c.stdout.String(); out != "" {
		t.Errorf("stdout is %q", out)
	}
	return took
}

// slow locks table a and takes much longer than any of these tests.
const slow = "LOCK TABLE a; SELECT pg_sleep(120);"

// stopped is what the command says then. What follows is about the rollback.
const stopped = "migrate: 0001_a: context canceled"

// startSlow returns once the command runs slow.
func startSlow(t *testing.T, db *postgrestest.Database, address string) *command {
	t.Helper()
	conn := db.Connect(t, postgrestest.Owner)
	if _, err := conn.Exec(t.Context(), "CREATE TABLE a(i int)"); err != nil {
		t.Fatal(err)
	}
	c := start(t, address, directory(t, slow))
	waitUntil(t, func() bool {
		var running bool
		if err := conn.QueryRow(t.Context(), `SELECT EXISTS (SELECT FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event = 'PgSleep')`).Scan(&running); err != nil {
			t.Fatal(err)
		}
		return running
	})
	return c
}

func waitUntil(t *testing.T, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(gracePeriod); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the command did not get as far as the test needs")
		}
	}
}

// PostgreSQL goes on with a statement whose client is gone, and keeps its locks.
// So the command has to have cancelled it before it ends.
func TestStopsItsStatementBeforeItEnds(t *testing.T) {
	for name, address := range map[string]func(*postgrestest.Database) string{
		"over TLS":      func(db *postgrestest.Database) string { return db.TLSURL(db.TLSAddress()) },
		"over a socket": func(db *postgrestest.Database) string { return db.URL(postgrestest.Owner) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := postgrestest.New(t)
			c := startSlow(t, db, address(db))
			if took := c.terminate(t, stopped); took > 5*time.Second {
				t.Errorf("took %v", took)
			}
			conn := db.Connect(t, postgrestest.Owner)
			if _, err := conn.Exec(t.Context(), "SET lock_timeout = '2s'; LOCK TABLE a"); err != nil {
				t.Errorf("the table is still locked: %v", err)
			}
		})
	}
}

// Nobody can tell a server that doesn't answer to stop, but the command still has
// to end by itself.
func TestEndsWhenTheServerDoesNotAnswer(t *testing.T) {
	t.Parallel()
	db := postgrestest.New(t)
	network := newNetwork(t, db.TLSAddress())
	c := startSlow(t, db, db.TLSURL(network.address))
	network.silent.Store(true)
	t.Logf("took %v", c.terminate(t, stopped))
}

// A read from a pipe that nobody writes to stands for any wait that has no end.
func TestEndsWhateverItWaitsFor(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "0001_a.sql")
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}
	c := start(t, "postgres://o:hunter2@127.0.0.1:1/x", dir)
	waitUntil(t, func() bool {
		// This fails until the command has opened the other end.
		pipe, err := os.OpenFile(file, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			t.Cleanup(func() { _ = pipe.Close() })
		}
		return err == nil
	})
	t.Logf("took %v", c.terminate(t, "migrate: stopped without an answer after 20s"))
}

// A network passes connections on to a server until it falls silent. Then it
// still accepts them, but nothing arrives.
type network struct {
	address string
	silent  atomic.Bool
}

func newNetwork(t *testing.T, server string) *network {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	n := &network{address: listener.Addr().String()}
	pass := func(to, from net.Conn) {
		buffer := make([]byte, 32<<10)
		for {
			count, err := from.Read(buffer)
			if n.silent.Load() {
				// Kept open: closing it would be an answer.
				<-t.Context().Done()
			}
			if _, wrong := to.Write(buffer[:count]); err != nil || wrong != nil {
				_ = to.Close()
				_ = from.Close()
				return
			}
		}
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server)
			if err != nil {
				_ = client.Close()
				continue
			}
			go pass(conn, client)
			go pass(client, conn)
		}
	}()
	return n
}
