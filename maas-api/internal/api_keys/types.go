package api_keys

// Status represents the lifecycle state of an API key.
// API keys follow a one-way state transition: active → revoked/expired.
type Status string

const (
	StatusActive  Status = "active"
	StatusRevoked Status = "revoked"
	StatusExpired Status = "expired"
)

// String returns the string representation of the status.
func (s Status) String() string {
	return string(s)
}

// ApiKey represents metadata for a single API key (without the token itself).
// Used for listing and retrieving API key metadata from the database.
// Note: KeyPrefix is NOT included - it's only shown once at creation (show-once pattern).
// Users should identify keys by name/description for security.
type ApiKey struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Description    string   `json:"description,omitempty"`
	Username       string   `json:"username,omitempty"`
	DisplayName    string   `json:"displayName,omitempty"`  // User-friendly name snapshot at creation (display-only, never used for authorization)
	Issuer         string   `json:"issuer,omitempty"`       // Identity provider that issued the minting token (provenance only, never used for authorization)
	Subscription   string   `json:"subscription,omitempty"` // MaaSSubscription name bound at mint time
	Tenant         string   `json:"tenant,omitempty"`
	Groups         []string `json:"groups,omitempty"` // User's groups at creation (immutable snapshot for authorization)
	CreationDate   string   `json:"creationDate"`
	ExpirationDate string   `json:"expirationDate,omitempty"` // Empty for permanent keys
	Status         Status   `json:"status"`                   // "active", "expired", "revoked"
	LastUsedAt     string   `json:"lastUsedAt,omitempty"`     // Tracks when key was last used for validation
	Ephemeral      bool     `json:"ephemeral"`                // Short-lived programmatic key
}

// ValidationResult holds the result of API key validation (for Authorino HTTP callback).
type ValidationResult struct {
	Valid        bool     `json:"valid"`
	UserID       string   `json:"userId,omitempty"`
	Username     string   `json:"username,omitempty"`
	DisplayName  string   `json:"displayName,omitempty"` // Display-only name snapshot from the key record; authorization uses Username
	Issuer       string   `json:"issuer,omitempty"`      // Provenance snapshot from the key record; authorization uses Username
	KeyID        string   `json:"keyId,omitempty"`
	KeyName      string   `json:"keyName,omitempty"`      // User-provided name for the key
	Groups       []string `json:"groups,omitempty"`       // User groups for subscription-based authorization
	Subscription string   `json:"subscription,omitempty"` // MaaSSubscription name from DB (Authorino → subscription-info)
	Tenant       string   `json:"tenant"`                 // Tenant bound at key creation (always present, empty string for legacy keys)
	// ExpiresAt is RFC3339 and empty for keys that never expire. Authorino caches
	// the validation response, so the gateway checks it on every request.
	ExpiresAt string `json:"expiresAt,omitempty"`
	Reason    string `json:"reason,omitempty"` // If invalid: "key not found", "revoked", etc.
}

// PaginationParams holds pagination parameters.
type PaginationParams struct {
	Limit  int `json:"limit"`  // Default 50, max 100
	Offset int `json:"offset"` // Default 0
}

// PaginatedResult holds the result of a paginated query.
type PaginatedResult struct {
	Keys    []ApiKey
	HasMore bool
}

// ============================================================
// SEARCH REQUEST/RESPONSE TYPES
// ============================================================

// SearchAPIKeysRequest for POST /v1/api-keys/search.
type SearchAPIKeysRequest struct {
	Filters    *SearchFilters    `json:"filters,omitempty"`
	Sort       *SortParams       `json:"sort,omitempty"`
	Pagination *PaginationParams `json:"pagination,omitempty"`
}

// SearchFilters holds all filter criteria for API key search.
type SearchFilters struct {
	// Phase 1: Core filters
	Username string   `json:"username,omitempty"` // Admin-only filter
	Status   []string `json:"status,omitempty"`   // active, revoked, expired

	// Phase 2: Date range filters (future)
	CreatedAfter  *string `json:"createdAfter,omitempty"`  // RFC3339
	CreatedBefore *string `json:"createdBefore,omitempty"` // RFC3339
	ExpiresAfter  *string `json:"expiresAfter,omitempty"`  // RFC3339
	ExpiresBefore *string `json:"expiresBefore,omitempty"` // RFC3339
	LastUsedAfter *string `json:"lastUsedAfter,omitempty"` // RFC3339

	// Phase 3: Text search (future)
	NameContains        *string `json:"nameContains,omitempty"`
	DescriptionContains *string `json:"descriptionContains,omitempty"`

	// Phase 4: Boolean filters (future)
	HasExpiration *bool `json:"hasExpiration,omitempty"` // true = expiring, false = permanent
	HasBeenUsed   *bool `json:"hasBeenUsed,omitempty"`   // true = used, false = never used

	// Subscription filter
	Subscription *string `json:"subscription,omitempty"` // Filter by bound subscription name

	// Identity format filter: "sub" selects keys minted with subject-claim
	// identity (issuer recorded at mint time); "name" selects keys whose
	// stored identity is a login name (no issuer recorded — either minted
	// under login-handle identity resolution, or via OpenShift token
	// authentication). Useful for tracking which identity format each key
	// was minted under during a tenant migration.
	//
	// The "name" classification is inferred from the absent issuer: keys
	// minted via OpenShift token authentication never record an issuer
	// (TokenReview identities have no issuer claim), so they always match
	// "name" regardless of when they were minted. They are identifiable by
	// their username form (e.g. system:serviceaccount:*) and are not
	// affected by the identity-mode change.
	IdentityFormat *string `json:"identityFormat,omitempty"`

	// Ephemeral key filter
	IncludeEphemeral *bool `json:"includeEphemeral,omitempty"` // Include ephemeral keys in results (default: false)
}

// Valid identity format filter values.
const (
	IdentityFormatName = "name"
	IdentityFormatSub  = "sub"
)

// ValidIdentityFormats enumerates accepted identityFormat filter values.
var ValidIdentityFormats = map[string]bool{
	IdentityFormatName: true,
	IdentityFormatSub:  true,
}

// SortParams specifies sorting criteria.
type SortParams struct {
	By    string `json:"by"`    // created_at, expires_at, last_used_at, name
	Order string `json:"order"` // asc, desc
}

// Default values.
const (
	DefaultSortBy    = "created_at"
	DefaultSortOrder = "desc"
	SortOrderAsc     = "asc"
	SortOrderDesc    = "desc"
	DefaultLimit     = 50
	MaxLimit         = 100
)

// ValidSortFields prevents SQL injection via allowlist.
var ValidSortFields = map[string]bool{
	"created_at":   true,
	"expires_at":   true,
	"last_used_at": true,
	"name":         true,
}

// ValidSortOrders allowlist for sort direction.
var ValidSortOrders = map[string]bool{
	"asc":  true,
	"desc": true,
}

// ValidStatuses allowlist for status filtering.
var ValidStatuses = map[string]bool{
	"active":  true,
	"revoked": true,
	"expired": true,
}

// SearchAPIKeysResponse is the HTTP response for POST /v1/api-keys/search.
type SearchAPIKeysResponse struct {
	Object  string   `json:"object"` // Always "list"
	Data    []ApiKey `json:"data"`
	HasMore bool     `json:"has_more"`
}

// ============================================================
// BULK REVOKE TYPES
// ============================================================

// BulkRevokeRequest for POST /v1/api-keys/bulk-revoke.
type BulkRevokeRequest struct {
	Username string `binding:"required" json:"username"`
}

// BulkRevokeResponse returns count of revoked keys.
type BulkRevokeResponse struct {
	RevokedCount int    `json:"revokedCount"`
	Message      string `json:"message"`
}

// TenantRevokeResponse returns count of revoked keys for tenant-wide cleanup.
type TenantRevokeResponse struct {
	RevokedCount int    `json:"revokedCount"`
	Message      string `json:"message"`
}

// ============================================================
// CLEANUP TYPES
// ============================================================

// CleanupResponse is the HTTP response for POST /internal/v1/api-keys/cleanup.
type CleanupResponse struct {
	DeletedCount int64  `json:"deletedCount"`
	Message      string `json:"message"`
}
