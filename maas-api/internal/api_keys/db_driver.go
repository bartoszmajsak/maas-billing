package api_keys

import (
	"context"
	"database/sql"
	"database/sql/driver"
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

	// concurrentMigrationsLockKey is the PostgreSQL advisory lock for concurrent migrations. Releases that share
	// a database have to use the same key, so it can't change. The keys of golang-migrate have only 32 bits.
	concurrentMigrationsLockKey int64 = 0x6d6161735f696478

	concurrentMigrationsPollInterval = 500 * time.Millisecond
	concurrentMigrationsMaxAttempts  = 5
)

// invalidIndexMaxWait limits how long a start waits for other sessions to replace an invalid index. The tests shorten it.
var invalidIndexMaxWait = 30 * time.Second

// concurrentMigration defines a migration that must run outside a transaction block.
// This is because golang-migrate wraps each migration in a transaction, which prevents statements
// like CREATE INDEX CONCURRENTLY. These run separately after the main migration runner.
// Each one creates the index that it's named after.
type concurrentMigration struct {
	name string
	sql  string
}

// Append new concurrent migrations to this list.
var concurrentMigrations = []concurrentMigration{
	{
		name: "idx_api_keys_labels_gin",
		sql:  "CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_api_keys_labels_gin ON api_keys USING GIN (labels jsonb_path_ops)",
	},
	// Future concurrent indexes go here.
}

// NewPostgresStoreFromURL creates a PostgreSQL store from a writable connection URL.
// It automatically applies database schema migrations on startup using golang-migrate.
// URL format: postgresql://user:password@host:port/database
// tenantName is used to filter all database queries to enforce tenant isolation.
func NewPostgresStoreFromURL(ctx context.Context, log *logger.Logger, databaseURL string, tenantName string) (*PostgresStore, error) {
	return NewPostgresStoreFromURLs(ctx, log, databaseURL, "", tenantName)
}

// NewPostgresStoreFromURLs creates a PostgreSQL store with separate writable and
// optional read-only connection pools. Schema migrations run only against the
// writable pool. An explicitly configured read pool must be reachable at startup.
//
// The two pools are intentionally not interchangeable. The writable pool owns schema
// state and every mutation. The read pool keeps the API-key validation hot path and
// administrative queries local to a cluster. Read routing is an explicit consistency
// contract: revocation visibility is bounded by asynchronous replication lag.
func NewPostgresStoreFromURLs(ctx context.Context, log *logger.Logger, writeURL, readURL string, tenantName string) (*PostgresStore, error) {
	writeURL = strings.TrimSpace(writeURL)
	readURL = strings.TrimSpace(readURL)

	if err := validateDatabaseURL(writeURL); err != nil {
		return nil, fmt.Errorf("invalid database URL: writable database %w", err)
	}
	if readURL != "" {
		if err := validateDatabaseURL(readURL); err != nil {
			return nil, fmt.Errorf("invalid database URL: read-only database %w", err)
		}
		readURL = encodeCredentials(readURL)
	}
	writeURL = encodeCredentials(writeURL)

	writeDB, err := sql.Open("pgx", writeURL)
	if err != nil {
		return nil, fmt.Errorf("failed to open writable PostgreSQL connection: %w", err)
	}

	configureConnectionPool(writeDB)

	// Ping before migration so network, authentication, and TLS failures are reported as
	// connection failures rather than as confusing migration errors. Startup remains
	// fail-closed for the primary because no read replica can substitute for schema
	// ownership or writable state.
	if err := writeDB.PingContext(ctx); err != nil {
		writeDB.Close()
		return nil, fmt.Errorf("failed to connect to writable PostgreSQL: %w", err)
	}

	// Apply ordinary and concurrent migrations before opening the read pool. PostgreSQL
	// replicas receive DDL through replication; executing it directly against a read-only
	// endpoint would fail and could also hide a topology where the replica is not actually
	// following this primary.
	newerSchema, err := runMigrations(writeDB, log)
	if err != nil {
		writeDB.Close()
		return nil, fmt.Errorf("failed to apply schema migrations: %w", err)
	}
	// A newer release may have dropped an index that this build still creates.
	if !newerSchema {
		if err := runConcurrentMigrations(ctx, writeDB, log); err != nil {
			writeDB.Close()
			return nil, fmt.Errorf("failed to apply concurrent migrations: %w", err)
		}
	}

	readDB := writeDB
	if readURL != "" {
		readDB, err = sql.Open("pgx", readURL)
		if err != nil {
			writeDB.Close()
			return nil, fmt.Errorf("failed to open read-only PostgreSQL connection: %w", err)
		}
		configureConnectionPool(readDB)
		// A configured read endpoint is also fail-closed at startup. Falling back silently
		// here would make a GitOps typo or missing Service look like a successful rollout
		// while every local read, including API-key validation, crosses clusters to
		// the primary.
		if err := readDB.PingContext(ctx); err != nil {
			readDB.Close()
			writeDB.Close()
			return nil, fmt.Errorf("failed to connect to read-only PostgreSQL: %w", err)
		}
		log.Info("Connected to PostgreSQL read replica", "tenant", tenantName)
	}

	log.Info("Connected to PostgreSQL database (schema applied)", "tenant", tenantName, "read_replica_configured", readURL != "")
	store := &PostgresStore{
		writeDB:    writeDB,
		readDB:     readDB,
		logger:     log,
		tenantName: tenantName,
		metrics:    newStoreMetrics(),
	}
	store.readHealthy.Store(true)
	return store, nil
}

func validateDatabaseURL(databaseURL string) error {
	if !strings.HasPrefix(databaseURL, "postgresql://") && !strings.HasPrefix(databaseURL, "postgres://") {
		return errors.New("must start with postgresql:// or postgres://")
	}
	return nil
}

// runMigrations applies database schema migrations using golang-migrate.
// It reports whether the database already has a newer schema than this build. Such a database is left unchanged.
func runMigrations(db *sql.DB, log *logger.Logger) (bool, error) {
	// Create migration source from embedded schema files
	files, err := iofs.New(schema.FS, ".")
	if err != nil {
		return false, fmt.Errorf("failed to create schema migration source: %w", err)
	}
	latest, err := latestVersion(files)
	if err != nil {
		return false, fmt.Errorf("failed to read schema migration files: %w", err)
	}

	// Create database driver for schema migrations
	driver, err := postgres.WithInstance(db, &postgres.Config{})
	if err != nil {
		return false, fmt.Errorf("failed to create schema migration driver: %w", err)
	}

	return migrateSchema(driver, files, latest, log)
}

// migrateSchema reads the version and migrates under one hold of the migration lock, so that no other
// build can change the schema in between. All builds use this lock, one pod at a time gets past it.
func migrateSchema(driver database.Driver, files source.Driver, latest uint, log *logger.Logger) (bool, error) {
	if err := driver.Lock(); err != nil {
		return false, fmt.Errorf("failed to get the schema migration lock: %w", err)
	}
	newerSchema, err := migrateLocked(driver, files, latest, log)
	// A session that keeps the lock blocks every later start until this pod exits.
	if unlockErr := driver.Unlock(); unlockErr != nil {
		return false, errors.Join(err, fmt.Errorf("failed to release the schema migration lock: %w", unlockErr))
	}
	return newerSchema, err
}

// lockedDriver is a driver whose migration lock the caller already holds.
type lockedDriver struct{ database.Driver }

func (lockedDriver) Lock() error   { return nil }
func (lockedDriver) Unlock() error { return nil }

// migrateLocked applies the migrations of this build unless the database has a newer schema.
// The caller holds the migration lock.
func migrateLocked(driver database.Driver, files source.Driver, latest uint, log *logger.Logger) (bool, error) {
	if err := resetDirtyVersion(driver, files, log); err != nil {
		return false, err
	}
	databaseVersion, _, err := driver.Version()
	if err != nil {
		return false, fmt.Errorf("failed to read schema version: %w", err)
	}
	if databaseVersion > int(latest) {
		// The database stores only the last version, so a lower migration that was skipped goes unnoticed.
		log.Warn("Database schema is newer than this build, no migrations applied",
			"databaseVersion", databaseVersion, "buildVersion", latest)
		return true, nil
	}

	// Create schema migrator
	m, err := migrate.NewWithInstance("iofs", files, "postgres", lockedDriver{driver})
	if err != nil {
		return false, fmt.Errorf("failed to create schema migrator: %w", err)
	}

	// Not before the migration lock is held, the wait for another pod's migration can take longer.
	if err := driver.Run(strings.NewReader(migrationLockTimeoutSQL)); err != nil {
		return false, fmt.Errorf("failed to limit lock waits: %w", err)
	}

	// Run schema migrations
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		err = fmt.Errorf("schema migration failed: %w", err)
		// A dirty version stops pods of every release.
		return false, errors.Join(err, resetDirtyVersion(driver, files, log))
	}

	version, dirty, _ := m.Version()
	if dirty {
		log.Warn("Database schema is in dirty state", "version", version)
	} else {
		log.Info("Database schema applied", "version", version)
	}

	return false, nil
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
	if version == int(first) {
		return database.NilVersion, nil
	}
	previous, err := files.Prev(uint(version))
	return int(previous), err
}

// latestVersion returns the number of the last migration this build contains.
func latestVersion(files source.Driver) (uint, error) {
	latest, err := files.First()
	if err != nil {
		return 0, err
	}
	for {
		next, err := files.Next(latest)
		if errors.Is(err, fs.ErrNotExist) {
			return latest, nil
		}
		if err != nil {
			return 0, err
		}
		latest = next
	}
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

// Return the names of the concurrent migrations. (A convenience getter that supports better schema-migration integration testing.)
func ConcurrentMigrationNames() []string {
	names := make([]string, len(concurrentMigrations))
	for i, m := range concurrentMigrations {
		names[i] = m.name
	}
	return names
}

// Apply schema migrations that cannot be run inside a transaction block and must be run concurrently.
// If they can run inside a transaction block then the correct place is in the runMigrations function.
func runConcurrentMigrations(ctx context.Context, db *sql.DB, log *logger.Logger) error {
	// The advisory lock belongs to a session, so everything runs on one connection.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to get a connection for concurrent migrations: %w", err)
	}
	// ErrBadConn closes the connection instead of returning it to the pool. The end of the session releases the
	// lock, also after an error.
	defer func() {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}()

	// These limits can be set for the database or the role. A build that takes longer would fail at every start.
	// PostgreSQL before 17 has no transaction_timeout. createIndex sets lock_timeout.
	//
	// With a valid index no statement of the start needs a writable database. A standby would pass, and then every
	// key creation and revocation would fail. Pgpool-II sends a query for transaction_read_only to a standby, but not
	// together with set_config.
	var readOnly bool
	err = conn.QueryRowContext(ctx, `
		SELECT count(set_config(name, '0', false)), current_setting('transaction_read_only')::bool
		FROM pg_settings WHERE name IN ('statement_timeout', 'transaction_timeout')`).Scan(new(int), &readOnly)
	if err != nil {
		return fmt.Errorf("failed to disable timeouts for concurrent migrations: %w", err)
	}
	if readOnly {
		return errors.New("writable PostgreSQL is read-only, it is a standby or has default_transaction_read_only set")
	}

	for _, m := range concurrentMigrations {
		if err := runConcurrentMigration(ctx, conn, m, log); err != nil {
			return fmt.Errorf("concurrent migration %q failed: %w", m.name, err)
		}
	}
	return nil
}

// runConcurrentMigration creates the index of m, or replaces it when it's invalid.
//
// Only the session with the advisory lock does that, the others poll. They can't wait in pg_advisory_lock:
// CREATE INDEX CONCURRENTLY waits for older statements to end, also for a blocked one, which is a deadlock.
// Releases without the lock, such as 3.6.0, can still make it fail, so a failed attempt is repeated.
//
// An invalid index only makes searches by label slow. The start goes on when other sessions don't let it be replaced.
func runConcurrentMigration(ctx context.Context, conn *sql.Conn, m concurrentMigration, log *logger.Logger) error {
	locked, waiting, attempts := false, false, 0
	var failure error
	for deadline := time.Now().Add(invalidIndexMaxWait); ; {
		// Before the lookup, because the previous owner of the lock may just have replaced the index.
		if !locked {
			if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", concurrentMigrationsLockKey).Scan(&locked); err != nil {
				return fmt.Errorf("failed to get the lock: %w", err)
			}
		}
		state, err := findIndex(ctx, conn, m.name)
		if err != nil || state == indexValid {
			return err
		}
		if state != indexMissing && (attempts == concurrentMigrationsMaxAttempts || time.Until(deadline) <= 0) {
			if state == indexBuilding {
				log.Info("Starting while another session creates the index", "name", m.name)
				return nil
			}
			pids, err := openTransactions(ctx, conn, m.name)
			if err != nil {
				return err
			}
			log.Warn("Starting without a valid index, the next start tries again", "name", m.name, "openTransactionPIDs", pids)
			return nil
		}

		switch {
		case !locked || state == indexBuilding:
			if !waiting {
				log.Info("Waiting for another session that creates the index", "name", m.name)
				waiting = true
			}
		case attempts == concurrentMigrationsMaxAttempts:
			return errors.Join(fmt.Errorf("index is %s after %d attempts", state, attempts), failure)
		default:
			attempts++
			log.Info("Applying concurrent migration", "name", m.name, "index", state, "attempt", attempts)
			failure = createIndex(ctx, conn, m, state, deadline)
			if failure == nil {
				// The statement also succeeds when another session has created an invalid index.
				continue
			}
			if conn.PingContext(ctx) != nil {
				// The session has ended, and with it the lock.
				return failure
			}
			log.Warn("Concurrent migration failed", "name", m.name, "attempt", attempts, "error", failure)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(concurrentMigrationsPollInterval):
		}
	}
}

type indexState string

const (
	indexMissing  indexState = "missing"
	indexInvalid  indexState = "invalid" // PostgreSQL updates the index on every write, but doesn't use it
	indexBuilding indexState = "building"
	indexValid    indexState = "valid"
)

// findIndex looks in the schema that the migrations create the tables in. The search_path can have others, with
// the index of another installation.
func findIndex(ctx context.Context, conn *sql.Conn, name string) (indexState, error) {
	var state indexState
	err := conn.QueryRowContext(ctx, `
		SELECT CASE
			WHEN indisvalid THEN 'valid'
			WHEN EXISTS (SELECT 1 FROM pg_stat_progress_create_index WHERE index_relid = indexrelid) THEN 'building'
			ELSE 'invalid'
		END
		FROM pg_index WHERE indexrelid = to_regclass(format('%I.%I', current_schema(), $1::text))`, name).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return indexMissing, nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to look up the index: %w", err)
	}
	return state, nil
}

// openTransactions returns the sessions that can block the replacement of an index: they have used its table or keep
// an old snapshot, for longer than a query of maas-api takes. pg_blocking_pids is empty once the wait has ended.
func openTransactions(ctx context.Context, conn *sql.Conn, name string) (string, error) {
	var pids string
	err := conn.QueryRowContext(ctx, `
		SELECT coalesce(string_agg(pid::text, ', ' ORDER BY pid), '')
		FROM pg_stat_activity
		WHERE datname = current_database() AND pid <> pg_backend_pid()
			-- xact_start and backend_xmin are hidden for sessions of other roles
			AND coalesce(xact_start < now() - interval '1 second', true)
			AND (backend_xmin IS NOT NULL OR pid IN (
				SELECT pid FROM pg_locks WHERE granted AND relation = (
					SELECT indrelid FROM pg_index WHERE indexrelid = to_regclass(format('%I.%I', current_schema(), $1::text)))))`, name).Scan(&pids)
	if err != nil {
		return "", fmt.Errorf("failed to look up open transactions: %w", err)
	}
	return pids, nil
}

// createIndex creates the index of m, and drops it first when it's invalid. Both wait for open transactions.
//
// The deadline is for an invalid index only. A missing one is worth the wait, because a backup during the first start
// would otherwise leave an invalid index until the next start. PostgreSQL limits each wait, but not the time to build.
func createIndex(ctx context.Context, conn *sql.Conn, m concurrentMigration, state indexState, deadline time.Time) error {
	limitWaits := func() error {
		var lockTimeout time.Duration // 0 is no limit
		if state == indexInvalid {
			lockTimeout = max(time.Until(deadline), time.Millisecond)
		}
		_, err := conn.ExecContext(ctx, fmt.Sprintf("SET lock_timeout = %d", lockTimeout.Milliseconds()))
		return err
	}

	if state == indexInvalid {
		if err := limitWaits(); err != nil {
			return fmt.Errorf("failed to set lock_timeout: %w", err)
		}
		if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+m.name); err != nil {
			return fmt.Errorf("failed to drop the invalid index: %w", err)
		}
	}
	if err := limitWaits(); err != nil {
		return fmt.Errorf("failed to set lock_timeout: %w", err)
	}
	_, err := conn.ExecContext(ctx, m.sql)
	return err
}
