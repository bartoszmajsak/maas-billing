//go:build integration

package api_keys_test

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/api_keys"
)

// TestPostgresStore_LabelsRoundTrip tests storing and retrieving labels.
func TestPostgresStore_LabelsRoundTrip(t *testing.T) {
	ctx := context.Background()
	store := setupTestPostgresStore(t)
	defer store.Close()

	labels := map[string]string{
		"cmdb_id":     "AST123456",
		"cost_center": "CC-DATA-001",
		"environment": "production",
	}

	keyID := uuid.New().String()
	err := store.AddKey(ctx, "alice", keyID, "hash123",
		"test-key", "test description", []string{"group1"},
		"subscription1", "test-tenant", nil, false, labels, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Retrieve and verify labels
	key, err := store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.Equal(t, labels, key.Labels)
}

// TestPostgresStore_SearchByLabels tests JSONB containment queries.
func TestPostgresStore_SearchByLabels(t *testing.T) {
	ctx := context.Background()
	store := setupTestPostgresStore(t)
	defer store.Close()

	// Insert keys with different labels
	labels1 := map[string]string{"cmdb_id": "AST123", "env": "prod"}
	labels2 := map[string]string{"cmdb_id": "AST456", "env": "dev"}
	labels3 := map[string]string{"cost_center": "CC-001"}

	require.NoError(t, store.AddKey(ctx, "alice", uuid.New().String(), "hash1",
		"key1", "", []string{}, "sub1", "test-tenant", nil, false, labels1, api_keys.KeyOrigin{}))
	require.NoError(t, store.AddKey(ctx, "alice", uuid.New().String(), "hash2",
		"key2", "", []string{}, "sub1", "test-tenant", nil, false, labels2, api_keys.KeyOrigin{}))
	require.NoError(t, store.AddKey(ctx, "alice", uuid.New().String(), "hash3",
		"key3", "", []string{}, "sub1", "test-tenant", nil, false, labels3, api_keys.KeyOrigin{}))

	// Search by exact match
	result, err := store.Search(ctx, "alice", "test-tenant",
		&api_keys.SearchFilters{LabelsContain: map[string]string{"cmdb_id": "AST123"}},
		&api_keys.SortParams{By: "created_at", Order: "desc"},
		&api_keys.PaginationParams{Limit: 10, Offset: 0})

	require.NoError(t, err)
	assert.Len(t, result.Keys, 1)
	assert.Equal(t, "AST123", result.Keys[0].Labels["cmdb_id"])

	// Search by partial match (JSONB @> supports subset matching)
	result, err = store.Search(ctx, "alice", "test-tenant",
		&api_keys.SearchFilters{LabelsContain: map[string]string{"env": "prod"}},
		&api_keys.SortParams{By: "created_at", Order: "desc"},
		&api_keys.PaginationParams{Limit: 10, Offset: 0})

	require.NoError(t, err)
	assert.Len(t, result.Keys, 1)
	assert.Equal(t, "prod", result.Keys[0].Labels["env"])
}

// TestPostgresStore_KeyOrigin tests storing the origin of a key and filtering by it.
func TestPostgresStore_KeyOrigin(t *testing.T) {
	ctx := t.Context()
	store := setupTestPostgresStore(t)
	defer store.Close()

	user := "origin-" + uuid.New().String()
	origins := map[string]api_keys.KeyOrigin{
		"sub":  {DisplayName: "Alice Łąka", Issuer: "https://keycloak.example.com/realms/test"},
		"name": {DisplayName: "Alice Łąka"},
	}
	for format, origin := range origins {
		require.NoError(t, store.AddKey(ctx, user, uuid.New().String(), uuid.New().String(),
			format, "", []string{"group1"}, "subscription1", "test-tenant", nil, false, nil, origin))
	}

	for format, origin := range origins {
		result, err := store.Search(ctx, user, "test-tenant",
			&api_keys.SearchFilters{IdentityFormat: &format},
			&api_keys.SortParams{By: "created_at", Order: "desc"},
			&api_keys.PaginationParams{Limit: 10, Offset: 0})
		require.NoError(t, err)
		require.Len(t, result.Keys, 1)
		found := result.Keys[0]
		assert.Equal(t, format, found.Name)
		assert.Equal(t, origin, api_keys.KeyOrigin{DisplayName: found.DisplayName, Issuer: found.Issuer})

		key, err := store.Get(ctx, found.ID)
		require.NoError(t, err)
		assert.Equal(t, origin, api_keys.KeyOrigin{DisplayName: key.DisplayName, Issuer: key.Issuer})
	}
}

// TestPostgresStore_Owner checks the query form of Owner.Owns in a search and in a bulk
// revoke, with owners that share a user name.
func TestPostgresStore_Owner(t *testing.T) {
	ctx := t.Context()
	store := setupTestPostgresStore(t)
	defer store.Close()

	// given two keys each of a login name, of two subjects with the same text, and of another user
	const issuer, otherIssuer = "https://issuer.example.com/realms/a", "https://issuer.example.com/realms/b"
	name := "owner-" + uuid.New().String()
	owners := []api_keys.Owner{
		{Username: name},
		{Username: name, Issuer: issuer},
		{Username: name, Issuer: otherIssuer},
		{Username: name + "-other", Issuer: issuer},
	}
	keyOwners := map[string]api_keys.Owner{}
	for _, owner := range owners {
		for range 2 {
			id := uuid.New().String()
			require.NoError(t, store.AddKey(ctx, owner.Username, id, uuid.New().String(), "key", "", []string{"group1"},
				"subscription1", "test-tenant", nil, false, nil, api_keys.KeyOrigin{Issuer: owner.Issuer}))
			keyOwners[id] = owner
		}
	}
	search := func(owner api_keys.Owner, limit int) *api_keys.PaginatedResult {
		result, err := store.Search(ctx, owner.Username, "test-tenant", &api_keys.SearchFilters{Owner: &owner},
			&api_keys.SortParams{By: "created_at", Order: "desc"}, &api_keys.PaginationParams{Limit: limit})
		require.NoError(t, err)
		return result
	}

	for _, owner := range owners {
		// when
		found := search(owner, 2)
		firstPage := search(owner, 1)
		count, err := store.BulkRevokeOwned(ctx, owner, "test-tenant", true)

		// then the query covers the keys of the owner, and the pages count no other
		require.NoError(t, err)
		require.Len(t, found.Keys, 2)
		for _, key := range found.Keys {
			assert.Equal(t, owner, keyOwners[key.ID])
			assert.True(t, owner.Owns(&key))
		}
		assert.False(t, found.HasMore)
		assert.Len(t, firstPage.Keys, 1)
		assert.True(t, firstPage.HasMore)
		assert.Equal(t, 2, count)
	}

	// when one of the owners revokes their keys
	subject := owners[1]
	count, err := store.BulkRevokeOwned(ctx, subject, "test-tenant", false)

	// then
	require.NoError(t, err)
	assert.Equal(t, 2, count)
	for id, owner := range keyOwners {
		key, err := store.Get(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, owner == subject, key.Status == api_keys.StatusRevoked, "key of %+v", owner)
	}

	// and the user name alone still covers the keys of every owner with that name
	count, err = store.BulkRevoke(ctx, name, "", "test-tenant", true)
	require.NoError(t, err)
	assert.Equal(t, 4, count)
}

// TestPostgresStore_BackwardCompatibility_NullLabels tests NULL handling.
func TestPostgresStore_BackwardCompatibility_NullLabels(t *testing.T) {
	ctx := context.Background()
	store := setupTestPostgresStore(t)
	defer store.Close()

	// Create key without labels (nil/NULL)
	keyID := uuid.New().String()
	keyHash := uuid.New().String() // Unique hash to allow multiple runs without dropping table.
	err := store.AddKey(ctx, "alice", keyID, keyHash,
		"legacy-key", "no labels", []string{"group1"},
		"subscription1", "test-tenant", nil, false, nil, api_keys.KeyOrigin{})
	require.NoError(t, err)

	// Retrieve and verify labels is nil (not empty map)
	key, err := store.Get(ctx, keyID)
	require.NoError(t, err)
	assert.Nil(t, key.Labels) // Important: should be nil, not empty map
}

func TestAddKeyAndGetByHashStorePlainGroups(t *testing.T) {
	ctx := context.Background()
	tenant := "plain-groups-" + uuid.NewString()
	store := openStore(t, api_keys.NewTestDatabase(t), tenant)
	defer store.Close()

	userGroups := []string{"team-a", uuid.NewString() + "/admins"}
	keyID := uuid.NewString()
	keyHash := uuid.NewString()
	require.NoError(t, store.AddKey(ctx, "plain-user", keyID, keyHash,
		"plain groups key", "", userGroups, "plain-subscription", tenant, nil, false, nil, api_keys.KeyOrigin{}))

	key, err := store.GetByHash(ctx, keyHash)
	require.NoError(t, err)
	assert.Equal(t, userGroups, key.Groups)
}

// TestPostgresStore_LifecycleInvalidation verifies that lifecycle cleanup
// soft-deletes keys, prevents validation, and preserves subscription scope.
func TestPostgresStore_LifecycleInvalidation(t *testing.T) {
	ctx := context.Background()
	tenant := "test-tenant-" + uuid.NewString()
	dbURL := api_keys.NewTestDatabase(t)
	store := openStore(t, dbURL, tenant)
	defer store.Close()

	keyIDs := []string{uuid.New().String(), uuid.New().String(), uuid.New().String()}
	keyHashes := []string{uuid.New().String(), uuid.New().String(), uuid.New().String()}
	subscriptions := []string{"sub-delete", "sub-delete", "sub-keep"}
	for i, id := range keyIDs {
		require.NoError(t, store.AddKey(ctx, "lifecycle-user", id, keyHashes[i],
			"lifecycle-key", "", nil, subscriptions[i],
			tenant, nil, false, nil, api_keys.KeyOrigin{}))
	}

	count, err := store.InvalidateSubscription(ctx, tenant, "sub-delete")
	require.NoError(t, err)
	assert.Equal(t, 2, count)

	retainedID := uuid.NewString()
	retainedHash := uuid.NewString()
	require.NoError(t, store.AddKey(ctx, "lifecycle-user", retainedID, retainedHash,
		"retained-key", "", nil, "sub-keep", tenant, nil, false, nil, api_keys.KeyOrigin{}))
	require.NoError(t, store.Revoke(ctx, retainedID))

	deletedSubscription := "sub-delete"
	singleSubscriptionResult, err := store.Search(
		ctx,
		"lifecycle-user",
		tenant,
		&api_keys.SearchFilters{
			Subscription: &deletedSubscription,
			Status:       []string{string(api_keys.StatusRevoked)},
		},
		&api_keys.SortParams{By: "created_at", Order: "desc"},
		&api_keys.PaginationParams{Limit: 10, Offset: 0},
	)
	require.NoError(t, err)
	assert.Empty(t, singleSubscriptionResult.Keys)

	subscriptionNamesResult, err := store.Search(
		ctx,
		"lifecycle-user",
		tenant,
		&api_keys.SearchFilters{
			SubscriptionNames: []string{"sub-delete", "sub-keep"},
			Status:            []string{string(api_keys.StatusRevoked)},
		},
		&api_keys.SortParams{By: "created_at", Order: "desc"},
		&api_keys.PaginationParams{Limit: 10, Offset: 0},
	)
	require.NoError(t, err)
	require.Len(t, subscriptionNamesResult.Keys, 1)
	assert.Equal(t, retainedID, subscriptionNamesResult.Keys[0].ID)

	for i, id := range keyIDs[:2] {
		key, err := store.Get(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, api_keys.StatusRevoked, key.Status)
		_, err = store.GetByHash(ctx, keyHashes[i])
		assert.ErrorIs(t, err, api_keys.ErrKeyNotFound)
	}
	kept, err := store.Get(ctx, keyIDs[2])
	require.NoError(t, err)
	assert.Equal(t, api_keys.StatusActive, kept.Status)

	count, err = store.InvalidateTenant(ctx, tenant)
	require.NoError(t, err)
	assert.Equal(t, 2, count, "tenant cleanup should only newly invalidate remaining live rows")

	// Move one soft-deleted row beyond retention and verify physical cleanup is
	// still restricted to this store's tenant.
	_, err = openDB(t, dbURL).ExecContext(ctx, "UPDATE api_keys SET deleted_at = NOW() - INTERVAL '91 days' WHERE id = $1", keyIDs[0])
	require.NoError(t, err)
	deleted, err := store.DeleteSoftDeleted(ctx, 90*24*time.Hour)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, deleted, int64(1))
}

// TestPostgresStore_ConcurrentIndexesCreated verifies that all indexes registered
// in concurrentMigrations are created during store initialization.
func TestPostgresStore_ConcurrentIndexesCreated(t *testing.T) {
	// Ensure migrations have run by initializing the store.
	dbURL := api_keys.NewTestDatabase(t)
	openStore(t, dbURL, "test-tenant")

	// Use a separate connection to query pg_indexes directly,
	// avoiding the need to expose *sql.DB on PostgresStore.
	db := openDB(t, dbURL)

	// The db_driver.go file contains a list of concurrent migrations that are applied to the database.
	// This test verifies that all of these indexes are created in the database.
	for _, name := range api_keys.ConcurrentMigrationNames() {
		t.Run(name, func(t *testing.T) {
			var indexName string
			err := db.QueryRow(
				"SELECT indexname FROM pg_indexes WHERE tablename = 'api_keys' AND indexname = $1",
				name,
			).Scan(&indexName)

			require.NoError(t, err, "expected index %q to exist", name)
			assert.Equal(t, name, indexName)
		})
	}
}

// setupTestPostgresStore creates a store on an empty database of its own.
func setupTestPostgresStore(t *testing.T) *api_keys.PostgresStore {
	t.Helper()
	return openStore(t, api_keys.NewTestDatabase(t), "test-tenant")
}

// newSeededDatabase creates a database in which two tenants have the same keys, one for each state that the
// queries tell apart. The keys of both tenants have the same names and hashes, the ID is "<tenant>/<name>".
func newSeededDatabase(t *testing.T) string {
	t.Helper()
	dbURL := api_keys.NewTestDatabase(t)
	openStore(t, dbURL, "tenant-a")
	_, err := openDB(t, dbURL).ExecContext(t.Context(), `
		INSERT INTO api_keys (name, user_groups, key_hash, tenant, username, issuer, subscription, status, ephemeral, expires_at, deleted_at, id)
		SELECT name, '{group1}', name, tenant, username, issuer, subscription, status, ephemeral, NOW() + expires_in, NOW() - deleted_ago, tenant || '/' || name
		FROM unnest(ARRAY['tenant-a', 'tenant-b']) AS tenant, (VALUES
			('active',               'alice', '',                           'sub-1', 'active',  FALSE, NULL::interval, NULL::interval),
			('of-subject',           'alice', 'https://issuer.example.com', 'sub-1', 'active',  FALSE, NULL,           NULL),
			('of-bob',               'bob',   '',                           'sub-1', 'active',  FALSE, NULL,           NULL),
			('in-sub-2',             'alice', '',                           'sub-2', 'active',  FALSE, NULL,           NULL),
			('expiring',             'alice', '',                           'sub-1', 'active',  FALSE, '1 hour',       NULL),
			('expired-not-noticed',  'alice', '',                           'sub-1', 'active',  FALSE, '-1 hour',      NULL),
			('expired',              'alice', '',                           'sub-1', 'expired', FALSE, '-1 hour',      NULL),
			('revoked',              'alice', '',                           'sub-1', 'revoked', FALSE, NULL,           NULL),
			('deleted-1d',           'alice', '',                           'sub-2', 'revoked', FALSE, NULL,           '1 day'),
			('deleted-91d',          'alice', '',                           'sub-1', 'revoked', FALSE, NULL,           '91 days'),
			('ephemeral',            'alice', '',                           'sub-1', 'active',  TRUE,  '1 hour',       NULL),
			('ephemeral-expired-5m', 'alice', '',                           'sub-1', 'active',  TRUE,  '-5 minutes',   NULL),
			('ephemeral-expired-1h', 'alice', '',                           'sub-1', 'active',  TRUE,  '-1 hour',      NULL),
			('ephemeral-deleted-1d', 'alice', '',                           'sub-1', 'revoked', TRUE,  '-1 hour',      '1 day')
		) AS keys (name, username, issuer, subscription, status, ephemeral, expires_in, deleted_ago)`)
	require.NoError(t, err)
	return dbURL
}

// keyStates returns the stored status of every key by its ID, with "deleted" and "used" when these times are set.
func keyStates(t *testing.T, dbURL string) map[string]string {
	t.Helper()
	rows, err := openDB(t, dbURL).QueryContext(t.Context(), `
		SELECT id, concat_ws(' ', status, CASE WHEN deleted_at IS NOT NULL THEN 'deleted' END, CASE WHEN last_used_at IS NOT NULL THEN 'used' END)
		FROM api_keys`)
	require.NoError(t, err)
	defer rows.Close()
	states := map[string]string{}
	for rows.Next() {
		var id, state string
		require.NoError(t, rows.Scan(&id, &state))
		states[id] = state
	}
	require.NoError(t, rows.Err())
	return states
}

// withChanges returns the states with the changed keys of tenant-a. An empty state removes the key.
func withChanges(t *testing.T, states, changes map[string]string) map[string]string {
	t.Helper()
	states = maps.Clone(states)
	for name, state := range changes {
		id := "tenant-a/" + name
		require.Contains(t, states, id)
		states[id] = state
		if state == "" {
			delete(states, id)
		}
	}
	return states
}

func keyNames(keys []api_keys.ApiKey) []string {
	names := make([]string, 0, len(keys))
	for _, key := range keys {
		names = append(names, key.Name)
	}
	return names
}

func TestPostgresStore_GetByHash(t *testing.T) {
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		t.Run(tenant, func(t *testing.T) {
			dbURL := newSeededDatabase(t)
			store := openStore(t, dbURL, tenant)

			for _, hash := range []string{"active", "of-subject", "of-bob", "in-sub-2", "expiring", "ephemeral"} {
				key, err := store.GetByHash(t.Context(), hash)
				require.NoError(t, err, hash)
				assert.Equal(t, tenant+"/"+hash, key.ID)
				assert.Equal(t, api_keys.StatusActive, key.Status)
			}
			for _, hash := range []string{"expired-not-noticed", "expired", "revoked", "ephemeral-expired-5m", "ephemeral-expired-1h"} {
				_, err := store.GetByHash(t.Context(), hash)
				require.ErrorIs(t, err, api_keys.ErrInvalidKey, hash)
			}
			for _, hash := range []string{"deleted-1d", "deleted-91d", "ephemeral-deleted-1d", "unknown"} {
				_, err := store.GetByHash(t.Context(), hash)
				require.ErrorIs(t, err, api_keys.ErrKeyNotFound, hash)
			}
		})
	}
}

// TestPostgresStore_GetByHashRecordsExpiry checks that the lookup of an expired key stores its new status.
func TestPostgresStore_GetByHashRecordsExpiry(t *testing.T) {
	dbURL := newSeededDatabase(t)
	store := openStore(t, dbURL, "tenant-a")
	before := keyStates(t, dbURL)

	_, err := store.GetByHash(t.Context(), "expired-not-noticed")

	require.ErrorIs(t, err, api_keys.ErrInvalidKey)
	assert.Equal(t, withChanges(t, before, map[string]string{"expired-not-noticed": "expired"}), keyStates(t, dbURL))
}

func TestPostgresStore_GetReturnsEffectiveStatus(t *testing.T) {
	store := openStore(t, newSeededDatabase(t), "tenant-a")

	for name, want := range map[string]api_keys.Status{
		"active":               api_keys.StatusActive,
		"expiring":             api_keys.StatusActive,
		"expired-not-noticed":  api_keys.StatusExpired,
		"expired":              api_keys.StatusExpired,
		"revoked":              api_keys.StatusRevoked,
		"deleted-1d":           api_keys.StatusRevoked,
		"ephemeral-expired-5m": api_keys.StatusExpired,
	} {
		key, err := store.Get(t.Context(), "tenant-a/"+name)
		require.NoError(t, err, name)
		assert.Equal(t, want, key.Status, name)
	}
}

func TestPostgresStore_SearchFilters(t *testing.T) {
	store := openStore(t, newSeededDatabase(t), "tenant-a")
	includeEphemeral, subscription := true, "sub-2"

	for name, tc := range map[string]struct {
		username string
		filters  api_keys.SearchFilters
		want     []string
	}{
		"no filter": {want: []string{"active", "of-subject", "of-bob", "in-sub-2", "expiring", "expired-not-noticed", "expired", "revoked"}},
		"user name": {username: "bob", want: []string{"of-bob"}},
		"active": {
			filters: api_keys.SearchFilters{Status: []string{"active"}},
			want:    []string{"active", "of-subject", "of-bob", "in-sub-2", "expiring"},
		},
		"expired or revoked": {
			filters: api_keys.SearchFilters{Status: []string{"expired", "revoked"}},
			want:    []string{"expired-not-noticed", "expired", "revoked"},
		},
		"with ephemeral keys": {
			filters: api_keys.SearchFilters{IncludeEphemeral: &includeEphemeral, Status: []string{"active", "expired"}, SubscriptionNames: []string{"sub-1"}},
			want: []string{
				"active", "of-subject", "of-bob", "expiring", "expired-not-noticed", "expired",
				"ephemeral", "ephemeral-expired-5m", "ephemeral-expired-1h",
			},
		},
		"subscription":  {filters: api_keys.SearchFilters{Subscription: &subscription}, want: []string{"in-sub-2"}},
		"subscriptions": {username: "bob", filters: api_keys.SearchFilters{SubscriptionNames: []string{"sub-1", "sub-2"}}, want: []string{"of-bob"}},
	} {
		t.Run(name, func(t *testing.T) {
			result, err := store.Search(t.Context(), tc.username, "tenant-a", &tc.filters, &api_keys.SortParams{}, &api_keys.PaginationParams{Limit: 100})

			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, keyNames(result.Keys))
			for _, key := range result.Keys {
				assert.Equal(t, "tenant-a/"+key.Name, key.ID)
				if len(tc.filters.Status) > 0 {
					assert.Contains(t, tc.filters.Status, key.Status.String(), key.Name)
				}
			}
		})
	}
}

// TestPostgresStore_BulkRevoke checks that a dry run counts the keys that the revocation changes, and that no other key changes.
func TestPostgresStore_BulkRevoke(t *testing.T) {
	ctx := t.Context()
	for name, tc := range map[string]struct {
		revoke func(store *api_keys.PostgresStore, dryRun bool) (int, error)
		want   []string
	}{
		"user name": {
			revoke: func(store *api_keys.PostgresStore, dryRun bool) (int, error) {
				return store.BulkRevoke(ctx, "alice", "", "tenant-a", dryRun)
			},
			want: []string{"active", "of-subject", "in-sub-2", "expiring", "ephemeral"},
		},
		"subscription": {
			revoke: func(store *api_keys.PostgresStore, dryRun bool) (int, error) {
				return store.BulkRevoke(ctx, "", "sub-1", "tenant-a", dryRun)
			},
			want: []string{"active", "of-subject", "of-bob", "expiring", "ephemeral"},
		},
		"user name and subscription": {
			revoke: func(store *api_keys.PostgresStore, dryRun bool) (int, error) {
				return store.BulkRevoke(ctx, "alice", "sub-2", "tenant-a", dryRun)
			},
			want: []string{"in-sub-2"},
		},
		"owner with a login name": {
			revoke: func(store *api_keys.PostgresStore, dryRun bool) (int, error) {
				return store.BulkRevokeOwned(ctx, api_keys.Owner{Username: "alice"}, "tenant-a", dryRun)
			},
			want: []string{"active", "in-sub-2", "expiring", "ephemeral"},
		},
		"owner with an issuer": {
			revoke: func(store *api_keys.PostgresStore, dryRun bool) (int, error) {
				return store.BulkRevokeOwned(ctx, api_keys.Owner{Username: "alice", Issuer: "https://issuer.example.com"}, "tenant-a", dryRun)
			},
			want: []string{"of-subject"},
		},
		"user name in several subscriptions": {
			revoke: func(store *api_keys.PostgresStore, dryRun bool) (int, error) {
				return store.BulkRevokeBySubscriptions(ctx, "alice", []string{"sub-1", "sub-3"}, "tenant-a", dryRun)
			},
			want: []string{"active", "of-subject", "expiring", "ephemeral"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dbURL := newSeededDatabase(t)
			store := openStore(t, dbURL, "tenant-a")
			before := keyStates(t, dbURL)
			revoked := map[string]string{}
			for _, key := range tc.want {
				revoked[key] = "revoked"
			}

			count, err := tc.revoke(store, true)
			require.NoError(t, err)
			assert.Equal(t, len(tc.want), count)
			assert.Equal(t, before, keyStates(t, dbURL), "a dry run changes no key")

			count, err = tc.revoke(store, false)
			require.NoError(t, err)
			assert.Equal(t, len(tc.want), count)
			assert.Equal(t, withChanges(t, before, revoked), keyStates(t, dbURL))
		})
	}
}

// TestPostgresStore_KeyLifecycle compares all keys of both tenants after each query that changes or removes keys.
func TestPostgresStore_KeyLifecycle(t *testing.T) {
	ctx := t.Context()
	for name, tc := range map[string]struct {
		run  func(store *api_keys.PostgresStore) (int, error)
		want map[string]string
	}{
		"Revoke": {
			run:  func(store *api_keys.PostgresStore) (int, error) { return 1, store.Revoke(ctx, "tenant-a/active") },
			want: map[string]string{"active": "revoked"},
		},
		"UpdateLastUsed": {
			run: func(store *api_keys.PostgresStore) (int, error) {
				return 1, store.UpdateLastUsed(ctx, "tenant-a/active")
			},
			want: map[string]string{"active": "active used"},
		},
		"InvalidateTenant": {
			run: func(store *api_keys.PostgresStore) (int, error) { return store.InvalidateTenant(ctx, "tenant-a") },
			want: map[string]string{
				"active": "revoked deleted", "of-subject": "revoked deleted", "of-bob": "revoked deleted", "in-sub-2": "revoked deleted",
				"expiring": "revoked deleted", "expired-not-noticed": "revoked deleted", "expired": "expired deleted", "revoked": "revoked deleted",
				"ephemeral": "revoked deleted", "ephemeral-expired-5m": "revoked deleted", "ephemeral-expired-1h": "revoked deleted",
			},
		},
		"InvalidateSubscription": {
			run: func(store *api_keys.PostgresStore) (int, error) {
				return store.InvalidateSubscription(ctx, "tenant-a", "sub-1")
			},
			want: map[string]string{
				"active": "revoked deleted", "of-subject": "revoked deleted", "of-bob": "revoked deleted",
				"expiring": "revoked deleted", "expired-not-noticed": "revoked deleted", "expired": "expired deleted", "revoked": "revoked deleted",
				"ephemeral": "revoked deleted", "ephemeral-expired-5m": "revoked deleted", "ephemeral-expired-1h": "revoked deleted",
			},
		},
		"DeleteExpiredEphemeral": {
			run: func(store *api_keys.PostgresStore) (int, error) {
				count, err := store.DeleteExpiredEphemeral(ctx)
				return int(count), err
			},
			want: map[string]string{"ephemeral-expired-1h": ""},
		},
		"DeleteSoftDeleted": {
			run: func(store *api_keys.PostgresStore) (int, error) {
				count, err := store.DeleteSoftDeleted(ctx, 90*24*time.Hour)
				return int(count), err
			},
			want: map[string]string{"deleted-91d": ""},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dbURL := newSeededDatabase(t)
			store := openStore(t, dbURL, "tenant-a")
			before := keyStates(t, dbURL)

			count, err := tc.run(store)

			require.NoError(t, err)
			assert.Equal(t, len(tc.want), count)
			assert.Equal(t, withChanges(t, before, tc.want), keyStates(t, dbURL))
		})
	}
}

func TestPostgresStore_RevokeRejectsInactiveKeys(t *testing.T) {
	dbURL := newSeededDatabase(t)
	store := openStore(t, dbURL, "tenant-a")
	before := keyStates(t, dbURL)

	for _, name := range []string{"expired", "revoked", "deleted-1d", "unknown"} {
		require.ErrorIs(t, store.Revoke(t.Context(), "tenant-a/"+name), api_keys.ErrKeyNotFound, name)
	}

	assert.Equal(t, before, keyStates(t, dbURL))
}

func TestPostgresStore_RejectsOtherTenant(t *testing.T) {
	ctx := t.Context()
	dbURL := newSeededDatabase(t)
	store := openStore(t, dbURL, "tenant-a")
	before := keyStates(t, dbURL)

	for name, tc := range map[string]struct {
		run  func() (int, error)
		want error
	}{
		"BulkRevoke": {func() (int, error) { return store.BulkRevoke(ctx, "alice", "", "tenant-b", false) }, api_keys.ErrTenantMismatch},
		"BulkRevokeOwned": {func() (int, error) {
			return store.BulkRevokeOwned(ctx, api_keys.Owner{Username: "alice"}, "tenant-b", false)
		}, api_keys.ErrTenantMismatch},
		"BulkRevokeBySubscriptions": {
			func() (int, error) {
				return store.BulkRevokeBySubscriptions(ctx, "alice", []string{"sub-1"}, "tenant-b", false)
			}, api_keys.ErrTenantMismatch,
		},
		"InvalidateTenant":       {func() (int, error) { return store.InvalidateTenant(ctx, "tenant-b") }, api_keys.ErrTenantMismatch},
		"InvalidateSubscription": {func() (int, error) { return store.InvalidateSubscription(ctx, "tenant-b", "sub-1") }, api_keys.ErrTenantMismatch},
		"Revoke":                 {func() (int, error) { return 0, store.Revoke(ctx, "tenant-b/active") }, api_keys.ErrKeyNotFound},
		"UpdateLastUsed":         {func() (int, error) { return 0, store.UpdateLastUsed(ctx, "tenant-b/active") }, nil},
		"Get": {func() (int, error) {
			_, err := store.Get(ctx, "tenant-b/active")
			return 0, err
		}, api_keys.ErrKeyNotFound},
	} {
		count, err := tc.run()
		require.ErrorIs(t, err, tc.want, name)
		assert.Zero(t, count, name)
	}
	err := store.AddKey(ctx, "alice", "new", "new", "new", "", nil, "sub-1", "tenant-b", nil, false, nil, api_keys.KeyOrigin{})
	require.ErrorContains(t, err, "tenant mismatch")

	assert.Equal(t, before, keyStates(t, dbURL))
}

func TestPostgresStore_HashIsUniquePerTenant(t *testing.T) {
	dbURL := api_keys.NewTestDatabase(t)
	addKey := func(tenant, id string) error {
		return openStore(t, dbURL, tenant).AddKey(t.Context(), "alice", id, "same-hash", "key", "", nil, "sub-1", tenant, nil, false, nil, api_keys.KeyOrigin{})
	}

	require.NoError(t, addKey("tenant-a", "first"))
	require.NoError(t, addKey("tenant-b", "second"))
	require.Error(t, addKey("tenant-a", "third"))
}

// TestPostgresStore_StoredFields checks that each query returns the values that AddKey and UpdateLastUsed stored.
func TestPostgresStore_StoredFields(t *testing.T) {
	ctx := t.Context()
	store := setupTestPostgresStore(t)
	expiresAt := time.Now().Add(time.Hour)
	require.NoError(t, store.AddKey(ctx, "alice", "key-id", "key-hash", "key-name", "key-description", []string{"group1", "group2"}, "sub-1", "test-tenant",
		&expiresAt, false, map[string]string{"env": "prod"}, api_keys.KeyOrigin{DisplayName: "Alice", Issuer: "https://issuer.example.com"}))
	require.NoError(t, store.UpdateLastUsed(ctx, "key-id"))

	got, err := store.Get(ctx, "key-id")
	require.NoError(t, err)
	for _, value := range []string{got.CreationDate, got.LastUsedAt} {
		parsed, err := time.Parse(time.RFC3339, value)
		require.NoError(t, err)
		assert.WithinDuration(t, time.Now(), parsed, time.Minute)
	}
	stored := api_keys.ApiKey{
		ID: "key-id", Name: "key-name", Description: "key-description", Username: "alice", DisplayName: "Alice", Issuer: "https://issuer.example.com",
		Subscription: "sub-1", Tenant: "test-tenant", CreationDate: got.CreationDate, ExpirationDate: expiresAt.UTC().Format(time.RFC3339),
		Status: api_keys.StatusActive, LastUsedAt: got.LastUsedAt, Labels: map[string]string{"env": "prod"},
	}
	assert.Equal(t, stored, *got)

	found, err := store.Search(ctx, "alice", "test-tenant", &api_keys.SearchFilters{}, &api_keys.SortParams{}, &api_keys.PaginationParams{Limit: 1})
	require.NoError(t, err)
	require.Len(t, found.Keys, 1)
	// Search returns the times in the time zone of the process, the other queries in UTC.
	for _, value := range []*string{&found.Keys[0].CreationDate, &found.Keys[0].ExpirationDate, &found.Keys[0].LastUsedAt} {
		parsed, err := time.Parse(time.RFC3339, *value)
		require.NoError(t, err)
		*value = parsed.UTC().Format(time.RFC3339)
	}
	assert.Equal(t, stored, found.Keys[0])

	validated, err := store.GetByHash(ctx, "key-hash")
	require.NoError(t, err)
	assert.Equal(t, api_keys.ApiKey{
		ID: stored.ID, Name: stored.Name, Description: stored.Description, Username: stored.Username, Subscription: stored.Subscription, Tenant: stored.Tenant,
		Groups: []string{"group1", "group2"}, ExpirationDate: stored.ExpirationDate, Status: stored.Status, LastUsedAt: stored.LastUsedAt,
	}, *validated)

	listed, err := store.List(ctx, "alice", api_keys.PaginationParams{Limit: 1}, nil)
	require.NoError(t, err)
	assert.Equal(t, []api_keys.ApiKey{{
		ID: stored.ID, Name: stored.Name, Description: stored.Description, Subscription: stored.Subscription, Tenant: stored.Tenant,
		CreationDate: stored.CreationDate, ExpirationDate: stored.ExpirationDate, Status: stored.Status, LastUsedAt: stored.LastUsedAt,
	}}, listed.Keys)
}

func TestPostgresStore_ReturnsEphemeral(t *testing.T) {
	ctx := t.Context()
	store := openStore(t, newSeededDatabase(t), "tenant-a")
	includeEphemeral := true

	got, err := store.Get(ctx, "tenant-a/ephemeral")
	require.NoError(t, err)
	assert.True(t, got.Ephemeral)

	validated, err := store.GetByHash(ctx, "ephemeral")
	require.NoError(t, err)
	assert.True(t, validated.Ephemeral)

	found, err := store.Search(ctx, "", "tenant-a", &api_keys.SearchFilters{IncludeEphemeral: &includeEphemeral}, &api_keys.SortParams{}, &api_keys.PaginationParams{Limit: 50})
	require.NoError(t, err)
	require.Subset(t, keyNames(found.Keys), []string{"active", "ephemeral"})
	for _, key := range found.Keys {
		assert.Equal(t, strings.HasPrefix(key.Name, "ephemeral"), key.Ephemeral, key.Name)
	}
}

func TestPostgresStore_PagesAndOrder(t *testing.T) {
	ctx := t.Context()
	dbURL := api_keys.NewTestDatabase(t)
	store := openStore(t, dbURL, "tenant-a")
	inOneHour, inTwoHours := time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)
	addKey := func(store *api_keys.PostgresStore, tenant, username, name string, expiresAt *time.Time, ephemeral bool) {
		require.NoError(t, store.AddKey(ctx, username, tenant+name, name, name, "", nil, "sub-1", tenant, expiresAt, ephemeral, nil, api_keys.KeyOrigin{}))
	}

	// given
	addKey(store, "tenant-a", "alice", "b", &inTwoHours, false)
	addKey(store, "tenant-a", "alice", "c", &inOneHour, false)
	addKey(store, "tenant-a", "alice", "a", nil, false)
	addKey(store, "tenant-a", "alice", "ephemeral", &inOneHour, true)
	addKey(store, "tenant-a", "bob", "of-bob", nil, false)
	addKey(openStore(t, dbURL, "tenant-b"), "tenant-b", "alice", "of-tenant-b", nil, false)
	require.NoError(t, store.UpdateLastUsed(ctx, "tenant-ab"))
	require.NoError(t, store.UpdateLastUsed(ctx, "tenant-aa"))
	require.NoError(t, store.Revoke(ctx, "tenant-ac"))

	names := func(result *api_keys.PaginatedResult, err error) []string {
		require.NoError(t, err)
		return keyNames(result.Keys)
	}
	search := func(by, order string, limit, offset int) (*api_keys.PaginatedResult, error) {
		return store.Search(ctx, "alice", "tenant-a", &api_keys.SearchFilters{}, &api_keys.SortParams{By: by, Order: order},
			&api_keys.PaginationParams{Limit: limit, Offset: offset})
	}

	// then keys without a time are last in both directions, and an unknown order is the default
	for order, want := range map[[2]string][]string{
		{"created_at", "asc"}:    {"b", "c", "a"},
		{"created_at", "desc"}:   {"a", "c", "b"},
		{"name", "asc"}:          {"a", "b", "c"},
		{"name", "desc"}:         {"c", "b", "a"},
		{"expires_at", "asc"}:    {"c", "b", "a"},
		{"expires_at", "desc"}:   {"b", "c", "a"},
		{"last_used_at", "asc"}:  {"b", "a", "c"},
		{"last_used_at", "desc"}: {"a", "b", "c"},
		{"key_hash", "random()"}: {"a", "c", "b"},
	} {
		assert.Equal(t, want, names(search(order[0], order[1], 10, 0)), "%v", order)
	}
	assert.Equal(t, []string{"a", "c", "b"}, names(store.List(ctx, "alice", api_keys.PaginationParams{Limit: 10}, nil)))
	assert.Equal(t, []string{"of-bob", "a", "c", "b"}, names(store.List(ctx, "", api_keys.PaginationParams{Limit: 10}, nil)))
	assert.Equal(t, []string{"c"}, names(store.List(ctx, "alice", api_keys.PaginationParams{Limit: 10}, []string{"revoked"})))

	// and a full last page has no more keys
	for name, page := range map[string]func(limit, offset int) (*api_keys.PaginatedResult, error){
		"Search": func(limit, offset int) (*api_keys.PaginatedResult, error) {
			return search("created_at", "desc", limit, offset)
		},
		"List": func(limit, offset int) (*api_keys.PaginatedResult, error) {
			return store.List(ctx, "alice", api_keys.PaginationParams{Limit: limit, Offset: offset}, nil)
		},
	} {
		first, err := page(2, 0)
		assert.Equal(t, []string{"a", "c"}, names(first, err), name)
		assert.True(t, first.HasMore, name)
		last, err := page(1, 2)
		assert.Equal(t, []string{"b"}, names(last, err), name)
		assert.False(t, last.HasMore, name)
	}
}
