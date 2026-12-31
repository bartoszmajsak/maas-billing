//go:build integration

package api_keys

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
)

// An upgrade from 3.5.6 runs the migrations 0006 to 0009. A pod can be killed in each of them.
func TestPostgresMigrationRecovery_KilledUpgrade(t *testing.T) {
	for _, version := range []int{6, 7, 8, 9} {
		t.Run(fmt.Sprintf("%04d", version), func(t *testing.T) {
			databaseURL := newTestDatabase(t)
			db := openTestDatabase(t, databaseURL)

			// given a database with a key, and a request that uses the table
			require.NoError(t, <-startMigrations(t, databaseURL, migrationsBefore(t, version)))
			_, err := db.ExecContext(t.Context(), `
				INSERT INTO api_keys (id, username, name, key_hash, user_groups, subscription, tenant)
				VALUES ('existing', 'alice', 'existing', 'hash-existing', '{group1}', 'subscription1', $1)`, migrationTestTenant)
			require.NoError(t, err)
			request, err := db.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			_, err = request.ExecContext(t.Context(), "SELECT id FROM api_keys")
			require.NoError(t, err)

			// given a pod of this release that is killed while its migration waits for the table
			dir := t.TempDir()
			require.NoError(t, os.CopyFS(dir, schema.FS))
			pod := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMigrationProcess$")
			pod.Env = append(os.Environ(), "MIGRATION_DATABASE_URL="+databaseURL, "MIGRATION_DIR="+dir)
			pod.Stdout, pod.Stderr = os.Stderr, os.Stderr
			require.NoError(t, pod.Start())
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				var waiting int
				row := db.QueryRowContext(t.Context(), "SELECT count(*) FROM pg_locks WHERE relation = 'api_keys'::regclass AND NOT granted")
				require.NoError(c, row.Scan(&waiting))
				require.Equal(c, 1, waiting)
			}, 10*time.Second, 20*time.Millisecond)
			require.NoError(t, pod.Process.Kill())
			require.Error(t, pod.Wait())
			// PostgreSQL would complete the migration without the pod, so end its session too.
			var ended bool
			row := db.QueryRowContext(t.Context(), "SELECT pg_terminate_backend(pid, 5000) FROM pg_locks WHERE relation = 'api_keys'::regclass AND NOT granted")
			require.NoError(t, row.Scan(&ended))
			require.True(t, ended)
			requireVersion(t, db, version, true)
			require.NoError(t, request.Commit())

			// when
			store, _ := startStore(t, databaseURL)

			// then
			requireActiveKey(t, store, "existing")
			requireMigrated(t, db, schema.FS, 9)
		})
	}
}

// migrationsBefore returns the files of a release that ends before version.
func migrationsBefore(t *testing.T, version int) fs.FS {
	t.Helper()

	names, err := fs.Glob(schema.FS, "*.up.sql")
	require.NoError(t, err)
	files := fstest.MapFS{}
	for _, name := range names {
		if name < fmt.Sprintf("%04d", version) {
			content, err := schema.FS.ReadFile(name)
			require.NoError(t, err)
			files[name] = sqlFile(string(content))
		}
	}
	return files
}
