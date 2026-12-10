package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/golang-migrate/migrate/v4"
	mgpostgres "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"

	"github.com/opendatahub-io/ai-metering-service/migrations"
)

// statementTimeout bounds each migration statement. A migration that waits on
// a table lock or runs long DDL fails instead of hanging the pod silently past
// its probes.
const statementTimeout = 10 * time.Minute

// Migrate applies the embedded schema migrations to db.
//
// It runs on every start: a fresh database gets the whole schema and an
// upgraded one gets whatever is missing. Databases initialised by the previous
// hand-applied schema.sql need no special handling — every object in the
// initial migration is created IF NOT EXISTS, so it converges them in place and
// records the version. A failure here stops the service before it serves
// traffic rather than leaving a partially applied schema in place.
func Migrate(_ context.Context, db *sql.DB) error {
	source, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("create migration source: %w", err)
	}

	driver, err := mgpostgres.WithInstance(db, &mgpostgres.Config{
		StatementTimeout: statementTimeout,
	})
	if err != nil {
		return fmt.Errorf("create migration driver: %w", err)
	}

	m, err := migrate.NewWithInstance("iofs", source, "postgres", driver)
	if err != nil {
		return fmt.Errorf("create migrator: %w", err)
	}

	// Up takes the driver's advisory lock, so concurrent replicas serialise:
	// one migrates, the others find nothing to do.
	log.Printf("schema migrations: applying (statement timeout %s)", statementTimeout)
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		var dirty migrate.ErrDirty
		if errors.As(err, &dirty) {
			// A previous migration died midway. Every replica will refuse to
			// start until the version is repaired: inspect the schema, then
			// clear the flag with psql against schema_migrations.
			return fmt.Errorf("database schema is dirty at version %d: repair the failed migration and clear schema_migrations.dirty before retrying: %w", dirty.Version, err)
		}
		return fmt.Errorf("apply schema migrations: %w", err)
	}

	if version, _, err := m.Version(); err == nil {
		log.Printf("schema migrations: at version %d", version)
	}
	return nil
}
