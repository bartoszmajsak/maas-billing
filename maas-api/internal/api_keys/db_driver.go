package api_keys

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/jackc/pgx/v5/stdlib" // PostgreSQL driver
	"k8s.io/utils/env"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

const (
	defaultMaxOpenConns        = 25
	defaultMaxIdleConns        = 5
	defaultConnMaxLifetimeSecs = 300

	// migrationLockTimeoutSQL ends a migration that waits for a table lock, because every key lookup waits behind it.
	// PostgreSQL stops an autovacuum that is in the way after deadlock_timeout, so the limit has to be longer.
	migrationLockTimeoutSQL = "SELECT set_config('lock_timeout', greatest(3000, 2 * setting::int)::text, false) FROM pg_settings WHERE name = 'deadlock_timeout'"
	noLockTimeoutSQL        = "SET lock_timeout = 0"
)

// NewPostgresStoreFromURL creates a PostgreSQL store from a connection URL.
// It automatically applies database schema migrations on startup using golang-migrate.
// URL format: postgresql://user:password@host:port/database
// tenantName is used to filter all database queries to enforce tenant isolation.
func NewPostgresStoreFromURL(ctx context.Context, log *logger.Logger, databaseURL string, tenantName string) (*PostgresStore, error) {
	databaseURL = strings.TrimSpace(databaseURL)

	if !strings.HasPrefix(databaseURL, "postgresql://") && !strings.HasPrefix(databaseURL, "postgres://") {
		return nil, errors.New(
			"invalid database URL: must start with postgresql:// or postgres://")
	}

	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		return nil, fmt.Errorf("failed to open PostgreSQL connection: %w", err)
	}

	configureConnectionPool(db)

	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to connect to PostgreSQL: %w", err)
	}

	// Apply schema migrations
	if err := runMigrations(db, log); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to apply schema migrations: %w", err)
	}

	log.Info("Connected to PostgreSQL database (schema applied)", "tenant", tenantName)
	return &PostgresStore{db: db, logger: log, tenantName: tenantName}, nil
}

// runMigrations applies database schema migrations using golang-migrate.
func runMigrations(db *sql.DB, log *logger.Logger) error {
	// Create migration source from embedded schema files
	files, err := iofs.New(schema.FS, ".")
	if err != nil {
		return fmt.Errorf("failed to create schema migration source: %w", err)
	}

	// Create database driver for schema migrations
	driver, err := postgres.WithInstance(db, &postgres.Config{})
	if err != nil {
		return fmt.Errorf("failed to create schema migration driver: %w", err)
	}

	return migrateSchema(driver, files, log)
}

// migrateSchema reads the version and migrates under one hold of the migration lock, so that no other
// build can change the schema in between. All builds use this lock, one pod at a time gets past it.
func migrateSchema(driver database.Driver, files source.Driver, log *logger.Logger) error {
	if err := driver.Lock(); err != nil {
		return fmt.Errorf("failed to get the schema migration lock: %w", err)
	}
	err := migrateLocked(driver, files, log)
	// A session that keeps the lock blocks every later start until this pod exits.
	if unlockErr := driver.Unlock(); unlockErr != nil {
		return errors.Join(err, fmt.Errorf("failed to release the schema migration lock: %w", unlockErr))
	}
	return err
}

// lockedDriver is a driver whose migration lock the caller already holds.
type lockedDriver struct{ database.Driver }

func (lockedDriver) Lock() error   { return nil }
func (lockedDriver) Unlock() error { return nil }

// migrateLocked applies the migrations of this build. The caller holds the migration lock.
func migrateLocked(driver database.Driver, files source.Driver, log *logger.Logger) error {
	if err := resetDirtyVersion(driver, files, log); err != nil {
		return err
	}

	// Create schema migrator
	m, err := migrate.NewWithInstance("iofs", files, "postgres", lockedDriver{driver})
	if err != nil {
		return fmt.Errorf("failed to create schema migrator: %w", err)
	}

	// Not before the migration lock is held, the wait for another pod's migration can take longer.
	if err := driver.Run(strings.NewReader(migrationLockTimeoutSQL)); err != nil {
		return fmt.Errorf("failed to limit lock waits: %w", err)
	}

	// Run schema migrations
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		err = fmt.Errorf("schema migration failed: %w", err)
		// A dirty version stops pods of every release.
		return errors.Join(err, resetDirtyVersion(driver, files, log))
	}

	version, dirty, _ := m.Version()
	if dirty {
		log.Warn("Database schema is in dirty state", "version", version)
	} else {
		log.Info("Database schema applied", "version", version)
	}

	return nil
}

// resetDirtyVersion sets the version back to the previous migration when it's dirty, so that Up applies the
// failed or interrupted file again. PostgreSQL may have completed that file after the pod was gone, so every
// file has to be safe to apply twice.
//
// The version is also dirty while another pod migrates, so the caller has to hold the migration lock.
func resetDirtyVersion(driver database.Driver, files source.Driver, log *logger.Logger) error {
	version, dirty, err := driver.Version()
	if err != nil {
		return fmt.Errorf("failed to read schema version: %w", err)
	}
	if !dirty {
		return nil
	}

	previous, err := previousVersion(files, version)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("schema version %d is dirty and this build has no migration file for it, "+
			"start a maas-api release that contains it and do not force the version", version)
	}
	if err != nil {
		return fmt.Errorf("failed to read schema migration files: %w", err)
	}
	// A backup can hold a lock on schema_migrations. Key lookups don't read that table, so wait for it.
	if err := driver.Run(strings.NewReader(noLockTimeoutSQL)); err != nil {
		return fmt.Errorf("failed to turn off lock_timeout: %w", err)
	}
	if err := driver.SetVersion(previous, false); err != nil {
		return fmt.Errorf("failed to reset schema version %d: %w", version, err)
	}
	log.Warn("Schema migration failed or was interrupted, it will be applied again", "version", version)
	return nil
}

// previousVersion returns the number of the migration before version, or database.NilVersion for the first one.
// It returns fs.ErrNotExist when this build has no file for version.
func previousVersion(files source.Driver, version int) (int, error) {
	first, err := files.First()
	if err != nil {
		return 0, err
	}
	if version == int(first) { //nolint:gosec // G115: migration numbers are small
		return database.NilVersion, nil
	}
	previous, err := files.Prev(uint(version)) //nolint:gosec // G115: migration numbers are small
	return int(previous), err                  //nolint:gosec // G115: migration numbers are small
}

// configureConnectionPool sets optimal connection pool settings.
func configureConnectionPool(db *sql.DB) {
	maxOpenConns, _ := env.GetInt("DB_MAX_OPEN_CONNS", defaultMaxOpenConns)
	maxIdleConns, _ := env.GetInt("DB_MAX_IDLE_CONNS", defaultMaxIdleConns)
	connMaxLifetimeSecs, _ := env.GetInt("DB_CONN_MAX_LIFETIME_SECONDS", defaultConnMaxLifetimeSecs)

	db.SetMaxOpenConns(maxOpenConns)
	db.SetMaxIdleConns(maxIdleConns)
	db.SetConnMaxLifetime(time.Duration(connMaxLifetimeSecs) * time.Second)
}
