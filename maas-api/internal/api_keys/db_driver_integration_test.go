//go:build integration

package api_keys

import (
	"crypto/rand"
	"database/sql"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

const (
	migrationTestTenant = "test-tenant"
	addColumnMigration  = "ALTER TABLE api_keys ADD COLUMN from_newer_build TEXT NOT NULL DEFAULT ''"
)

// This release doesn't start on a schema it has no migration for, and leaves it unchanged.
func TestPostgresStore_NewerSchemaFailsStartup(t *testing.T) {
	// given a database that another build has migrated further
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	buildVersion, _ := schemaVersion(t, db)
	require.NoError(t, applyNextMigration(t, databaseURL, buildVersion+1, addColumnMigration))

	// when
	_, err := NewPostgresStoreFromURL(t.Context(), logger.Development(), databaseURL, migrationTestTenant)

	// then
	require.ErrorContains(t, err, fmt.Sprintf("no migration found for version %d", buildVersion+1))
	requireMigrationLockFree(t, db)
	version, dirty := schemaVersion(t, db)
	assert.Equal(t, buildVersion+1, version)
	assert.False(t, dirty)
}

func TestPostgresStore_VersionWithoutFileFailsStartup(t *testing.T) {
	// given a version below the last migration of this build that has no file
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	_, err := db.ExecContext(t.Context(), "UPDATE schema_migrations SET version = 0")
	require.NoError(t, err)

	// when
	_, err = NewPostgresStoreFromURL(t.Context(), logger.Development(), databaseURL, migrationTestTenant)

	// then
	require.ErrorIs(t, err, fs.ErrNotExist)
	requireMigrationLockFree(t, db)
}

func TestPostgresStore_DirtyNewerSchemaFailsStartup(t *testing.T) {
	// given a migration of another build that failed
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	store, _ := startStore(t, databaseURL)
	require.NoError(t, store.Close())
	buildVersion, _ := schemaVersion(t, db)
	require.Error(t, applyNextMigration(t, databaseURL, buildVersion+1, "SELECT 1/0"))

	// when
	_, err := NewPostgresStoreFromURL(t.Context(), logger.Development(), databaseURL, migrationTestTenant)

	// then
	require.ErrorContains(t, err, fmt.Sprintf("schema version %d is dirty and this build has no migration file for it", buildVersion+1))
	requireMigrationLockFree(t, db)
	version, dirty := schemaVersion(t, db)
	assert.Equal(t, buildVersion+1, version)
	assert.True(t, dirty)
}

func TestPostgresStore_StartsOnSameSchema(t *testing.T) {
	// given
	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	first, _ := startStore(t, databaseURL)
	addTestKey(t, first, "existing")
	buildVersion, _ := schemaVersion(t, db)

	// when
	second, warnings := startStore(t, databaseURL)

	// then
	assert.Zero(t, warnings.Len())
	requireActiveKey(t, second, "existing")
	requireMigrationLockFree(t, db)
	version, dirty := schemaVersion(t, db)
	assert.Equal(t, buildVersion, version)
	assert.False(t, dirty)
}

// newTestDatabase creates an empty database on the server of TEST_DATABASE_URL, because these tests
// change the schema version that all other tests rely on. The user needs the CREATEDB privilege.
func newTestDatabase(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	serverURL := os.Getenv("TEST_DATABASE_URL")
	if serverURL == "" {
		t.Skip("Skipping integration test (TEST_DATABASE_URL not set)")
	}
	databaseURL, err := url.Parse(serverURL)
	require.NoError(t, err)
	server := openTestDatabase(t, serverURL)

	name := "maas_api_test_" + strings.ToLower(rand.Text())
	_, err = server.Exec("CREATE DATABASE " + name)
	require.NoError(t, err)
	t.Cleanup(func() {
		// golang-migrate doesn't return its connection to the pool, so closing the store leaves a session.
		_, err := server.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		assert.NoError(t, err)
	})

	databaseURL.Path = "/" + name
	// A dbname or database query parameter overrides the path, and the tests would then migrate the
	// database of TEST_DATABASE_URL.
	var connected string
	row := openTestDatabase(t, databaseURL.String()).QueryRowContext(t.Context(), "SELECT current_database()")
	require.NoError(t, row.Scan(&connected))
	require.Equal(t, name, connected, "TEST_DATABASE_URL has to name its database in the path")
	return databaseURL.String()
}

func openTestDatabase(t *testing.T, databaseURL string) *sql.DB {
	t.Helper()

	db, err := sql.Open("pgx", databaseURL)
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

// startStore opens the store like maas-api does and returns the warnings it logged.
func startStore(t *testing.T, databaseURL string) (*PostgresStore, *observer.ObservedLogs) {
	t.Helper()

	core, warnings := observer.New(zapcore.WarnLevel)
	log := logger.Development()
	log.SugaredLogger = zap.New(core).Sugar()
	store, err := NewPostgresStoreFromURL(t.Context(), log, databaseURL, migrationTestTenant)
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	return store, warnings
}

// applyNextMigration migrates the database like a build that has one more file than this one.
func applyNextMigration(t *testing.T, databaseURL string, version int, statement string) error {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, schema.FS))
	file := filepath.Join(dir, fmt.Sprintf("%04d_next.up.sql", version))
	require.NoError(t, os.WriteFile(file, []byte(statement), 0o600))
	files, err := iofs.New(os.DirFS(dir), ".")
	require.NoError(t, err)

	driver, err := postgres.WithInstance(openTestDatabase(t, databaseURL), &postgres.Config{})
	require.NoError(t, err)
	defer driver.Close()
	m, err := migrate.NewWithInstance("iofs", files, "postgres", driver)
	require.NoError(t, err)
	return m.Up()
}

func schemaVersion(t *testing.T, db *sql.DB) (int, bool) {
	t.Helper()

	var version int
	var dirty bool
	row := db.QueryRowContext(t.Context(), "SELECT version, dirty FROM schema_migrations")
	require.NoError(t, row.Scan(&version, &dirty))
	return version, dirty
}

func addTestKey(t *testing.T, store *PostgresStore, name string) {
	t.Helper()

	require.NoError(t, store.AddKey(t.Context(), "alice", name, "hash-"+name, name, "",
		[]string{"group1"}, "subscription1", migrationTestTenant, nil, false, "", ""))
}

func requireActiveKey(t *testing.T, store *PostgresStore, name string) {
	t.Helper()

	key, err := store.GetByHash(t.Context(), "hash-"+name)
	require.NoError(t, err)
	assert.Equal(t, name, key.ID)
	assert.Equal(t, StatusActive, key.Status)
}

// migrationLockID returns the key of the advisory lock that golang-migrate takes in this database.
func migrationLockID(t *testing.T, db *sql.DB) string {
	t.Helper()

	var databaseName, schemaName string
	row := db.QueryRowContext(t.Context(), "SELECT current_database(), current_schema()")
	require.NoError(t, row.Scan(&databaseName, &schemaName))
	id, err := database.GenerateAdvisoryLockId(databaseName, schemaName, postgres.DefaultMigrationsTable)
	require.NoError(t, err)
	return id
}

func requireMigrationLockFree(t *testing.T, db *sql.DB) {
	t.Helper()

	var free bool
	row := db.QueryRowContext(t.Context(), "SELECT pg_try_advisory_xact_lock($1)", migrationLockID(t, db))
	require.NoError(t, row.Scan(&free))
	require.True(t, free, "a session still holds the migration lock")
}

func waitForLockWaiters(t *testing.T, db *sql.DB, want int) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var waiting int
		row := db.QueryRowContext(t.Context(), `
			SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
		require.NoError(c, row.Scan(&waiting))
		require.Equal(c, want, waiting)
	}, 10*time.Second, 20*time.Millisecond)
}
