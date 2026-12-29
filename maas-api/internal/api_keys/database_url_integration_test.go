//go:build integration

package api_keys

import (
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

func TestPostgresStoreFromURLs_RawAtInPassword(t *testing.T) {
	databaseURL, err := url.Parse(NewTestDatabase(t))
	require.NoError(t, err)
	user := databaseURL.User.Username()
	password, _ := databaseURL.User.Password()
	require.Contains(t, password, "@", "the password in TEST_DATABASE_URL has to contain an @")
	databaseURL.User = nil
	rawURL := strings.Replace(databaseURL.String(), "://", "://"+user+":"+password+"@", 1)

	store, err := NewPostgresStoreFromURLs(t.Context(), logger.Development(), rawURL, rawURL, "test-tenant")

	require.NoError(t, err)
	require.NoError(t, store.Close())
}
