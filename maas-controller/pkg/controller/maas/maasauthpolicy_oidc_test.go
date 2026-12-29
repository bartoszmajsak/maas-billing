/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package maas

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

func maasAuthPolicyOIDCTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	assert.NoError(t, corev1.AddToScheme(scheme))
	assert.NoError(t, maasv1alpha1.AddToScheme(scheme))
	return scheme
}

func TestFetchOIDCConfig_NoTenant(t *testing.T) {
	scheme := maasAuthPolicyOIDCTestScheme(t)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()

	reconciler := &MaaSAuthPolicyReconciler{
		Client:          client,
		Scheme:          scheme,
		TenantNamespace: "models-as-a-service",
	}

	config := reconciler.fetchOIDCConfig(context.Background(), logr.Discard(), "models-as-a-service")
	assert.Nil(t, config, "should return nil when Tenant doesn't exist")
}

func TestFetchTenantPlatformContext_DiscoveredTenantMissingBridgeFailsClosed(t *testing.T) {
	scheme := maasAuthPolicyOIDCTestScheme(t)
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "ai-tenant-team-a",
			Labels: map[string]string{tenantreconcile.LabelManagedByAITenant: "true"},
		},
	}
	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(namespace).Build()

	reconciler := &MaaSAuthPolicyReconciler{
		Client:                          client,
		Scheme:                          scheme,
		TenantNamespace:                 "models-as-a-service",
		TenantNamespaceDiscoveryEnabled: true,
		GatewayName:                     "maas-default-gateway",
		GatewayNamespace:                "openshift-ingress",
	}

	platformContext, err := reconciler.fetchTenantPlatformContext(context.Background(), logr.Discard(), "ai-tenant-team-a")

	assert.Nil(t, platformContext)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "refusing to use default platform context")
}

func TestFetchOIDCConfig_NoExternalOIDC(t *testing.T) {
	scheme := maasAuthPolicyOIDCTestScheme(t)

	// Create Tenant without externalOIDC
	tenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.TenantInstanceName,
			Namespace: "models-as-a-service",
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(tenant).
		Build()

	reconciler := &MaaSAuthPolicyReconciler{
		Client:          client,
		Scheme:          scheme,
		TenantNamespace: "models-as-a-service",
	}

	config := reconciler.fetchOIDCConfig(context.Background(), logr.Discard(), "models-as-a-service")
	assert.Nil(t, config, "should return nil when externalOIDC is not configured")
}

func TestFetchOIDCConfig_WithExternalOIDC(t *testing.T) {
	scheme := maasAuthPolicyOIDCTestScheme(t)

	// Create Tenant with externalOIDC
	tenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.TenantInstanceName,
			Namespace: "models-as-a-service",
		},
		Spec: maasv1alpha1.TenantSpec{
			ExternalOIDC: &maasv1alpha1.TenantExternalOIDCConfig{
				IssuerURL: "https://keycloak.example.com/realms/test",
				ClientID:  "test-client",
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(tenant).
		Build()

	reconciler := &MaaSAuthPolicyReconciler{
		Client:          client,
		Scheme:          scheme,
		TenantNamespace: "models-as-a-service",
	}

	config := reconciler.fetchOIDCConfig(context.Background(), logr.Discard(), "models-as-a-service")
	assert.NotNil(t, config, "should return config when externalOIDC is configured")
	assert.Equal(t, "https://keycloak.example.com/realms/test", config.IssuerURL)
	assert.Equal(t, "test-client", config.ClientID)
}

func TestFetchOIDCConfig_WithAITenantOIDC(t *testing.T) {
	scheme := maasAuthPolicyOIDCTestScheme(t)

	tenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.TenantInstanceName,
			Namespace: "ai-tenant-team-a",
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        "team-a",
				tenantreconcile.LabelTenantNamespace:   "ai-tenant-team-a",
			},
			Annotations: map[string]string{
				tenantreconcile.AnnotationAITenantName:      "team-a",
				tenantreconcile.AnnotationAITenantNamespace: tenantreconcile.DefaultAITenantNamespace,
			},
		},
		Spec: maasv1alpha1.TenantSpec{
			ExternalOIDC: &maasv1alpha1.TenantExternalOIDCConfig{
				IssuerURL: "https://stale.example.com",
				ClientID:  "stale-client",
			},
		},
	}
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-a",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			OIDC: &maasv1alpha1.TenantExternalOIDCConfig{
				IssuerURL: "https://keycloak.example.com/realms/team-a",
				ClientID:  "team-a-client",
			},
		},
		Status: maasv1alpha1.AITenantStatus{
			GatewayRef: maasv1alpha1.TenantGatewayRef{
				Namespace: "openshift-ingress",
				Name:      "team-a-gateway",
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(tenant, aitenant).
		Build()

	reconciler := &MaaSAuthPolicyReconciler{
		Client:          client,
		Scheme:          scheme,
		TenantNamespace: "models-as-a-service",
	}

	config := reconciler.fetchOIDCConfig(context.Background(), logr.Discard(), "ai-tenant-team-a")
	assert.NotNil(t, config, "should return config from AITenant")
	assert.Equal(t, "https://keycloak.example.com/realms/team-a", config.IssuerURL)
	assert.Equal(t, "team-a-client", config.ClientID)
}

func TestFetchOIDCConfig_WithMaasTenantConfigAITenantOIDC(t *testing.T) {
	scheme := maasAuthPolicyOIDCTestScheme(t)

	tenantConfig := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.MaasTenantConfigInstanceName,
			Namespace: "ai-tenant-team-a",
			Labels: map[string]string{
				tenantreconcile.LabelManagedByAITenant: "true",
				tenantreconcile.LabelTenantName:        "team-a",
				tenantreconcile.LabelTenantNamespace:   "ai-tenant-team-a",
			},
			Annotations: map[string]string{
				tenantreconcile.AnnotationAITenantName:      "team-a",
				tenantreconcile.AnnotationAITenantNamespace: tenantreconcile.DefaultAITenantNamespace,
			},
		},
	}
	aitenant := &maasv1alpha1.AITenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "team-a",
			Namespace: tenantreconcile.DefaultAITenantNamespace,
		},
		Spec: maasv1alpha1.AITenantSpec{
			OIDC: &maasv1alpha1.TenantExternalOIDCConfig{
				IssuerURL: "https://keycloak.example.com/realms/team-a",
				ClientID:  "team-a-client",
				TTL:       600,
			},
		},
		Status: maasv1alpha1.AITenantStatus{
			GatewayRef: maasv1alpha1.TenantGatewayRef{
				Namespace: "openshift-ingress",
				Name:      "team-a-gateway",
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(tenantConfig, aitenant).
		Build()

	reconciler := &MaaSAuthPolicyReconciler{
		Client:          client,
		Scheme:          scheme,
		TenantNamespace: "models-as-a-service",
	}

	config := reconciler.fetchOIDCConfig(context.Background(), logr.Discard(), "ai-tenant-team-a")
	assert.NotNil(t, config, "should return config from owning AITenant")
	assert.Equal(t, "https://keycloak.example.com/realms/team-a", config.IssuerURL)
	assert.Equal(t, "team-a-client", config.ClientID)
}

func TestFetchOIDCConfig_EmptyIssuerURL(t *testing.T) {
	scheme := maasAuthPolicyOIDCTestScheme(t)

	// Create Tenant with empty issuerUrl
	tenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.TenantInstanceName,
			Namespace: "models-as-a-service",
		},
		Spec: maasv1alpha1.TenantSpec{
			ExternalOIDC: &maasv1alpha1.TenantExternalOIDCConfig{
				IssuerURL: "",
				ClientID:  "test-client",
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(tenant).
		Build()

	reconciler := &MaaSAuthPolicyReconciler{
		Client:          client,
		Scheme:          scheme,
		TenantNamespace: "models-as-a-service",
	}

	config := reconciler.fetchOIDCConfig(context.Background(), logr.Discard(), "models-as-a-service")
	assert.Nil(t, config, "should return nil when issuerUrl is empty")
}

func TestFetchOIDCConfig_EmptyClientID(t *testing.T) {
	scheme := maasAuthPolicyOIDCTestScheme(t)

	// Create Tenant with empty clientId
	tenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.TenantInstanceName,
			Namespace: "models-as-a-service",
		},
		Spec: maasv1alpha1.TenantSpec{
			ExternalOIDC: &maasv1alpha1.TenantExternalOIDCConfig{
				IssuerURL: "https://keycloak.example.com/realms/test",
				ClientID:  "",
			},
		},
	}

	client := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(tenant).
		Build()

	reconciler := &MaaSAuthPolicyReconciler{
		Client:          client,
		Scheme:          scheme,
		TenantNamespace: "models-as-a-service",
	}

	config := reconciler.fetchOIDCConfig(context.Background(), logr.Discard(), "models-as-a-service")
	assert.Nil(t, config, "should return nil when clientId is empty (audience validation required)")
}

func TestCELExpressions_SupportOIDC(t *testing.T) {
	// Test that CEL expressions include OIDC identity fields.
	// Both modes share the API key and K8s branches; only the OIDC claim differs.
	for _, tc := range []struct {
		name   string
		useSub bool
	}{
		{"sub mode", true},
		{"legacy mode", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, celUserID(tc.useSub), "auth.identity.user.username",
				"celUserID should fall back to K8s user.username")
			assert.Contains(t, celUsername(tc.useSub), "auth.identity.user.username",
				"celUsername should fall back to K8s user.username")
			assert.Contains(t, celUserID(tc.useSub), "auth.metadata.apiKeyValidation.userId",
				"celUserID should use the API key validation userId")
			assert.Contains(t, celUsername(tc.useSub), "auth.metadata.apiKeyValidation.username",
				"celUsername should use the API key validation username")
		})
	}

	// In sub mode the subject claim carries identity and the login handle is
	// not consulted for identity.
	assert.Contains(t, celUserID(true), "auth.identity.sub",
		"celUserID should check for OIDC sub claim")
	assert.Contains(t, celUsername(true), "auth.identity.sub",
		"celUsername should check for OIDC sub claim")
	assert.NotContains(t, celUsername(true), "preferred_username",
		"X-MaaS-Username expression should use sub, not the login handle")
	assert.NotContains(t, celUserID(true), "preferred_username",
		"celUserID expression should use sub, not the login handle")

	// In legacy mode the login-handle claim carries identity, with the
	// subject claim as fallback when the handle is absent.
	assert.Contains(t, celUsername(false), "auth.identity.preferred_username",
		"legacy celUsername should check for the login-handle claim")
	subIdx := findSubstring(celUsername(false), "auth.identity.sub")
	handleIdx := findSubstring(celUsername(false), "auth.identity.preferred_username")
	assert.True(t, handleIdx >= 0 && subIdx > handleIdx,
		"legacy celUsername should prefer the login handle over the subject claim")

	assert.Contains(t, celGroups, "auth.identity.groups",
		"celGroups should check for OIDC groups claim")
	assert.Contains(t, celGroups, "auth.identity.user.groups",
		"celGroups should fall back to K8s user.groups")
	assert.Contains(t, celTokenGroupsHeaderJSON, "size(auth.identity.groups) > 0",
		"X-MaaS-Group expression should handle empty OIDC groups claim")
	assert.Contains(t, celTokenGroupsHeaderJSON, `'["system:authenticated"]'`,
		"X-MaaS-Group expression should preserve default subscription access for OIDC tokens with no groups")
	assert.Contains(t, celTokenGroupsHeaderJSON, "size(auth.identity.user.groups) > 0",
		"X-MaaS-Group expression should avoid empty JSON group values for K8s tokens")
	assert.Contains(t, celTokenGroupsHeaderJSON, `'["system:authenticated","' + auth.identity.user.groups.join('","') + '"]'`,
		"X-MaaS-Group expression should preserve default subscription access for K8s user.groups tokens")
	assert.Contains(t, celTokenGroupsHeaderJSON, "auth.identity.groups.all",
		"X-MaaS-Group expression should validate OIDC groups before JSON string construction")
	assert.Contains(t, celTokenGroupsHeaderJSON, safeGroupNamePattern,
		"X-MaaS-Group expression should use the safe group-name pattern")

	// Display name is display-only metadata sourced from the IdP's display-name
	// claim, falling back to the login handle; it never carries identity.
	assert.Contains(t, celDisplayName, "auth.identity.name",
		"X-MaaS-Display-Name expression should use the display-name claim")
	assert.Contains(t, celDisplayName, "auth.identity.preferred_username",
		"X-MaaS-Display-Name expression should fall back to the login handle")
}

func TestCELExpressions_UserIDVsUsername(t *testing.T) {
	for _, useSub := range []bool{true, false} {
		// Test that celUserID uses userId (UUID for cache keys)
		assert.Contains(t, celUserID(useSub), "auth.metadata.apiKeyValidation.userId",
			"celUserID should use userId for API key cache keys (UUID)")

		// Test that celUsername uses username (service account name for authz)
		assert.Contains(t, celUsername(useSub), "auth.metadata.apiKeyValidation.username",
			"celUsername should use username for API key authorization (service account name)")

		// Verify celUserID does NOT use .username (it should use .userId)
		assert.NotContains(t, celUserID(useSub), "apiKeyValidation.username",
			"celUserID should NOT use username field")

		// Verify celUsername does NOT use .userId (it should use .username)
		assert.NotContains(t, celUsername(useSub), "apiKeyValidation.userId",
			"celUsername should NOT use userId field")
	}
}

func TestCELExpressions_OrderMatters(t *testing.T) {
	// Verify that OIDC checks come before K8s checks
	// This is important because OIDC and K8s identity structures differ

	// For username: the OIDC claim is checked before user.username in both modes
	for _, useSub := range []bool{true, false} {
		oidcClaim := "auth.identity.sub"
		if !useSub {
			oidcClaim = "auth.identity.preferred_username"
		}
		oidcIdx := findSubstring(celUserID(useSub), oidcClaim)
		userUsernameIdx := findSubstring(celUserID(useSub), "user.username")
		assert.True(t, oidcIdx >= 0, "should check for the OIDC identity claim")
		assert.True(t, userUsernameIdx >= 0, "should check for user.username")
		assert.True(t, oidcIdx < userUsernameIdx,
			"should check the OIDC claim before user.username (K8s)")
	}

	// For groups: should check auth.identity.groups before auth.identity.user.groups
	identityGroupsIdx := findSubstring(celGroups, "auth.identity.groups")
	userGroupsIdx := findSubstring(celGroups, "auth.identity.user.groups")
	assert.True(t, identityGroupsIdx >= 0, "should check for auth.identity.groups")
	assert.True(t, userGroupsIdx >= 0, "should check for auth.identity.user.groups")
	assert.True(t, identityGroupsIdx < userGroupsIdx,
		"should check auth.identity.groups (OIDC) before auth.identity.user.groups (K8s)")
}

func TestBuildGatewayAuthPolicySpec_OIDCClientBound(t *testing.T) {
	oidc := &oidcConfig{
		IssuerURL: "https://keycloak.example.com/realms/test",
		ClientID:  "my-maas-client",
		TTL:       300,
	}
	obj := gatewayAuthPolicySpecTestObject(t, oidc)

	authz := nestedMapRequired(t, obj, "spec", "defaults", "rules", "authorization")

	rule, exists := authz["oidc-client-bound"]
	assert.True(t, exists, "oidc-client-bound rule should be present when OIDC config is provided")

	ruleMap, ok := rule.(map[string]any)
	assert.True(t, ok, "oidc-client-bound should be a map")

	// Verify patternMatching.patterns[0].value matches the configured clientId
	patterns, _, _ := unstructured.NestedSlice(ruleMap, "patternMatching", "patterns")
	assert.Len(t, patterns, 1, "should have exactly one pattern")
	patternMap, ok := patterns[0].(map[string]any)
	assert.True(t, ok, "pattern should be a map")
	assert.Equal(t, "auth.identity.azp", patternMap["selector"], "selector should be auth.identity.azp")
	assert.Equal(t, "eq", patternMap["operator"], "operator should be eq")
	assert.Equal(t, "my-maas-client", patternMap["value"], "value should match clientId")

	// Verify the when predicate guards on has(auth.identity.azp) so that
	// OpenShift TokenReview identities (no azp claim) are not denied
	whenSlice, _, _ := unstructured.NestedSlice(ruleMap, "when")
	assert.Len(t, whenSlice, 1, "should have exactly one when predicate")
	whenMap, ok := whenSlice[0].(map[string]any)
	assert.True(t, ok)
	predicate, _ := whenMap["predicate"].(string)
	assert.Contains(t, predicate, "has(auth.identity.azp)",
		"when predicate must guard on has(auth.identity.azp) to protect OpenShift TokenReview identities")
	assert.Contains(t, predicate, `Bearer [^.]+\\.[^.]+\\.[^.]+`,
		"when predicate should match only JWT-shaped Bearer tokens")
}

func TestBuildGatewayAuthPolicySpec_OIDCClientBound_AbsentWithoutOIDC(t *testing.T) {
	obj := gatewayAuthPolicySpecTestObject(t, nil)
	authz := nestedMapRequired(t, obj, "spec", "defaults", "rules", "authorization")
	_, exists := authz["oidc-client-bound"]
	assert.False(t, exists, "oidc-client-bound rule must not be present when OIDC is not configured")
}

func TestBuildGatewayAuthPolicySpec_OIDCTTLPropagated(t *testing.T) {
	t.Run("custom TTL is emitted to AuthPolicy", func(t *testing.T) {
		oidc := &oidcConfig{
			IssuerURL: "https://keycloak.example.com/realms/test",
			ClientID:  "maas-client",
			TTL:       600,
		}
		obj := gatewayAuthPolicySpecTestObject(t, oidc)
		ttl, found, err := unstructured.NestedInt64(obj.Object,
			"spec", "defaults", "rules", "authentication", "oidc-identities", "jwt", "ttl")
		assert.NoError(t, err)
		assert.True(t, found, "jwt.ttl should be present")
		assert.Equal(t, int64(600), ttl, "jwt.ttl should reflect the CRD TTL value")
	})

	t.Run("default TTL 300 is emitted when CRD TTL is 300", func(t *testing.T) {
		oidc := &oidcConfig{
			IssuerURL: "https://keycloak.example.com/realms/test",
			ClientID:  "maas-client",
			TTL:       300,
		}
		obj := gatewayAuthPolicySpecTestObject(t, oidc)
		ttl, _, _ := unstructured.NestedInt64(obj.Object,
			"spec", "defaults", "rules", "authentication", "oidc-identities", "jwt", "ttl")
		assert.Equal(t, int64(300), ttl)
	})
}

// Helper function to find substring index
func findSubstring(s, substr string) int {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return i
		}
	}
	return -1
}

// TestBuildGatewayAuthPolicySpec_IdentityModeHeaders verifies that the gateway
// policy selects the tenant-configured OIDC identity claim for the
// X-MaaS-Username header and injects issuer headers only for subject-claim
// (use-oidc-sub) tenants.
func TestBuildGatewayAuthPolicySpec_IdentityModeHeaders(t *testing.T) {
	r := &MaaSAuthPolicyReconciler{
		ClusterAudience:  "https://kubernetes.default.svc",
		MetadataCacheTTL: 60,
		AuthzCacheTTL:    60,
	}

	oidc := &oidcConfig{
		IssuerURL: "https://keycloak.example.com/realms/test",
		ClientID:  "maas-client",
		TTL:       300,
	}

	t.Run("sub mode", func(t *testing.T) {
		oidc.UseOIDCSub = true
		spec := r.buildGatewayAuthPolicySpec("{}", oidc, false, "", "models-as-a-service", "test-gateway-ns", "test-gateway")
		obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}

		expr, found, err := unstructured.NestedString(obj.Object,
			"spec", "defaults", "rules", "response", "success", "headers", "X-MaaS-Username-Token", "plain", "expression")
		require.NoError(t, err)
		require.True(t, found, "X-MaaS-Username-Token header should exist")
		assert.Contains(t, expr, "auth.identity.sub",
			"sub mode should resolve identity from the subject claim")
		assert.NotContains(t, expr, "preferred_username",
			"sub mode should not consult the login handle for identity")

		_, found, err = unstructured.NestedMap(obj.Object,
			"spec", "defaults", "rules", "response", "success", "headers", "X-MaaS-Issuer-Token")
		require.NoError(t, err)
		assert.True(t, found, "sub mode should inject X-MaaS-Issuer for token traffic")

		_, found, err = unstructured.NestedMap(obj.Object,
			"spec", "defaults", "rules", "response", "success", "headers", "X-MaaS-Issuer")
		require.NoError(t, err)
		assert.True(t, found, "sub mode should inject X-MaaS-Issuer for API key traffic")
	})

	t.Run("legacy mode", func(t *testing.T) {
		oidc.UseOIDCSub = false
		spec := r.buildGatewayAuthPolicySpec("{}", oidc, false, "", "models-as-a-service", "test-gateway-ns", "test-gateway")
		obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}

		expr, found, err := unstructured.NestedString(obj.Object,
			"spec", "defaults", "rules", "response", "success", "headers", "X-MaaS-Username-Token", "plain", "expression")
		require.NoError(t, err)
		require.True(t, found, "X-MaaS-Username-Token header should exist")
		assert.Contains(t, expr, "auth.identity.preferred_username",
			"legacy mode should resolve identity from the login-handle claim")

		_, found, err = unstructured.NestedMap(obj.Object,
			"spec", "defaults", "rules", "response", "success", "headers", "X-MaaS-Issuer-Token")
		require.NoError(t, err)
		assert.False(t, found, "legacy mode should not inject issuer headers")

		_, found, err = unstructured.NestedMap(obj.Object,
			"spec", "defaults", "rules", "response", "success", "headers", "X-MaaS-Issuer")
		require.NoError(t, err)
		assert.False(t, found, "legacy mode should not inject issuer headers")
	})

	t.Run("no OIDC config defaults to legacy", func(t *testing.T) {
		spec := r.buildGatewayAuthPolicySpec("{}", nil, false, "", "models-as-a-service", "test-gateway-ns", "test-gateway")
		obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}

		expr, found, err := unstructured.NestedString(obj.Object,
			"spec", "defaults", "rules", "response", "success", "headers", "X-MaaS-Username-Token", "plain", "expression")
		require.NoError(t, err)
		require.True(t, found, "X-MaaS-Username-Token header should exist")
		assert.Contains(t, expr, "auth.identity.preferred_username",
			"tenants without OIDC configuration keep the legacy identity expression")

		_, found, err = unstructured.NestedMap(obj.Object,
			"spec", "defaults", "rules", "response", "success", "headers", "X-MaaS-Issuer-Token")
		require.NoError(t, err)
		assert.False(t, found, "tenants without OIDC configuration get no issuer headers")
	})
}

// TestFetchOIDCConfig_UseOIDCSub verifies that fetchOIDCConfig propagates the
// AITenant use-oidc-sub annotation into the resolved OIDC configuration.
func TestFetchOIDCConfig_UseOIDCSub(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, maasv1alpha1.AddToScheme(scheme))

	newTenant := func(annotations map[string]string) *maasv1alpha1.Tenant {
		return &maasv1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{
				Name:      maasv1alpha1.TenantInstanceName,
				Namespace: "models-as-a-service",
				Labels: map[string]string{
					"maas.opendatahub.io/managed-by-aitenant": "true",
					"maas.opendatahub.io/tenant-name":         "default",
					"maas.opendatahub.io/tenant-namespace":    "models-as-a-service",
				},
				Annotations: map[string]string{
					"maas.opendatahub.io/aitenant-name":      "default",
					"maas.opendatahub.io/aitenant-namespace": "models-as-a-service",
				},
			},
		}
	}
	newAITenant := func(annotations map[string]string) *maasv1alpha1.AITenant {
		return &maasv1alpha1.AITenant{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "default",
				Namespace:   "models-as-a-service",
				Annotations: annotations,
			},
			Spec: maasv1alpha1.AITenantSpec{
				OIDC: &maasv1alpha1.TenantExternalOIDCConfig{
					IssuerURL: "https://keycloak.example.com/realms/test",
					ClientID:  "maas-client",
					TTL:       300,
				},
			},
			Status: maasv1alpha1.AITenantStatus{
				GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: "test-gateway-ns", Name: "test-gateway"},
			},
		}
	}

	cases := []struct {
		name    string
		annot   map[string]string
		wantSub bool
	}{
		{"annotation true", map[string]string{"maas.opendatahub.io/use-oidc-sub": "true"}, true},
		{"no annotation", nil, true},
		{"annotation false", map[string]string{"maas.opendatahub.io/use-oidc-sub": "false"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(newTenant(nil), newAITenant(tc.annot)).Build()
			r := &MaaSAuthPolicyReconciler{Client: client, Scheme: scheme, TenantNamespace: "models-as-a-service"}
			config := r.fetchOIDCConfig(context.Background(), logr.Discard(), "models-as-a-service")
			require.NotNil(t, config)
			assert.Equal(t, tc.wantSub, config.UseOIDCSub)
		})
	}
}

// TestBuildGatewayAuthPolicySpec_IdentityModeRego verifies that the OPA
// model-access rule resolves non-API-key usernames from the
// tenant-configured identity claim: the subject claim in sub mode, the
// login-handle claim (with subject fallback) in legacy mode.
func TestBuildGatewayAuthPolicySpec_IdentityModeRego(t *testing.T) {
	r := &MaaSAuthPolicyReconciler{
		ClusterAudience:  "https://kubernetes.default.svc",
		MetadataCacheTTL: 60,
		AuthzCacheTTL:    60,
	}

	oidc := &oidcConfig{
		IssuerURL: "https://keycloak.example.com/realms/test",
		ClientID:  "maas-client",
		TTL:       300,
	}

	getRego := func(t *testing.T, useSub bool) string {
		t.Helper()
		oidc.UseOIDCSub = useSub
		spec := r.buildGatewayAuthPolicySpec("{}", oidc, false, "", "models-as-a-service", "test-gateway-ns", "test-gateway")
		obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		rego, found, err := unstructured.NestedString(obj.Object,
			"spec", "defaults", "rules", "authorization", "require-group-membership", "opa", "rego")
		require.NoError(t, err)
		require.True(t, found, "require-group-membership rego should exist")
		return rego
	}

	t.Run("sub mode", func(t *testing.T) {
		rego := getRego(t, true)
		assert.Contains(t, rego, "else := input.auth.identity.sub\n\t{ object.get(input.auth, \"identity\", {}).sub != \"\" }\nelse := input.auth.identity.user.username",
			"sub mode should resolve username from the subject claim before the K8s fallback")
		assert.NotContains(t, rego, "input.auth.identity.preferred_username",
			"sub mode should not consult the login handle in the model-access rule")
	})

	t.Run("legacy mode", func(t *testing.T) {
		rego := getRego(t, false)
		assert.Contains(t, rego, "else := input.auth.identity.preferred_username\n\t{ object.get(input.auth, \"identity\", {}).preferred_username != \"\" }\nelse := input.auth.identity.sub",
			"legacy mode should resolve username from the login-handle claim with subject fallback")
	})
}
