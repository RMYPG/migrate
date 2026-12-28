package migrate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"

	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
)

// history is goose's own table, by its default name, so that its command finds
// it. Beside it, migration_digest says what each file was when it was applied.
const history = goose.DefaultTablename

func digest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// store is goose's, which also keeps the digests.
type store struct {
	database.Store
	all migrations
}

func newStore(all migrations) (store, error) {
	base, err := database.NewStore(goose.DialectPostgres, history)
	return store{Store: base, all: all}, err
}

// createDigests creates the table unless one is in sight. IF NOT EXISTS would
// look only in the schema where a new table goes, which can change: a schema
// named like the role comes before public.
func createDigests(ctx context.Context, db database.DBTxConn) error {
	if exists, err := hasDigests(ctx, db); err != nil || exists {
		return err
	}
	_, err := db.ExecContext(ctx, `CREATE TABLE migration_digest(
		version bigint PRIMARY KEY,
		sha256 text NOT NULL
	)`)
	if err != nil {
		// Another first run may have created it since.
		if exists, again := hasDigests(ctx, db); again == nil && exists {
			return nil
		}
	}
	return err
}

func hasDigests(ctx context.Context, db database.DBTxConn) (exists bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT to_regclass('migration_digest') IS NOT NULL`).Scan(&exists)
	return exists, err
}

// Insert records a version and its digest, in the transaction that ran the file.
func (s store) Insert(ctx context.Context, db database.DBTxConn, request database.InsertRequest) error {
	if request.Version == 0 {
		// goose's mark for a new history.
		return s.Store.Insert(ctx, db, request)
	}
	if request.Version > int64(len(s.all)) {
		return fmt.Errorf("goose applied number %d, which was not read", request.Version)
	}
	// PostgreSQL refuses this outside a transaction.
	if _, err := db.ExecContext(ctx, "SAVEPOINT recorded"); err != nil {
		return fmt.Errorf("the file ended its transaction, so what it did stays: %w", err)
	}
	if err := s.Store.Insert(ctx, db, request); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, "INSERT INTO migration_digest(version, sha256) VALUES ($1, $2)",
		request.Version, s.all[request.Version-1].digest)
	return err
}

// ListMigrations is what goose decides from, so this is where a file that changed
// is refused. goose asks twice: first without its lock, to see whether there is
// anything to do, and then with it, before it applies anything. The second time
// is the one that counts, since another run may have applied files in between.
func (s store) ListMigrations(ctx context.Context, db database.DBTxConn) ([]*database.ListMigrationsResult, error) {
	if err := createDigests(ctx, db); err != nil {
		return nil, err
	}
	if err := s.check(ctx, db); err != nil {
		return nil, err
	}
	return s.Store.ListMigrations(ctx, db)
}

// check refuses if one of the migrations that the database has is not the file
// here any more, or if nothing says what it was. It passes over those that only
// the database knows.
func (s store) check(ctx context.Context, db database.DBTxConn) error {
	rows, err := db.QueryContext(ctx, `SELECT version_id, sha256
		FROM `+history+` LEFT JOIN migration_digest ON version = version_id
		WHERE version_id BETWEEN 1 AND $1 ORDER BY version_id`, len(s.all))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var version int64
		var applied sql.NullString
		if err := rows.Scan(&version, &applied); err != nil {
			return err
		}
		switch m := s.all[version-1]; {
		case !applied.Valid:
			return fmt.Errorf("%s was applied without a digest, so something else applied it, and it can't be checked", m.name)
		case applied.String != m.digest:
			return fmt.Errorf("%s changed after it was applied: bring it back as it was, and write a new migration", m.name)
		}
	}
	return rows.Err()
}
