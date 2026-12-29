//go:build integration

package api_keys_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/api_keys"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

// TestPostgresUpgradeFromReleasedSchema starts maas-api on databases that released versions left behind.
// RHOAI 3.5.0 to 3.5.6 end at version 5, 3.6.0 at version 7 and 3.5.7 at version 9. A 3.5.7 database
// that was recovered by hand has the columns of 8 and 9, but its version was set back to 7.
func TestPostgresUpgradeFromReleasedSchema(t *testing.T) {
	const oldestReleased = 5

	newInstall := api_keys.NewTestDatabase(t)
	openStore(t, newInstall, "tenant-a")
	wantVersion, wantSchema := schemaVersion(t, newInstall), describeSchema(t, newInstall)

	type database struct {
		applied  int    // last migration whose changes the database has
		recorded int    // version in schema_migrations, the keys are older than the migrations after it
		index    string // created by the release outside of the migration files
	}
	databases := map[string]database{
		"from 3.5.6": {applied: 5, recorded: 5},
		"from 3.6.0": {
			applied: 7, recorded: 7,
			index: "CREATE INDEX idx_api_keys_labels_gin ON api_keys USING GIN (labels jsonb_path_ops)",
		},
		"from 3.5.7":                    {applied: 9, recorded: 9},
		"from 3.5.7, recovered by hand": {applied: 9, recorded: 7},
	}
	// The recovery from an interrupted migration sets the version back and applies the file again.
	files, err := fs.Glob(schema.FS, "*.up.sql")
	require.NoError(t, err)
	for version := oldestReleased; version <= len(files); version++ {
		databases[fmt.Sprintf("version set back from %d", version)] = database{applied: version, recorded: version - 1}
	}

	for name, tc := range databases {
		t.Run(name, func(t *testing.T) {
			dbURL := api_keys.NewTestDatabase(t)
			db := openDB(t, dbURL)
			migrateTo(t, dbURL, tc.recorded)
			for _, tenant := range []string{"tenant-a", "tenant-b"} {
				_, err := db.ExecContext(t.Context(), `INSERT INTO api_keys (id, username, name, key_hash, user_groups, subscription, tenant, status)
					VALUES ('old-' || $1, 'alice', 'old', 'old-hash-' || $1, '{group1}', 'subscription1', $1, 'active'),
						('same-name-' || $1, 'alice', 'old', 'same-name-hash-' || $1, '{group1}', 'subscription1', $1, 'active'),
						('long-name-' || $1, 'alice', repeat('n', 300), 'long-name-hash-' || $1, '{group1}', 'subscription1', $1, 'active'),
						('revoked-' || $1, 'alice', 'revoked', 'revoked-hash-' || $1, '{group1}', 'subscription1', $1, 'revoked')`, tenant)
				require.NoError(t, err)
			}
			if tc.applied > tc.recorded {
				migrateTo(t, dbURL, tc.applied)
			}
			if tc.applied >= 9 {
				_, err := db.ExecContext(t.Context(), "UPDATE api_keys SET display_name = 'Alice', issuer = 'https://issuer.example.com/realms/a'")
				require.NoError(t, err)
			}
			_, err := db.ExecContext(t.Context(), tc.index)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), "UPDATE schema_migrations SET version = $1", tc.recorded)
			require.NoError(t, err)
			oldKeys, oldCounts := apiKeyRows(t, dbURL), rowCounts(t, dbURL)

			openStore(t, dbURL, "tenant-a")

			upgradedKeys := apiKeyRows(t, dbURL)
			for id, key := range oldKeys {
				assert.Subset(t, upgradedKeys[id], key, "the upgrade changed the key %s", id)
			}
			assert.Subset(t, rowCounts(t, dbURL), oldCounts, "the upgrade changed the number of rows in a table")

			for _, tenant := range []string{"tenant-a", "tenant-b"} {
				store := openStore(t, dbURL, tenant)

				key, err := store.GetByHash(t.Context(), "old-hash-"+tenant)
				require.NoError(t, err)
				assert.Equal(t, "old-"+tenant, key.ID)
				_, err = store.GetByHash(t.Context(), "revoked-hash-"+tenant)
				require.ErrorIs(t, err, api_keys.ErrInvalidKey)

				require.NoError(t, store.AddKey(t.Context(), "alice", "new-"+tenant, "new-hash-"+tenant,
					"new", "", []string{"group1"}, "subscription1", tenant, nil, false, nil, api_keys.KeyOrigin{}))
				key, err = store.GetByHash(t.Context(), "new-hash-"+tenant)
				require.NoError(t, err)
				assert.Equal(t, "new-"+tenant, key.ID)
			}

			assert.Equal(t, wantVersion, schemaVersion(t, dbURL))
			assert.Equal(t, wantSchema, describeSchema(t, dbURL))
		})
	}
}

func openStore(t *testing.T, dbURL, tenant string) *api_keys.PostgresStore {
	t.Helper()
	store, err := api_keys.NewPostgresStoreFromURL(t.Context(), logger.Development(), dbURL, tenant)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func openDB(t *testing.T, dbURL string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// migrateTo applies the migrations up to and including last, as a release with only these files does.
func migrateTo(t *testing.T, dbURL string, last int) {
	t.Helper()
	names, err := fs.Glob(schema.FS, "*.up.sql")
	require.NoError(t, err)
	files := fstest.MapFS{}
	for _, name := range names {
		var version int
		_, err := fmt.Sscanf(name, "%04d_", &version)
		require.NoError(t, err)
		if version <= last {
			content, err := schema.FS.ReadFile(name)
			require.NoError(t, err)
			files[name] = &fstest.MapFile{Data: content}
		}
	}
	require.Len(t, files, last, "the build lacks a migration that a release contains")

	source, err := iofs.New(files, ".")
	require.NoError(t, err)
	driver, err := postgres.WithInstance(openDB(t, dbURL), &postgres.Config{})
	require.NoError(t, err)
	m, err := migrate.NewWithInstance("iofs", source, "postgres", driver)
	require.NoError(t, err)
	require.NoError(t, m.Up())
}

func schemaVersion(t *testing.T, dbURL string) string {
	t.Helper()
	var version int
	var dirty bool
	require.NoError(t, openDB(t, dbURL).QueryRowContext(t.Context(), "SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty))
	return fmt.Sprintf("%d dirty=%t", version, dirty)
}

// apiKeyRows returns all columns of every key by its ID.
func apiKeyRows(t *testing.T, dbURL string) map[string]map[string]any {
	t.Helper()
	var content []byte
	require.NoError(t, openDB(t, dbURL).QueryRowContext(t.Context(),
		"SELECT jsonb_object_agg(id, to_jsonb(api_keys)) FROM api_keys").Scan(&content))
	var rows map[string]map[string]any
	require.NoError(t, json.Unmarshal(content, &rows))
	return rows
}

// rowCounts returns the number of rows in every table.
func rowCounts(t *testing.T, dbURL string) map[string]int {
	t.Helper()
	var content []byte
	require.NoError(t, openDB(t, dbURL).QueryRowContext(t.Context(), `
		SELECT jsonb_object_agg(tablename, (xpath('//count/text()', query_to_xml('SELECT count(*) FROM ' || quote_ident(tablename), false, true, '')))[1]::text::int)
		FROM pg_tables WHERE schemaname = 'public'`).Scan(&content))
	var counts map[string]int
	require.NoError(t, json.Unmarshal(content, &counts))
	return counts
}

// describeSchema returns the columns, indexes and constraints of all tables, independent of the column order.
func describeSchema(t *testing.T, dbURL string) []string {
	t.Helper()
	rows, err := openDB(t, dbURL).QueryContext(t.Context(), `
		SELECT 'column ' || table_name || '.' || column_name || ' ' || data_type || ' nullable=' || is_nullable || ' default=' || coalesce(column_default, '')
		FROM information_schema.columns WHERE table_schema = 'public'
		UNION ALL
		SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public'
		UNION ALL
		SELECT 'constraint ' || conrelid::regclass || ' ' || conname || ' ' || pg_get_constraintdef(oid)
		FROM pg_constraint WHERE connamespace = 'public'::regnamespace
		ORDER BY 1`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		out = append(out, line)
	}
	require.NoError(t, rows.Err())
	return out
}
