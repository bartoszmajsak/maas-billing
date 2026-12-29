//go:build integration

package api_keys

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

const (
	labelsIndex = "idx_api_keys_labels_gin"
	testKeys    = 50000
)

// Several maas-api pods share one database, as replicas or as different tenants.
func TestPostgresConcurrentMigrations_ParallelStarts(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, db *sql.DB)
	}{
		{
			name:  "empty database",
			setup: func(*testing.T, *sql.DB) {},
		},
		{
			name: "index missing",
			setup: func(t *testing.T, db *sql.DB) {
				t.Helper()
				applySchema(t, db)
				addTestKeys(t, db)
			},
		},
		{
			name: "index invalid",
			setup: func(t *testing.T, db *sql.DB) {
				t.Helper()
				applySchema(t, db)
				addTestKeys(t, db)
				createInvalidIndex(t, db)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			databaseURL := newTestDatabase(t)
			db := openTestDatabase(t, databaseURL)
			tt.setup(t, db)

			var starts [4]<-chan error
			for i := range starts {
				starts[i] = startPod(t, databaseURL)
			}

			for _, start := range starts {
				require.NoError(t, <-start)
			}
			require.Equal(t, indexValid, labelsIndexState(t, db))
			requireNoAdvisoryLock(t, db)
		})
	}
}

// Released pods create the index without the lock, so they can still fail with a deadlock.
func TestPostgresConcurrentMigrations_ParallelStartsWithReleasedPods(t *testing.T) {
	for _, state := range []indexState{indexMissing, indexInvalid} {
		t.Run("index "+string(state), func(t *testing.T) {
			db, databaseURL := newMigratedDatabase(t)
			addTestKeys(t, db)
			if state == indexInvalid {
				createInvalidIndex(t, db)
			}

			released := []<-chan error{startReleasedPod(t, databaseURL), startReleasedPod(t, databaseURL)}
			starts := []<-chan error{startPod(t, databaseURL), startPod(t, databaseURL)}

			for _, start := range starts {
				require.NoError(t, <-start)
			}
			require.Equal(t, indexValid, labelsIndexState(t, db))
			for _, start := range released {
				if err := <-start; err != nil {
					require.ErrorContains(t, err, "40P01")
				}
			}
			require.Equal(t, indexValid, labelsIndexState(t, db))
			requireNoAdvisoryLock(t, db)
		})
	}
}

// An open transaction on api_keys keeps the first build running until the second pod is started.
func TestPostgresConcurrentMigrations_StartDuringBuild(t *testing.T) {
	// PostgreSQL looks for a deadlock once, after a session waited for deadlock_timeout (1s by default).
	const pastDeadlockTimeout = 1500 * time.Millisecond

	t.Run("pod waits for the build of another pod", func(t *testing.T) {
		db, databaseURL := newMigratedDatabase(t)

		unblock := blockIndexBuild(t, db)
		first := startPod(t, databaseURL)
		waitForIndexBuild(t, db)
		second := startPod(t, databaseURL)
		time.Sleep(pastDeadlockTimeout)
		require.Empty(t, second, "the pod has to wait for the index")
		unblock()

		require.NoError(t, <-first)
		require.NoError(t, <-second)
		require.Equal(t, indexValid, labelsIndexState(t, db))
	})

	t.Run("pod keeps the index that a released pod builds", func(t *testing.T) {
		db, databaseURL := newMigratedDatabase(t)

		unblock := blockIndexBuild(t, db)
		released := startReleasedPod(t, databaseURL)
		waitForIndexBuild(t, db)
		oid := indexOID(t, db, "public")
		start := startPod(t, databaseURL)
		time.Sleep(pastDeadlockTimeout)
		require.Empty(t, start, "the pod has to wait for the index")
		unblock()

		require.NoError(t, <-released)
		require.NoError(t, <-start)
		require.Equal(t, indexValid, labelsIndexState(t, db))
		require.Equal(t, oid, indexOID(t, db, "public"))
	})

	t.Run("pod creates the index again after a deadlock with a released pod", func(t *testing.T) {
		db, databaseURL := newMigratedDatabase(t)

		unblock := blockIndexBuild(t, db)
		start := startPod(t, databaseURL)
		waitForIndexBuild(t, db)
		oid := indexOID(t, db, "public")
		released := startReleasedPod(t, databaseURL)
		time.Sleep(pastDeadlockTimeout)
		unblock()

		require.NoError(t, <-released)
		require.NoError(t, <-start)
		require.Equal(t, indexValid, labelsIndexState(t, db))
		require.NotEqual(t, oid, indexOID(t, db, "public"), "the first build has to fail with a deadlock")
	})
}

func TestPostgresConcurrentMigrations_WaitForAnotherPod(t *testing.T) {
	db, _ := newMigratedDatabase(t)
	holder, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer holder.Close()
	_, err = holder.ExecContext(t.Context(), "SELECT pg_advisory_lock($1)", concurrentMigrationsLockKey)
	require.NoError(t, err)
	log, logs := observedLogger(zapcore.InfoLevel)

	// Long enough for several checks of the lock.
	ctx, cancel := context.WithTimeout(t.Context(), 5*concurrentMigrationsPollInterval)
	defer cancel()
	require.ErrorIs(t, runConcurrentMigrations(ctx, db, log), context.DeadlineExceeded)
	require.Equal(t, 1, logs.Len(), "waiting must not flood the log")

	// The lock isn't needed when there is nothing to do.
	_, err = db.ExecContext(t.Context(), concurrentMigrations[0].sql)
	require.NoError(t, err)
	require.NoError(t, runConcurrentMigrations(t.Context(), db, log))
}

func TestPostgresConcurrentMigrations_ReleaseLock(t *testing.T) {
	tests := []struct {
		name         string
		setup        func(t *testing.T, db *sql.DB)
		timeout      time.Duration
		wantErr      string
		wantWarnings int
	}{
		{name: "index created", setup: func(*testing.T, *sql.DB) {}, timeout: time.Minute},
		{
			name: "context done during the build",
			setup: func(t *testing.T, db *sql.DB) {
				t.Helper()
				_ = blockIndexBuild(t, db) // The end of the test ends the transaction.
			},
			timeout: time.Second, wantErr: "context deadline exceeded",
		},
		{
			name: "all attempts fail",
			setup: func(t *testing.T, db *sql.DB) {
				t.Helper()
				// The limit is for an invalid index, so it must not end the attempts to create a missing one.
				setInvalidIndexMaxWait(t, time.Second)
				refuseCommand(t, db, "CREATE INDEX")
			},
			timeout: time.Minute, wantErr: "command refused", wantWarnings: concurrentMigrationsMaxAttempts,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, _ := newMigratedDatabase(t)
			tt.setup(t, db)
			ctx, cancel := context.WithTimeout(t.Context(), tt.timeout)
			defer cancel()
			log, warnings := observedLogger(zapcore.WarnLevel)

			err := runConcurrentMigrations(ctx, db, log)

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			assert.Equal(t, tt.wantWarnings, warnings.Len())
			requireNoAdvisoryLock(t, db)
		})
	}
}

// A start with a valid index has nothing to create, but a standby must not pass as the writable database.
func TestPostgresConcurrentMigrations_ReadOnlyDatabase(t *testing.T) {
	databaseURL := newTestDatabase(t)
	require.NoError(t, <-startPod(t, databaseURL))
	pool := openTestDatabaseWith(t, databaseURL, "default_transaction_read_only", "on")

	require.ErrorContains(t, runConcurrentMigrations(t.Context(), pool, logger.Development()), "is read-only")
}

// Administrators set these timeouts for a database or a role. A build can take longer.
func TestPostgresConcurrentMigrations_TimeoutsOfDatabase(t *testing.T) {
	settings := []string{"statement_timeout", "lock_timeout"}
	var version int
	row := openTestDatabase(t, newTestDatabase(t)).QueryRowContext(t.Context(), "SELECT current_setting('server_version_num')::int")
	require.NoError(t, row.Scan(&version))
	if version >= 170000 {
		settings = append(settings, "transaction_timeout")
	}
	for _, setting := range settings {
		t.Run(setting, func(t *testing.T) {
			db, databaseURL := newMigratedDatabase(t)
			unblock := blockIndexBuild(t, db)
			pool := openTestDatabaseWith(t, databaseURL, setting, "100ms")
			log, warnings := observedLogger(zapcore.WarnLevel)

			done := make(chan error, 1)
			go func() { done <- runConcurrentMigrations(t.Context(), pool, log) }()
			waitForIndexBuild(t, db)
			time.Sleep(500 * time.Millisecond)
			unblock()

			require.NoError(t, <-done)
			require.Empty(t, warnings.All(), "the first attempt has to succeed")
			require.Equal(t, indexValid, labelsIndexState(t, db))
		})
	}
}

func TestPostgresConcurrentMigrations_SessionEndedDuringBuild(t *testing.T) {
	db, databaseURL := newMigratedDatabase(t)
	defer blockIndexBuild(t, db)()
	start := startPod(t, databaseURL)
	waitForIndexBuild(t, db)

	_, err := db.ExecContext(t.Context(), "SELECT pg_terminate_backend(pid) FROM pg_stat_progress_create_index WHERE datname = current_database()")
	require.NoError(t, err)

	require.ErrorContains(t, <-start, "57P01")
	requireNoAdvisoryLock(t, db)
}

// Sessions that don't let an invalid index be replaced must not stop the start of maas-api.
func TestPostgresConcurrentMigrations_StartWithInvalidIndex(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	begin := func(t *testing.T, db *sql.DB, options *sql.TxOptions, table string) (*sql.Tx, string) {
		t.Helper()
		tx, err := db.BeginTx(t.Context(), options)
		require.NoError(t, err)
		var pid string
		require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT pg_backend_pid()::text FROM (SELECT count(*) FROM "+table+") k").Scan(&pid))
		return tx, pid
	}
	snapshot := &sql.TxOptions{Isolation: sql.LevelRepeatableRead}

	t.Run("open transactions", func(t *testing.T) {
		setInvalidIndexMaxWait(t, time.Second)
		db, databaseURL := newMigratedDatabase(t)
		createInvalidIndex(t, db)
		// A session with an old snapshot blocks the index also when it doesn't use the table.
		open, openPID := begin(t, db, nil, "api_keys")
		report, reportPID := begin(t, db, snapshot, "schema_migrations")

		// when several pods start
		log, warnings := observedLogger(zapcore.WarnLevel)
		var starts [3]chan error
		for i := range starts {
			starts[i] = make(chan error, 1)
			pool := openTestDatabase(t, databaseURL)
			go func() { starts[i] <- runConcurrentMigrations(ctx, pool, log) }()
		}
		for _, start := range starts {
			require.NoError(t, <-start)
		}

		// then they name the sessions, and leave neither a build nor a lock behind
		started := warnings.FilterMessage("Starting without a valid index, the next start tries again").All()
		require.Len(t, started, len(starts))
		for _, warning := range started {
			require.Contains(t, warning.ContextMap()["openTransactionPIDs"], openPID)
			require.Contains(t, warning.ContextMap()["openTransactionPIDs"], reportPID)
		}
		requireNoAdvisoryLock(t, db)
		require.Equal(t, indexInvalid, labelsIndexState(t, db))

		require.NoError(t, open.Commit())
		require.NoError(t, report.Commit())
		require.NoError(t, runConcurrentMigrations(ctx, db, logger.Development()))
		require.Equal(t, indexValid, labelsIndexState(t, db))
	})

	t.Run("one limit for all waits", func(t *testing.T) {
		setInvalidIndexMaxWait(t, 4*time.Second)
		db, _ := newMigratedDatabase(t)
		createInvalidIndex(t, db)

		// given a session that blocks DROP INDEX for 3 seconds, and another one that then blocks CREATE INDEX
		open, _ := begin(t, db, nil, "api_keys")
		begin(t, db, snapshot, "schema_migrations")
		time.AfterFunc(3*time.Second, func() { assert.NoError(t, open.Commit()) })

		started := time.Now()
		require.NoError(t, runConcurrentMigrations(ctx, db, logger.Development()))
		require.Less(t, time.Since(started), 6*time.Second)
		require.Equal(t, indexInvalid, labelsIndexState(t, db))
	})

	t.Run("missing index", func(t *testing.T) {
		setInvalidIndexMaxWait(t, time.Second)
		db, databaseURL := newMigratedDatabase(t)
		unblock := blockIndexBuild(t, db)
		start := startPod(t, databaseURL)
		waitForIndexBuild(t, db)

		time.Sleep(2 * time.Second)
		require.Empty(t, start, "the wait for a missing index has no limit")
		unblock()

		require.NoError(t, <-start)
		require.Equal(t, indexValid, labelsIndexState(t, db))
	})

	t.Run("replacement fails", func(t *testing.T) {
		db, _ := newMigratedDatabase(t)
		createInvalidIndex(t, db)
		refuseCommand(t, db, "DROP INDEX")
		setInvalidIndexMaxWait(t, time.Minute)
		log, warnings := observedLogger(zapcore.WarnLevel)

		require.NoError(t, runConcurrentMigrations(ctx, db, log))

		require.Equal(t, concurrentMigrationsMaxAttempts, warnings.FilterMessage("Concurrent migration failed").Len())
		require.Equal(t, indexInvalid, labelsIndexState(t, db))
		requireNoAdvisoryLock(t, db)
	})

	t.Run("build of another session", func(t *testing.T) {
		setInvalidIndexMaxWait(t, time.Second)
		db, databaseURL := newMigratedDatabase(t)
		unblock := blockIndexBuild(t, db)
		released := startReleasedPod(t, databaseURL)
		waitForIndexBuild(t, db)
		oid := indexOID(t, db, "public")

		log, logs := observedLogger(zapcore.InfoLevel)
		require.NoError(t, runConcurrentMigrations(ctx, db, log))
		require.Equal(t, 1, logs.FilterMessage("Starting while another session creates the index").Len())
		require.Zero(t, logs.FilterLevelExact(zapcore.WarnLevel).Len(), "a build of another session is not a problem")
		require.Equal(t, indexBuilding, labelsIndexState(t, db))

		unblock()
		require.NoError(t, <-released)
		require.Equal(t, indexValid, labelsIndexState(t, db))
		require.Equal(t, oid, indexOID(t, db, "public"))
	})
}

// Another pod can replace an invalid index and release the lock right before this one gets it.
func TestPostgresConcurrentMigrations_IndexReplacedBeforeLock(t *testing.T) {
	db, databaseURL := newMigratedDatabase(t)
	createInvalidIndex(t, db)
	config, err := pgx.ParseConfig(databaseURL)
	require.NoError(t, err)
	config.Tracer = beforeQuery{sql: "pg_try_advisory_lock", run: func() {
		assert.NoError(t, runConcurrentMigrations(t.Context(), db, logger.Development()))
	}}
	pool := stdlib.OpenDB(*config)
	defer pool.Close()
	log, logs := observedLogger(zapcore.InfoLevel)

	require.NoError(t, runConcurrentMigrations(t.Context(), pool, log))

	require.Empty(t, logs.All(), "the pod has to keep the index of the other one")
	require.Equal(t, indexValid, labelsIndexState(t, db))
}

// beforeQuery runs a function before each query that contains sql.
type beforeQuery struct {
	sql string
	run func()
}

func (b beforeQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, b.sql) {
		b.run()
	}
	return ctx
}

func (beforeQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// Two installations can share a database, each with its own schema.
func TestPostgresConcurrentMigrations_IndexInAnotherSchema(t *testing.T) {
	db, databaseURL := newMigratedDatabase(t)
	_, err := db.ExecContext(t.Context(), concurrentMigrations[0].sql)
	require.NoError(t, err)
	publicOID := indexOID(t, db, "public")
	_, err = db.ExecContext(t.Context(), "CREATE SCHEMA other")
	require.NoError(t, err)
	pool := openTestDatabaseWith(t, databaseURL, "search_path", "other,public")
	applySchema(t, pool)

	// given an invalid index in the first schema of the search_path
	createInvalidIndex(t, pool)
	invalidOID := indexOID(t, db, "other")
	require.NoError(t, runConcurrentMigrations(t.Context(), pool, logger.Development()))
	require.Equal(t, indexValid, labelsIndexState(t, pool))
	require.NotEqual(t, invalidOID, indexOID(t, db, "other"))

	// given no index there
	_, err = db.ExecContext(t.Context(), "DROP INDEX other."+labelsIndex)
	require.NoError(t, err)
	require.NoError(t, runConcurrentMigrations(t.Context(), pool, logger.Development()))
	require.NotZero(t, indexOID(t, db, "other"))

	require.Equal(t, publicOID, indexOID(t, db, "public"))
}

func TestPostgresConcurrentMigrations_IndexNeverValid(t *testing.T) {
	// given a table that uses the index name, so CREATE INDEX IF NOT EXISTS does nothing
	db, _ := newMigratedDatabase(t)
	_, err := db.ExecContext(t.Context(), "CREATE TABLE "+labelsIndex+" (id int)")
	require.NoError(t, err)

	// when
	err = runConcurrentMigrations(t.Context(), db, logger.Development())

	// then
	require.ErrorContains(t, err, "index is missing after")
	requireNoAdvisoryLock(t, db)
}

func setInvalidIndexMaxWait(t *testing.T, maxWait time.Duration) {
	t.Helper()

	before := invalidIndexMaxWait
	invalidIndexMaxWait = maxWait
	t.Cleanup(func() { invalidIndexMaxWait = before })
}

// startPod opens and closes the store in the background, for tests with several starts at once.
func startPod(t *testing.T, databaseURL string) <-chan error {
	t.Helper()

	done := make(chan error, 1)
	go func() {
		store, err := NewPostgresStoreFromURL(t.Context(), logger.Development(), databaseURL, migrationTestTenant)
		if err == nil {
			err = store.Close()
		}
		done <- err
	}()
	return done
}

// startReleasedPod runs the index creation of 3.6.0, which takes no lock and doesn't check the index.
func startReleasedPod(t *testing.T, databaseURL string) <-chan error {
	t.Helper()

	db := openTestDatabase(t, databaseURL)
	done := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(t.Context(),
			"CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_api_keys_labels_gin ON api_keys USING GIN (labels jsonb_path_ops)")
		done <- err
	}()
	return done
}

// newMigratedDatabase creates a database with all tables, but without the indexes of concurrentMigrations.
func newMigratedDatabase(t *testing.T) (*sql.DB, string) {
	t.Helper()

	databaseURL := newTestDatabase(t)
	db := openTestDatabase(t, databaseURL)
	applySchema(t, db)
	return db, databaseURL
}

func applySchema(t *testing.T, db *sql.DB) {
	t.Helper()

	_, err := runMigrations(db, logger.Development())
	require.NoError(t, err)
}

func openTestDatabaseWith(t *testing.T, databaseURL, parameter, value string) *sql.DB {
	t.Helper()

	parsed, err := url.Parse(databaseURL)
	require.NoError(t, err)
	query := parsed.Query()
	query.Set(parameter, value)
	parsed.RawQuery = query.Encode()
	return openTestDatabase(t, parsed.String())
}

func observedLogger(level zapcore.Level) (*logger.Logger, *observer.ObservedLogs) {
	core, logs := observer.New(level)
	return &logger.Logger{SugaredLogger: zap.New(core).Sugar()}, logs
}

func addTestKeys(t *testing.T, db *sql.DB) {
	t.Helper()

	_, err := db.ExecContext(t.Context(), `
		INSERT INTO api_keys (id, username, name, key_hash, user_groups, subscription, tenant, labels)
		SELECT 'id-' || i, 'user-' || i % 1000, 'key', 'hash-' || i, '{group}', 'subscription', 'test-tenant',
			jsonb_build_object('team', i % 100)
		FROM generate_series(1, $1) i`, testKeys)
	require.NoError(t, err)
}

// blockIndexBuild makes CREATE INDEX CONCURRENTLY wait until the returned function is called.
func blockIndexBuild(t *testing.T, db *sql.DB) func() {
	t.Helper()

	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), "LOCK TABLE api_keys IN ROW EXCLUSIVE MODE")
	require.NoError(t, err)
	return func() { require.NoError(t, tx.Commit()) }
}

func waitForIndexBuild(t *testing.T, db *sql.DB) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var waiting bool
		row := db.QueryRowContext(t.Context(), `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_progress_create_index
				WHERE datname = current_database() AND phase = 'waiting for writers before build'
			)`)
		require.NoError(c, row.Scan(&waiting))
		require.True(c, waiting)
	}, 10*time.Second, 20*time.Millisecond)
}

// createInvalidIndex stops the build of the index, as a deadlock does.
func createInvalidIndex(t *testing.T, db *sql.DB) {
	t.Helper()

	defer blockIndexBuild(t, db)()
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), "SET statement_timeout = '200ms'")
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), concurrentMigrations[0].sql)
	require.ErrorContains(t, err, "57014")
	_, err = conn.ExecContext(t.Context(), "RESET statement_timeout")
	require.NoError(t, err)
	require.Equal(t, indexInvalid, labelsIndexState(t, db))
}

// refuseCommand makes a statement such as DROP INDEX fail.
func refuseCommand(t *testing.T, db *sql.DB, command string) {
	t.Helper()

	_, err := db.ExecContext(t.Context(), `
		CREATE FUNCTION refuse() RETURNS event_trigger LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''command refused''; END';
		CREATE EVENT TRIGGER refuse ON ddl_command_start WHEN TAG IN ('`+command+`') EXECUTE FUNCTION refuse()`)
	require.NoError(t, err)
}

func labelsIndexState(t *testing.T, db *sql.DB) indexState {
	t.Helper()

	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	state, err := findIndex(t.Context(), conn, labelsIndex)
	require.NoError(t, err)
	return state
}

func indexOID(t *testing.T, db *sql.DB, schemaName string) uint32 {
	t.Helper()

	var oid uint32
	require.NoError(t, db.QueryRowContext(t.Context(), "SELECT $1::regclass::oid", schemaName+"."+labelsIndex).Scan(&oid))
	return oid
}

// PostgreSQL ends a session shortly after the client closed the connection.
func requireNoAdvisoryLock(t *testing.T, db *sql.DB) {
	t.Helper()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var count int
		row := db.QueryRowContext(t.Context(), `
			SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`)
		require.NoError(c, row.Scan(&count))
		require.Zero(c, count)
	}, 5*time.Second, 20*time.Millisecond)
}
