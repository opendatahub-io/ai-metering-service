package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"

	"github.com/golang-migrate/migrate/v4"
	mgpostgres "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	"github.com/opendatahub-io/ai-metering-service/migrations"
)

// initialVersion is the first migration, and the version a database that
// predates the migration runner is baselined at.
const initialVersion = 1

// Migrate applies the embedded schema migrations to db.
//
// It runs on every start: a fresh database gets the whole schema, an upgraded
// one gets whatever is missing, and a database initialised by the previous
// hand-applied schema.sql — tables present, no version table — is baselined at
// the initial version so the later migrations can converge it. A failure here
// stops the service before it serves traffic rather than leaving a partially
// applied schema in place.
func Migrate(ctx context.Context, db *sql.DB) error {
	// Detect the pre-runner schema first: the migrate driver creates its
	// version table when it is constructed, which would make an existing
	// database look migrated.
	legacy, err := legacySchema(ctx, db)
	if err != nil {
		return fmt.Errorf("detect legacy schema: %w", err)
	}

	source, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("create migration source: %w", err)
	}

	driver, err := mgpostgres.WithInstance(db, &mgpostgres.Config{})
	if err != nil {
		return fmt.Errorf("create migration driver: %w", err)
	}

	m, err := migrate.NewWithInstance("iofs", source, "postgres", driver)
	if err != nil {
		return fmt.Errorf("create migrator: %w", err)
	}

	if legacy {
		// Record the initial version without running it: the tables already
		// exist, and 0001 is idempotent, but forcing the version keeps the
		// history truthful and lets the following migrations apply.
		log.Printf("schema migrations: baselining an existing database at version %d", initialVersion)
		if err := m.Force(initialVersion); err != nil {
			return fmt.Errorf("baseline schema at version %d: %w", initialVersion, err)
		}
	}

	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("apply schema migrations: %w", err)
	}

	version, dirty, err := m.Version()
	switch {
	case errors.Is(err, migrate.ErrNilVersion):
		// No version recorded yet: nothing to report.
	case err != nil:
		return fmt.Errorf("read schema version: %w", err)
	case dirty:
		log.Printf("schema migrations: database is dirty at version %d", version)
	default:
		log.Printf("schema migrations: at version %d", version)
	}
	return nil
}

// legacySchema reports whether db was initialised before the migration runner
// existed: the application tables are present but there is no version table.
func legacySchema(ctx context.Context, db *sql.DB) (bool, error) {
	var legacy bool
	err := db.QueryRowContext(ctx,
		`SELECT to_regclass('public.budgets') IS NOT NULL
		    AND to_regclass('public.schema_migrations') IS NULL`).Scan(&legacy)
	return legacy, err
}
