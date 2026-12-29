//go:build integration

package api_keys

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

// NewTestDatabase creates an empty database on the server of TEST_DATABASE_URL and returns its URL.
func NewTestDatabase(t *testing.T) string {
	t.Helper()

	serverURL := os.Getenv("TEST_DATABASE_URL")
	require.NotEmpty(t, serverURL, "TEST_DATABASE_URL has to name a PostgreSQL server")
	server, err := sql.Open("pgx", serverURL)
	require.NoError(t, err)
	var superuser bool
	require.NoError(t, server.QueryRowContext(t.Context(), "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser))
	require.False(t, superuser, "the user in TEST_DATABASE_URL must not be a superuser, or a migration that needs one passes")

	name := fmt.Sprintf("maas_test_%d", time.Now().UnixNano())
	_, err = server.ExecContext(t.Context(), "CREATE DATABASE "+name)
	require.NoError(t, err)
	t.Cleanup(func() {
		// golang-migrate doesn't return its connection to the pool, so closing the store leaves a session.
		_, err := server.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		assert.NoError(t, err)
		_ = server.Close()
	})
	databaseURL, err := url.Parse(serverURL)
	require.NoError(t, err)
	databaseURL.Path = "/" + name
	// A dbname or database query parameter overrides the path, and the tests would then change the
	// database of TEST_DATABASE_URL.
	var connected string
	row := openTestDatabase(t, databaseURL.String()).QueryRowContext(t.Context(), "SELECT current_database()")
	require.NoError(t, row.Scan(&connected))
	require.Equal(t, name, connected, "TEST_DATABASE_URL has to name its database in the path")
	return databaseURL.String()
}

func testDatabaseURLs(t *testing.T) (writeURL, readURL string) {
	t.Helper()

	writeURL = NewTestDatabase(t)

	// A separate TEST_READ_DATABASE_URL should point to a real replica. Using the
	// writable URL still creates two independent database/sql pools, which is enough
	// to exercise pool selection and fallback with the real PostgreSQL driver.
	replicaURL := os.Getenv("TEST_READ_DATABASE_URL")
	if replicaURL == "" {
		return writeURL, writeURL
	}
	primary, err := url.Parse(writeURL)
	require.NoError(t, err)
	replica, err := url.Parse(replicaURL)
	require.NoError(t, err)
	replica.Path = primary.Path
	waitForDatabase(t, replica.String())
	return writeURL, replica.String()
}

// waitForDatabase waits until the replica has the new database.
func waitForDatabase(t *testing.T, databaseURL string) {
	t.Helper()

	db, err := sql.Open("pgx", databaseURL)
	require.NoError(t, err)
	defer db.Close()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.NoError(c, db.PingContext(t.Context()))
	}, 15*time.Second, 100*time.Millisecond)
}

func waitForReadReplication(t *testing.T, store *PostgresStore, keyHash string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Poll the read pool directly, rather than through GetByHash, so this setup
	// synchronization cannot be satisfied by the primary fallback. With a real
	// asynchronous replica, AddKey can commit on the primary before the row is
	// locally visible; asserting immediately would test replication timing rather
	// than whether API-key verification uses the read pool.
	var lastErr error
	for {
		var visible bool
		err := store.readDB.QueryRowContext(
			ctx,
			`SELECT EXISTS(
				SELECT 1 FROM api_keys
				WHERE key_hash = $1 AND tenant = $2 AND deleted_at IS NULL
			)`,
			keyHash,
			store.tenantName,
		).Scan(&visible)
		if err == nil && visible {
			return
		}
		if err != nil {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			if lastErr != nil {
				t.Fatalf("timed out waiting for key hash on read replica; last error: %v", lastErr)
			}
			t.Fatalf("timed out waiting for key hash on read replica")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func TestPostgresStoreFromURLs_APIKeyVerificationUsesReadPool(t *testing.T) {
	ctx := context.Background()
	writeURL, readURL := testDatabaseURLs(t)
	store, err := NewPostgresStoreFromURLs(ctx, logger.Development(), writeURL, readURL, "test-tenant")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, store.Close())
	}()

	keyHash := uuid.New().String()
	require.NoError(t, store.AddKey(ctx, "integration-user", uuid.New().String(), keyHash,
		"integration-key", "", nil, "integration-subscription", "test-tenant", nil, false, nil, KeyOrigin{}))

	waitForReadReplication(t, store, keyHash)

	// Closing only the writable pool proves that the validation lookup does not depend
	// on it when the read pool is healthy. Close is idempotent, so deferred cleanup is safe.
	require.NoError(t, store.writeDB.Close())

	key, err := store.GetByHash(ctx, keyHash)
	require.NoError(t, err)
	require.NotNil(t, key)
	assert.Equal(t, "integration-user", key.Username)
	assert.Equal(t, StatusActive, key.Status)
	assert.True(t, store.readHealthy.Load())
}

func TestPostgresStoreFromURLs_APIKeyVerificationFallsBackToWritePool(t *testing.T) {
	ctx := context.Background()
	writeURL, readURL := testDatabaseURLs(t)
	store, err := NewPostgresStoreFromURLs(ctx, logger.Development(), writeURL, readURL, "test-tenant")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, store.Close())
	}()

	keyHash := uuid.New().String()
	require.NoError(t, store.AddKey(ctx, "integration-user", uuid.New().String(), keyHash,
		"integration-key", "", nil, "integration-subscription", "test-tenant", nil, false, nil, KeyOrigin{}))

	require.NoError(t, store.readDB.Close())

	key, err := store.GetByHash(ctx, keyHash)
	require.NoError(t, err)
	require.NotNil(t, key)
	assert.Equal(t, "integration-user", key.Username)
	assert.Equal(t, uint64(1), store.metrics.fallbacks.Load())
	assert.False(t, store.readHealthy.Load())
}

func TestPostgresStoreFromURLs_UnreachableReadPoolFailsStartup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	writeURL, _ := testDatabaseURLs(t)
	unreachableReadURL := "postgres://127.0.0.1:1/maas?sslmode=disable&connect_timeout=1"
	_, err := NewPostgresStoreFromURLs(ctx, logger.Development(), writeURL, unreachableReadURL, "test-tenant")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to read-only PostgreSQL")
}
