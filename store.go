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

// CreateVersionTable runs under goose's lock, so two first runs can't collide.
func (s store) CreateVersionTable(ctx context.Context, db database.DBTxConn) error {
	if err := s.Store.CreateVersionTable(ctx, db); err != nil {
		return err
	}
	return createDigests(ctx, db)
}

// createDigests creates the table unless one is in sight. IF NOT EXISTS would
// look only in the schema where a new table goes, which can change: a schema
// named like the role comes before public.
func createDigests(ctx context.Context, db database.DBTxConn) error {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('migration_digest') IS NOT NULL`).Scan(&exists); err != nil || exists {
		return err
	}
	_, err := db.ExecContext(ctx, `CREATE TABLE migration_digest(
		version bigint PRIMARY KEY,
		sha256 text NOT NULL
	)`)
	return err
}

// Insert records a version and its digest in one statement, so that neither is
// there without the other, even after a file that runs outside a transaction.
func (s store) Insert(ctx context.Context, db database.DBTxConn, request database.InsertRequest) error {
	if request.Version == 0 {
		// goose's mark for a new history.
		return s.Store.Insert(ctx, db, request)
	}
	if request.Version > int64(len(s.all)) {
		return fmt.Errorf("goose applied number %d, which was not read", request.Version)
	}
	// A database that goose's own command migrated has no such table yet.
	if err := createDigests(ctx, db); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `WITH version AS (
			INSERT INTO `+history+`(version_id, is_applied) VALUES ($1, true)
		)
		INSERT INTO migration_digest(version, sha256) VALUES ($1, $2)`,
		request.Version, s.all[request.Version-1].digest)
	return err
}

// check refuses if one of the migrations that the database has is not the file
// here any more. It returns the names of those the database has no digest of.
// It passes over those that only the database knows.
func (all migrations) check(ctx context.Context, db *sql.DB) (unchecked []string, err error) {
	var migrated, digests bool
	err = db.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL, to_regclass('migration_digest') IS NOT NULL`,
		history).Scan(&migrated, &digests)
	if err != nil || !migrated {
		return nil, err
	}
	query := `SELECT version_id, sha256 FROM ` + history + ` LEFT JOIN migration_digest ON version = version_id
		WHERE version_id BETWEEN 1 AND $1 ORDER BY version_id`
	if !digests {
		query = `SELECT version_id, NULL FROM ` + history + ` WHERE version_id BETWEEN 1 AND $1 ORDER BY version_id`
	}
	rows, err := db.QueryContext(ctx, query, len(all))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var version int64
		var applied sql.NullString
		if err := rows.Scan(&version, &applied); err != nil {
			return nil, err
		}
		m := all[version-1]
		if !applied.Valid {
			unchecked = append(unchecked, m.name)
		} else if applied.String != m.digest {
			return nil, fmt.Errorf("%s changed after it was applied: bring it back as it was, and write a new migration", m.name)
		}
	}
	return unchecked, rows.Err()
}
