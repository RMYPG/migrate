package migrate_test

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/RMYPG/migrate"
	"github.com/RMYPG/migrate/internal/postgrestest"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

const up = "-- +goose Up\n"

// files are migrations given as name, SQL, name, SQL.
func files(pairs ...string) fstest.MapFS {
	all := fstest.MapFS{}
	for i := 0; i < len(pairs); i += 2 {
		all[pairs[i]] = &fstest.MapFile{Data: []byte(up + pairs[i+1])}
	}
	return all
}

func open(t *testing.T, address string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func text(t *testing.T, db *postgrestest.Database, query string) string {
	t.Helper()
	var out string
	if err := db.Connect(t, postgrestest.Superuser).QueryRow(t.Context(), query).Scan(&out); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return out
}

func apply(t *testing.T, db *postgrestest.Database, all fstest.MapFS) (migrate.Result, error) {
	t.Helper()
	return migrate.Up(t.Context(), open(t, db.URL(postgrestest.Owner)), all)
}

func mustApply(t *testing.T, db *postgrestest.Database, all fstest.MapFS, want ...string) {
	t.Helper()
	result, err := apply(t, db, all)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(result.Applied, " "); got != strings.Join(want, " ") {
		t.Fatalf("applied %q, want %q", got, want)
	}
}

func refuse(t *testing.T, err error, reason string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("got error %v, want one that says %q", err, reason)
	}
}

func TestAppliesWhatIsNew(t *testing.T) {
	db := postgrestest.New(t)
	first := files("0001_a.sql", "CREATE TABLE a(i int);")
	mustApply(t, db, first, "0001_a")
	mustApply(t, db, first)

	both := files("0001_a.sql", "CREATE TABLE a(i int);", "0002_b.sql", "CREATE TABLE b(i int);")
	mustApply(t, db, both, "0002_b")
	if owner := text(t, db, "SELECT tableowner::text FROM pg_tables WHERE tablename = 'b'"); owner != postgrestest.Owner {
		t.Errorf("b belongs to %s", owner)
	}
}

// An older image can come back to a database that a newer one migrated.
func TestLeavesANewerDatabaseAlone(t *testing.T) {
	db := postgrestest.New(t)
	mustApply(t, db, files("0001_a.sql", "CREATE TABLE a(i int);", "0002_b.sql", "CREATE TABLE b(i int);"), "0001_a", "0002_b")
	mustApply(t, db, files("0001_a.sql", "CREATE TABLE a(i int);"))
}

func TestRefusesAnEditedMigration(t *testing.T) {
	db := postgrestest.New(t)
	mustApply(t, db, files("0001_a.sql", "CREATE TABLE a(i int);"), "0001_a")

	_, err := apply(t, db, files("0001_a.sql", "CREATE TABLE a(i int); ", "0002_b.sql", "CREATE TABLE b(i int);"))
	refuse(t, err, "0001_a changed after it was applied")
	if b := text(t, db, "SELECT coalesce(to_regclass('b')::text, 'none')"); b != "none" {
		t.Error("a later migration ran all the same")
	}
}

// PostgreSQL looks in a schema named like the role before it looks in public. A
// second table of digests there would hide the first.
func TestKeepsOneHistory(t *testing.T) {
	db := postgrestest.New(t)
	schema := "CREATE SCHEMA " + postgrestest.Owner + ";"
	mustApply(t, db, files("0001_a.sql", schema), "0001_a")
	mustApply(t, db, files("0001_a.sql", schema, "0002_b.sql", "SELECT 1;"), "0002_b")
	if n := text(t, db, "SELECT count(*)::text FROM pg_tables WHERE tablename = 'migration_digest'"); n != "1" {
		t.Errorf("%s tables of digests", n)
	}
	_, err := apply(t, db, files("0001_a.sql", schema+" ", "0002_b.sql", "SELECT 1;"))
	refuse(t, err, "0001_a changed after it was applied")
}

// Whoever creates a table owns it, so the wrong role would take the tables.
func TestRefusesAnyoneButTheOwner(t *testing.T) {
	for _, role := range []string{postgrestest.Other, postgrestest.Superuser} {
		db := postgrestest.New(t)
		_, err := migrate.Up(t.Context(), open(t, db.URL(role)), files("0001_a.sql", "CREATE TABLE a(i int);"))
		refuse(t, err, "connected as "+role+", but "+postgrestest.Owner+" owns the database")
		if n := text(t, db, "SELECT count(*)::text FROM pg_tables WHERE schemaname = 'public'"); n != "0" {
			t.Errorf("%s left %s tables", role, n)
		}
	}
}

// goose's own command applies the change twice here.
func TestSeveralAtOnceApplyOnce(t *testing.T) {
	first := files("0001_n.sql", "CREATE TABLE n(v int); INSERT INTO n VALUES (1);")
	both := files(
		"0001_n.sql", "CREATE TABLE n(v int); INSERT INTO n VALUES (1);",
		"0002_add.sql", "SELECT pg_sleep(0.3); UPDATE n SET v = v + 1;")
	for name, migrated := range map[string]bool{"a new database": false, "a migrated one": true} {
		t.Run(name, func(t *testing.T) {
			db := postgrestest.New(t)
			want := 2
			if migrated {
				mustApply(t, db, first, "0001_n")
				want = 1
			}
			var wait sync.WaitGroup
			applied := make([]int, 4)
			for i := range applied {
				conn := open(t, db.URL(postgrestest.Owner))
				wait.Go(func() {
					result, err := migrate.Up(t.Context(), conn, both)
					if err != nil {
						t.Error(err)
					}
					applied[i] = len(result.Applied)
				})
			}
			wait.Wait()
			sum := 0
			for _, n := range applied {
				sum += n
			}
			if v := text(t, db, "SELECT string_agg(v::text, ',') FROM n"); v != "2" || sum != want {
				t.Errorf("value %s and %d applied, want 2 and %d", v, sum, want)
			}
		})
	}
}

// goose looks at the history once before it takes the lock. On a database whose
// history is new, both runs then find no table of digests.
func TestTwoFirstRunsShareTheTableOfDigests(t *testing.T) {
	for range 5 {
		db := postgrestest.New(t)
		if _, err := goose.EnsureDBVersion(open(t, db.URL(postgrestest.Owner))); err != nil {
			t.Fatal(err)
		}
		var wait sync.WaitGroup
		for range 2 {
			conn := open(t, db.URL(postgrestest.Owner))
			if err := conn.PingContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			wait.Go(func() {
				if _, err := migrate.Up(t.Context(), conn, files("0001_a.sql", "CREATE TABLE a(i int);")); err != nil {
					t.Error(err)
				}
			})
		}
		wait.Wait()
	}
}

// As an editor on Windows writes it.
func TestAcceptsLinesThatEndWithSpace(t *testing.T) {
	db := postgrestest.New(t)
	all := fstest.MapFS{"0001_a.sql": {Data: []byte("-- +goose Up \t\r\n-- +goose StatementBegin\r\nSELECT 1;\r\n-- +goose StatementEnd\r\n")}}
	mustApply(t, db, all, "0001_a")
	mustApply(t, db, all)
}

func TestAFailedMigrationLeavesNothing(t *testing.T) {
	db := postgrestest.New(t)
	result, err := apply(t, db, files(
		"0001_a.sql", "CREATE TABLE a(i int);",
		"0002_b.sql", "CREATE TABLE b(i int); SELECT 1/0;",
		"0003_c.sql", "CREATE TABLE c(i int);"))
	refuse(t, err, "0002_b: ERROR: division by zero")
	if strings.Join(result.Applied, " ") != "0001_a" {
		t.Errorf("applied %q", result.Applied)
	}
	got := text(t, db, `SELECT concat_ws(' ', to_regclass('a'), to_regclass('b'), to_regclass('c'),
		(SELECT max(version_id) FROM goose_db_version), (SELECT max(version) FROM migration_digest))`)
	if got != "a 1 1" {
		t.Errorf("the database holds %q, want table a and version 1", got)
	}
	// Corrected, it goes on from there: it was never applied.
	mustApply(t, db, files("0001_a.sql", "CREATE TABLE a(i int);", "0002_b.sql", "CREATE TABLE b(i int);"), "0002_b")
}

// Such a file has already kept what it did when it fails.
func TestRefusesAFileThatEndsItsTransaction(t *testing.T) {
	for _, sql := range []string{
		"BEGIN;\nCREATE TABLE a(i int);\nCOMMIT;\nSELECT 1/0;",
		"CREATE TABLE a(i int); commit ; BEGIN;",
		"CREATE TABLE a(i int);\n  Commit Work And Chain;",
		"CREATE TABLE a(i int);\nROLLBACK;",
		"CREATE TABLE a(i int);\nCOMMIT /* the tables */;\nSELECT 1/0;",
		"CREATE TABLE a(i int); /* done */ COMMIT -- the tables\n;\nSELECT 1/0;",
	} {
		db := postgrestest.New(t)
		_, err := apply(t, db, files("0001_a.sql", sql))
		refuse(t, err, "0001_a.sql ends its transaction")
		if a := text(t, db, "SELECT coalesce(to_regclass('a')::text, 'none')"); a != "none" {
			t.Errorf("%q left a table", sql)
		}
	}
	// PostgreSQL reads END as COMMIT too, but it also ends a CASE, so only the
	// run can tell. It is not recorded as applied.
	db := postgrestest.New(t)
	_, err := apply(t, db, files("0001_a.sql", "CREATE TABLE a(i int);\nEND;"))
	refuse(t, err, "0001_a: the file ended its transaction")
	if n := text(t, db, "SELECT count(*)::text FROM goose_db_version WHERE version_id > 0"); n != "0" {
		t.Error("it is recorded as applied")
	}
}

func TestAcceptsWordsThatOnlyLookLikeTheEnd(t *testing.T) {
	db := postgrestest.New(t)
	mustApply(t, db, files("0001_a.sql", `CREATE TABLE a(i int, commit text DEFAULT 'commit');
INSERT INTO a SELECT CASE WHEN true THEN 1
END;
-- +goose StatementBegin
CREATE PROCEDURE p() LANGUAGE plpgsql AS $$
BEGIN
	COMMIT;
END;
$$;
-- +goose StatementEnd`), "0001_a")
}

// If this program is given up, goose's own command goes on with its database.
func TestGooseCanTakeOver(t *testing.T) {
	db := postgrestest.New(t)
	all := files("0001_a.sql", "CREATE TABLE a(i int);", "0002_b.sql", "CREATE TABLE b(i int);")
	mustApply(t, db, files("0001_a.sql", "CREATE TABLE a(i int);"), "0001_a")
	provider, err := goose.NewProvider(goose.DialectPostgres, open(t, db.URL(postgrestest.Owner)), all)
	if err != nil {
		t.Fatal(err)
	}
	results, err := provider.Up(t.Context())
	if err != nil || len(results) != 1 {
		t.Fatalf("goose applied %d, want 1: %v", len(results), err)
	}
	// Not back again, since nothing says what goose applied.
	_, err = apply(t, db, all)
	refuse(t, err, "0002_b was applied without a digest")
}

// Another version of the application can apply other files while this one waits
// for the lock. It has to notice before it applies anything.
func TestLooksAgainOnceItHasTheLock(t *testing.T) {
	db := postgrestest.New(t)
	one := "CREATE TABLE a(i int);"
	mustApply(t, db, files("0001_a.sql", one), "0001_a")
	first := make(chan error)
	owner := open(t, db.URL(postgrestest.Owner))
	go func() {
		_, err := migrate.Up(t.Context(), owner, files("0001_a.sql", one, "0002_b.sql", "SELECT pg_sleep(1.5);"))
		first <- err
	}()
	for text(t, db, "SELECT count(*)::text FROM pg_stat_activity WHERE state = 'active' AND query LIKE '%pg_sleep(1.5)%' AND pid <> pg_backend_pid()") == "0" {
		time.Sleep(20 * time.Millisecond)
	}
	result, err := apply(t, db, files("0001_a.sql", one, "0002_b.sql", "SELECT 2;", "0003_c.sql", "CREATE TABLE c(i int);"))
	refuse(t, err, "0002_b changed after it was applied")
	if len(result.Applied) > 0 {
		t.Errorf("applied %q first", result.Applied)
	}
	if err := <-first; err != nil {
		t.Error(err)
	}
}

func TestRefusesFilesThatBreakTheRules(t *testing.T) {
	db := postgrestest.New(t)
	good := "CREATE TABLE a(i int);"
	for name, c := range map[string]struct {
		files  fstest.MapFS
		reason string
	}{
		"no files":       {fstest.MapFS{"README.md": {}}, "no migrations"},
		"gap":            {files("0001_a.sql", good, "0003_c.sql", good), "0003_c.sql is not number 2"},
		"same number":    {files("0001_a.sql", good, "0001_b.sql", good), "0001_b.sql is not number 2"},
		"short number":   {files("1_a.sql", good), "1_a.sql"},
		"no name":        {files("0001_.sql", good), "0001_.sql"},
		"upper case":     {files("0001_a.SQL", good), "0001_a.SQL"},
		"no annotation":  {fstest.MapFS{"0001_a.sql": {Data: []byte(good)}}, "0001_a"},
		"down":           {files("0001_a.sql", good+"\n-- +goose Down\nDROP TABLE a;"), "+goose Down"},
		"down, spaced":   {files("0001_a.sql", good+"\n  --   +goose   down\nDROP TABLE a;"), "+goose Down"},
		"no transaction": {files("0001_a.sql", "-- +goose NO TRANSACTION\n"+good), "+goose NO TRANSACTION"},
		"up twice":       {files("0001_a.sql", good+"\n"+up+good), "+goose Up"},
		"substitution":   {files("0001_a.sql", "-- +goose ENVSUB ON\n"+good), "+goose ENVSUB"},
		"go in the list": {fstest.MapFS{"0001_a.sql": {Data: []byte(up + good)}, "0002_b.go": {}}, "0002_b.go"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := apply(t, db, c.files)
			refuse(t, err, c.reason)
		})
	}
	if n := text(t, db, "SELECT count(*)::text FROM pg_tables WHERE schemaname = 'public' AND tablename = 'a'"); n != "0" {
		t.Error("a refused file ran")
	}
}

func TestStopsWhenCancelled(t *testing.T) {
	db := postgrestest.New(t)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	begin := time.Now()
	_, err := migrate.Up(ctx, open(t, db.URL(postgrestest.Owner)), files("0001_a.sql", "CREATE TABLE a(i int); SELECT pg_sleep(30);"))
	if err == nil || time.Since(begin) > 10*time.Second {
		t.Errorf("ended after %v with %v", time.Since(begin), err)
	}
	if a := text(t, db, "SELECT coalesce(to_regclass('a')::text, 'none')"); a != "none" {
		t.Error("a cancelled migration stayed")
	}
}
