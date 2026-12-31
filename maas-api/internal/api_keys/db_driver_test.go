package api_keys //nolint:testpackage // Tests the unexported migrateSchema.

import (
	"errors"
	"testing"
	"testing/fstest"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/stub"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/db/schema"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

var errUnlock = errors.New("unlock failed")

// keptLock is a driver that can't release the migration lock.
type keptLock struct{ database.Driver }

func (keptLock) Unlock() error { return errUnlock }

// The session of a start that keeps the migration lock blocks every later start.
func TestMigrateSchema_FailsWhenLockIsNotReleased(t *testing.T) {
	files, err := iofs.New(schema.FS, ".")
	require.NoError(t, err)

	tests := []struct {
		name            string
		databaseVersion int
	}{
		{name: "empty database", databaseVersion: database.NilVersion},
		{name: "schema of this build", databaseVersion: 9},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			driver := keptLock{&stub.Stub{CurrentVersion: tt.databaseVersion}}

			err := migrateSchema(driver, files, logger.Development())

			require.ErrorIs(t, err, errUnlock)
		})
	}
}

func TestMigrateSchema_DirtyVersion(t *testing.T) {
	files, err := iofs.New(fstest.MapFS{
		"0001_a.up.sql": {Data: []byte("a")},
		"0003_c.up.sql": {Data: []byte("c")},
		"0004_d.up.sql": {Data: []byte("d")},
	}, ".")
	require.NoError(t, err)

	t.Run("applies the file again", func(t *testing.T) {
		for version, want := range map[int][]string{1: {"a", "c", "d"}, 3: {"c", "d"}, 4: {"d"}} {
			driver := &stub.Stub{CurrentVersion: version, IsDirty: true}

			err := migrateSchema(driver, files, logger.Development())

			require.NoError(t, err)
			assert.Equal(t, append([]string{noLockTimeoutSQL, migrationLockTimeoutSQL}, want...), driver.MigrationSequence)
			assert.Equal(t, 4, driver.CurrentVersion)
			assert.False(t, driver.IsDirty)
		}
	})

	t.Run("fails without the file", func(t *testing.T) {
		for _, version := range []int{2, 5} {
			driver := &stub.Stub{CurrentVersion: version, IsDirty: true}

			err := migrateSchema(driver, files, logger.Development())

			require.ErrorContains(t, err, "this build has no migration file for it")
			assert.Empty(t, driver.MigrationSequence)
			assert.Equal(t, version, driver.CurrentVersion)
			assert.True(t, driver.IsDirty)
		}
	})
}
