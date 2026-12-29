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
	"maps"
	"testing"

	"github.com/go-logr/logr"
	authorinocel "github.com/kuadrant/authorino/pkg/expressions/cel"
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
				IssuerURL:               "https://keycloak.example.com/realms/test",
				ClientID:                "test-client",
				Audience:                "maas-api",
				AccessTokenPurposeClaim: "token_use",
				AccessTokenPurpose:      "access",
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
	assert.Equal(t, "maas-api", config.Audience)
	assert.Equal(t, "token_use", config.AccessTokenPurposeClaim)
	assert.Equal(t, "access", config.AccessTokenPurpose)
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

func TestFetchOIDCConfig_AccessTokenPurposePair(t *testing.T) {
	scheme := maasAuthPolicyOIDCTestScheme(t)
	tenant := &maasv1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:      maasv1alpha1.TenantInstanceName,
			Namespace: "models-as-a-service",
		},
		Spec: maasv1alpha1.TenantSpec{
			ExternalOIDC: &maasv1alpha1.TenantExternalOIDCConfig{
				IssuerURL:               "https://keycloak.example.com/realms/test",
				ClientID:                "test-client",
				AccessTokenPurposeClaim: "token_use",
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
	assert.Nil(t, config, "purpose claim and value must be configured together")
}

// The claim follows the AITenant, and stays the login name until its controller has recorded a choice.
func TestFetchOIDCConfig_UseOIDCSub(t *testing.T) {
	const namespace = "ai-tenant-team-a"
	recorded := []metav1.Condition{{Type: tenantreconcile.ConditionOIDCIdentityModeDefaulted, Status: metav1.ConditionTrue}}

	for name, tc := range map[string]struct {
		annotations map[string]string
		conditions  []metav1.Condition
		want        bool
	}{
		"not recorded yet":        {want: false},
		"recorded":                {conditions: recorded, want: true},
		"recorded, opted out":     {conditions: recorded, annotations: map[string]string{tenantreconcile.AnnotationUseOIDCSub: "false"}, want: false},
		"recorded, explicit true": {conditions: recorded, annotations: map[string]string{tenantreconcile.AnnotationUseOIDCSub: "true"}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := maasAuthPolicyOIDCTestScheme(t)
			client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				&maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
					Name:      maasv1alpha1.MaasTenantConfigInstanceName,
					Namespace: namespace,
					Labels: map[string]string{
						tenantreconcile.LabelManagedByAITenant: "true",
						tenantreconcile.LabelTenantName:        "team-a",
						tenantreconcile.LabelTenantNamespace:   namespace,
					},
					Annotations: map[string]string{
						tenantreconcile.AnnotationAITenantName:      "team-a",
						tenantreconcile.AnnotationAITenantNamespace: tenantreconcile.DefaultAITenantNamespace,
					},
				}},
				&maasv1alpha1.AITenant{
					ObjectMeta: metav1.ObjectMeta{Name: "team-a", Namespace: tenantreconcile.DefaultAITenantNamespace, Annotations: tc.annotations},
					Spec: maasv1alpha1.AITenantSpec{OIDC: &maasv1alpha1.TenantExternalOIDCConfig{
						IssuerURL: "https://keycloak.example.com/realms/test", ClientID: "maas-client", TTL: 300,
					}},
					Status: maasv1alpha1.AITenantStatus{
						GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: "test-gateway-ns", Name: "test-gateway"},
						Conditions: tc.conditions,
					},
				},
			).Build()
			reconciler := &MaaSAuthPolicyReconciler{
				Client: client, Scheme: scheme, TenantNamespace: "models-as-a-service", TenantNamespaceDiscoveryEnabled: true,
			}

			config := reconciler.fetchOIDCConfig(t.Context(), logr.Discard(), namespace)

			require.NotNil(t, config)
			assert.Equal(t, tc.want, config.UseOIDCSub)
		})
	}
}

// The user name of a JWT comes from its own claims, user.username is for TokenReview.
func TestTokenUsernameFollowsIdentityType(t *testing.T) {
	identity := map[string]any{
		"iss":  "https://keycloak.example.com/realms/test",
		"user": map[string]any{"username": "kubernetes-user"},
	}
	authorizationJSON := gatewayAuthorizationJSON(t, map[string]any{"auth": map[string]any{"identity": identity}})

	for name, expression := range map[string]string{"login name": celTokenLoginName, "subject": celTokenSubject} {
		t.Run(name, func(t *testing.T) {
			value, err := compileAuthorinoCEL(t, expression).ResolveFor(authorizationJSON)

			require.Error(t, err)
			assert.Nil(t, value)
		})
	}
}

// Authorino cancels a priority group when one of its headers or filters fails, so the user name
// shares its group only with the issuer: maas-api needs both for the owner of an API key, and
// the issuer cannot fail.
func TestBuildGatewayAuthPolicySpec_UsernameHasItsOwnPriority(t *testing.T) {
	obj := gatewayAuthPolicySpecTestObject(t, &oidcConfig{IssuerURL: "https://issuer.example.com", ClientID: "maas-client", UseOIDCSub: true})
	const username, issuer = "X-MaaS-Username-Token", "X-MaaS-Issuer"
	owner := map[string]any{}
	var others []any
	for _, kind := range []string{"headers", "filters"} {
		for name, config := range nestedMapRequired(t, obj, "spec", "defaults", "rules", "response", "success", kind) {
			config, ok := config.(map[string]any)
			require.True(t, ok)
			if name == username || name == issuer {
				owner[name] = config["priority"]
				continue
			}
			others = append(others, config["priority"])
		}
	}

	require.NotNil(t, owner[username])
	assert.Equal(t, owner[username], owner[issuer])
	assert.NotContains(t, others, owner[username])
}

// The claim that identifies an external OIDC user is the same in the headers for maas-api, in the
// subscription selection and in the rate limits. The name and the issuer are only sent to where
// API keys are created.
func TestBuildGatewayAuthPolicySpec_OIDCIdentityMode(t *testing.T) {
	const (
		issuer    = "https://issuer.example.com/realms/test"
		subject   = "7d1f6a52-0b0c-4f43-9b52-4e3c7a0f8d11"
		keysPath  = "/maas-api/v1/api-keys"
		modelPath = "/llm/model-a/v1/chat/completions"
		notSent   = "<not sent>"
	)
	jwt := func(name any) map[string]any {
		return map[string]any{"iss": issuer, "sub": subject, "azp": "maas-client", "preferred_username": "alice", "name": name}
	}
	withLoginName := func(loginName any) map[string]any {
		claims := jwt("Alice")
		claims["preferred_username"] = loginName
		return claims
	}
	withSubject := func(claims map[string]any, value any) map[string]any {
		claims["sub"] = value
		return claims
	}
	tokenReview := map[string]any{"user": map[string]any{"username": "system:serviceaccount:ns:sa"}}

	for name, tc := range map[string]struct {
		useOIDCSub bool
		path       string
		identity   map[string]any

		wantUsername    string
		wantDisplayName string
		wantIssuer      string
	}{
		"login name on a model route": {
			path: modelPath, identity: jwt("Alice"), wantUsername: "alice", wantDisplayName: notSent, wantIssuer: notSent,
		},
		"subject on a model route": {
			useOIDCSub: true, path: modelPath, identity: jwt("Alice"), wantUsername: subject, wantDisplayName: notSent, wantIssuer: notSent,
		},
		// Without an issuer, maas-api stores a key as owned by a login name.
		"login name creates an API key": {
			path: keysPath, identity: jwt("Alice Łąka"), wantUsername: "alice", wantDisplayName: "Alice Łąka", wantIssuer: notSent,
		},
		"subject creates an API key": {
			useOIDCSub: true, path: keysPath, identity: jwt("Alice Łąka"), wantUsername: subject, wantDisplayName: "Alice Łąka", wantIssuer: issuer,
		},
		"name with a control character": {
			useOIDCSub: true, path: keysPath, identity: jwt("Alice\r\nX-MaaS-Issuer: https://other.example.com"),
			wantUsername: subject, wantDisplayName: "alice", wantIssuer: issuer,
		},
		"name that is not text": {
			useOIDCSub: true, path: keysPath, identity: jwt(map[string]any{"first": "Alice"}),
			wantUsername: subject, wantDisplayName: "alice", wantIssuer: issuer,
		},
		"empty login name": {
			path: modelPath, identity: withLoginName(""), wantUsername: subject, wantDisplayName: notSent, wantIssuer: notSent,
		},
		"null login name": {
			path: modelPath, identity: withLoginName(nil), wantUsername: subject, wantDisplayName: notSent, wantIssuer: notSent,
		},
		"login name that is not text": {
			path: keysPath, identity: withLoginName([]any{"bob"}), wantUsername: subject, wantDisplayName: "Alice", wantIssuer: notSent,
		},
		// A plain header would carry "<nil>" for null, which is a user name to maas-api.
		"null subject": {
			useOIDCSub: true, path: keysPath, identity: withSubject(jwt("Alice"), nil), wantUsername: "", wantDisplayName: "Alice", wantIssuer: issuer,
		},
		"no login name and a subject that is not text": {
			path: keysPath, identity: withSubject(withLoginName(nil), []any{"alice"}), wantUsername: "", wantDisplayName: "Alice", wantIssuer: notSent,
		},
		"Kubernetes user in a tenant that uses the subject": {
			useOIDCSub: true, path: keysPath, identity: tokenReview,
			wantUsername: "system:serviceaccount:ns:sa",
		},
	} {
		t.Run(name, func(t *testing.T) {
			policy := gatewayAuthPolicySpecTestObject(t, &oidcConfig{IssuerURL: issuer, ClientID: "maas-client", TTL: 300, UseOIDCSub: tc.useOIDCSub})
			authorization := "Bearer header.payload.signature"
			if _, isJWT := tc.identity["iss"]; !isJWT {
				authorization = "Bearer opaque"
			}
			authorizationJSON := gatewayAuthorizationJSON(t, map[string]any{
				"request": map[string]any{"path": tc.path, "headers": map[string]any{"authorization": authorization}},
				"auth":    map[string]any{"identity": tc.identity},
			})
			header := func(name string) any {
				value, sent := resolveSuccessHeader(t, policy, name, authorizationJSON)
				if !sent {
					return notSent
				}
				return value
			}

			assert.Equal(t, tc.wantUsername, header("X-MaaS-Username-Token"))
			assert.Equal(t, tc.wantDisplayName, header("X-MaaS-Display-Name"))
			assert.Equal(t, tc.wantIssuer, header("X-MaaS-Issuer"))

			if tc.path != modelPath {
				return
			}
			rateLimitUser, err := compileAuthorinoCEL(t, nestedStringRequired(t, policy,
				"spec", "defaults", "rules", "response", "success", "filters", "identity", "json", "properties", "userid", "expression")).ResolveFor(authorizationJSON)
			require.NoError(t, err)
			assert.Equal(t, tc.wantUsername, rateLimitUser)
			selection, err := compileAuthorinoCEL(t, nestedStringRequired(t, policy,
				"spec", "defaults", "rules", "metadata", "subscription-info", "http", "body", "expression")).ResolveFor(authorizationJSON)
			require.NoError(t, err)
			body, ok := selection.(map[string]any)
			require.True(t, ok, "request body is %T", selection)
			assert.Equal(t, tc.wantUsername, body["username"])
		})
	}
}

// maas-api takes user name and issuer together for the owner of an API key. A tenant that uses
// the subject sends both with every request for keys, also for a token without aud, which has
// no identity envelope. A tenant that uses the login name sends no issuer.
func TestBuildGatewayAuthPolicySpec_SendsKeyOwner(t *testing.T) {
	const issuer = "https://issuer.example.com/realms/test"
	withoutAudience := map[string]any{"iss": issuer, "sub": "subject-1", "azp": "maas-client", "preferred_username": "alice"}
	withAudience := maps.Clone(withoutAudience)
	withAudience["aud"] = "maas-client"
	policyFor := func(useOIDCSub bool) *unstructured.Unstructured {
		return gatewayAuthPolicySpecTestObject(t, &oidcConfig{IssuerURL: issuer, ClientID: "maas-client", TTL: 300, UseOIDCSub: useOIDCSub})
	}
	subject, loginName := policyFor(true), policyFor(false)

	for _, path := range []string{
		"/maas-api/v1/api-keys",
		"/maas-api/v1/api-keys/search",
		"/maas-api/v1/api-keys/bulk-revoke",
		"/maas-api/v1/api-keys/7d1f6a52-0b0c-4f43-9b52-4e3c7a0f8d11",
		"/v1/api-keys/search",
	} {
		for name, claims := range map[string]map[string]any{"token with aud": withAudience, "token without aud": withoutAudience} {
			t.Run(path+"/"+name, func(t *testing.T) {
				authorizationJSON := gatewayAuthorizationJSON(t, map[string]any{
					"request": map[string]any{"path": path, "headers": map[string]any{"authorization": "Bearer header.payload.signature"}},
					"auth":    map[string]any{"identity": claims},
				})

				username, _ := resolveSuccessHeader(t, subject, "X-MaaS-Username-Token", authorizationJSON)
				assert.Equal(t, "subject-1", username)
				sentIssuer, _ := resolveSuccessHeader(t, subject, "X-MaaS-Issuer", authorizationJSON)
				assert.Equal(t, issuer, sentIssuer)

				username, _ = resolveSuccessHeader(t, loginName, "X-MaaS-Username-Token", authorizationJSON)
				assert.Equal(t, "alice", username)
				_, sent := resolveSuccessHeader(t, loginName, "X-MaaS-Issuer", authorizationJSON)
				assert.False(t, sent, "a login name has no issuer")
			})
		}
	}
}

// A null claim made the group header fail, and Authorino then dropped other headers at random.
func TestBuildGatewayAuthPolicySpec_OIDCNullGroups(t *testing.T) {
	const organizationID = "42c3e46f-2477-44d7-a85b-d3b43f6b31fa"
	policy := gatewayAuthPolicySpecTestObject(t, &oidcConfig{IssuerURL: "https://issuer.example.com", ClientID: "maas-client", TTL: 300})

	for name, organization := range map[string]map[string]any{"without organization": nil, "with organization": {"org_id": organizationID}} {
		t.Run(name, func(t *testing.T) {
			identity := map[string]any{"iss": "https://issuer.example.com", "sub": "subject-1", "groups": nil}
			maps.Copy(identity, organization)
			authorizationJSON := gatewayAuthorizationJSON(t, map[string]any{
				"request": map[string]any{
					"path": "/llm/model-a/v1/chat/completions", "headers": map[string]any{"authorization": "Bearer header.payload.signature"},
				},
				"auth": map[string]any{"identity": identity},
			})

			groups, err := compileAuthorinoCEL(t, nestedStringRequired(t, policy,
				"spec", "defaults", "rules", "response", "success", "filters", "identity", "json", "properties", "groups", "expression")).ResolveFor(authorizationJSON)
			require.NoError(t, err)
			assert.Empty(t, groups)

			// Organization-scoped tokens carry no group header.
			header, sent := resolveSuccessHeader(t, policy, "X-MaaS-Group-Token", authorizationJSON)
			assert.Equal(t, organization == nil, sent)
			if sent {
				assert.Equal(t, `["system:authenticated"]`, header)
			}

			checked, err := authorinocel.NewPredicate(nestedWhenPredicateRequired(t, policy,
				"spec", "defaults", "rules", "authorization", "oidc-groups-safe", "when"))
			require.NoError(t, err)
			met, err := checked.Matches(authorizationJSON)
			require.NoError(t, err)
			assert.Equal(t, organization != nil, met)
		})
	}
}

// resolveSuccessHeader returns the value Authorino sends upstream for a success header of the
// policy. sent is false when the policy has no such header or its condition is not met.
func resolveSuccessHeader(t *testing.T, policy *unstructured.Unstructured, name, authorizationJSON string) (value any, sent bool) {
	t.Helper()
	path := []string{"spec", "defaults", "rules", "response", "success", "headers", name}
	if _, found, err := unstructured.NestedMap(policy.Object, path...); err != nil || !found {
		require.NoError(t, err)
		return nil, false
	}
	when, err := authorinocel.NewPredicate(nestedWhenPredicateRequired(t, policy, append(path, "when")...))
	require.NoError(t, err)
	met, err := when.Matches(authorizationJSON)
	require.NoError(t, err)
	if !met {
		return nil, false
	}
	value, err = compileAuthorinoCEL(t, nestedStringRequired(t, policy, append(path, "plain", "expression")...)).ResolveFor(authorizationJSON)
	require.NoError(t, err)
	return value, true
}

func TestCELExpressions_SupportOIDC(t *testing.T) {
	// Test that CEL expressions include OIDC identity fields
	for name, expression := range map[string]string{
		"celUserID":   celUserID(celTokenLoginName),
		"celUsername": celUsername(celTokenLoginName),
	} {
		assert.Contains(t, expression, "auth.identity.preferred_username", "%s should check for OIDC preferred_username", name)
		assert.Contains(t, expression, "auth.identity.sub", "%s should check for OIDC sub claim", name)
		assert.Contains(t, expression, "auth.identity.user.username", "%s should fall back to K8s user.username", name)
	}
	for name, expression := range map[string]string{
		"celUserID":   celUserID(celTokenSubject),
		"celUsername": celUsername(celTokenSubject),
	} {
		assert.NotContains(t, expression, "preferred_username", "%s should ignore the login name", name)
		assert.Contains(t, expression, "auth.identity.sub", "%s should use the OIDC sub claim", name)
		assert.Contains(t, expression, "auth.identity.user.username", "%s should use K8s user.username", name)
	}

	assert.Contains(t, celGroups, "auth.identity.groups",
		"celGroups should check for OIDC groups claim")
	assert.Contains(t, celGroups, "auth.identity.user.groups",
		"celGroups should fall back to K8s user.groups")
	assert.Contains(t, celTokenGroupsHeaderJSON, "size("+celNonAPIKeyGroups+") > 0",
		"X-MaaS-Group expression should handle empty token groups")
	assert.Contains(t, celTokenGroupsHeaderJSON, `'["system:authenticated"]'`,
		"X-MaaS-Group expression should preserve default subscription access for OIDC tokens with no groups")
	assert.Contains(t, celTokenGroupsHeaderJSON, celNonAPIKeyGroups+`.join('","')`,
		"X-MaaS-Group expression should serialize the same groups used for subscription selection")
	assert.Contains(t, celTokenGroupsHeaderJSON, "auth.identity.groups.all",
		"X-MaaS-Group expression should validate OIDC groups before JSON string construction")
	assert.Contains(t, celTokenGroupsHeaderJSON, safeGroupNamePattern,
		"X-MaaS-Group expression should use the safe group-name pattern")

	// Security: group sources are selected by identity type, never by claim
	// presence, so a JWT carrying a crafted "user" claim cannot reach the
	// TokenReview branch — and both sources are gated on the pattern.
	assert.Contains(t, celTokenGroupsHeaderJSON, "has(auth.identity.iss)",
		"X-MaaS-Group expression must select the group source by identity type (iss), not claim presence")
	assert.Contains(t, celTokenGroupsHeaderJSON, "auth.identity.user.groups.all(g, type(g) == string && g.matches(",
		"X-MaaS-Group expression must validate TokenReview groups before JSON string construction")
	assert.Contains(t, celGroups, "has(auth.identity.iss)",
		"celGroups must select the group source by identity type (iss), not claim presence")
	assert.Contains(t, celGroups, celOIDCGroupsSafe,
		"celGroups must gate JWT groups on the safe group-name pattern")
	assert.Contains(t, celGroups, "auth.identity.user.groups.all(g, type(g) == string && g.matches(",
		"celGroups must validate TokenReview groups before subscription selection")
}

func TestCELExpressions_UserIDVsUsername(t *testing.T) {
	for _, tokenUsername := range []string{celTokenLoginName, celTokenSubject} {
		// Test that celUserID uses userId (UUID for cache keys)
		assert.Contains(t, celUserID(tokenUsername), "auth.metadata.apiKeyValidation.userId",
			"celUserID should use userId for API key cache keys (UUID)")

		// Test that celUsername uses username (service account name for authz)
		assert.Contains(t, celUsername(tokenUsername), "auth.metadata.apiKeyValidation.username",
			"celUsername should use username for API key authorization (service account name)")

		// Verify celUserID does NOT use .username (it should use .userId)
		assert.NotContains(t, celUserID(tokenUsername), "apiKeyValidation.username",
			"celUserID should NOT use username field")

		// Verify celUsername does NOT use .userId (it should use .username)
		assert.NotContains(t, celUsername(tokenUsername), "apiKeyValidation.userId",
			"celUsername should NOT use userId field")
	}
}

func TestCELExpressions_OrderMatters(t *testing.T) {
	// Verify that OIDC checks come before K8s checks
	// This is important because OIDC and K8s identity structures differ

	// For username: should check preferred_username before user.username
	userID := celUserID(celTokenLoginName)
	preferredIdx := findSubstring(userID, "preferred_username")
	userUsernameIdx := findSubstring(userID, "user.username")
	assert.True(t, preferredIdx >= 0, "should check for preferred_username")
	assert.True(t, userUsernameIdx >= 0, "should check for user.username")
	assert.True(t, preferredIdx < userUsernameIdx,
		"should check preferred_username (OIDC) before user.username (K8s)")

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
		IssuerURL:               "https://keycloak.example.com/realms/test",
		ClientID:                "my-maas-client",
		Audience:                "maas-api",
		AccessTokenPurposeClaim: "token_use",
		AccessTokenPurpose:      "access",
		TTL:                     300,
	}
	obj := gatewayAuthPolicySpecTestObject(t, oidc)

	authz := nestedMapRequired(t, obj, "spec", "defaults", "rules", "authorization")

	rule, exists := authz["oidc-client-bound"]
	assert.True(t, exists, "oidc-client-bound rule should be present when OIDC config is provided")

	ruleMap, ok := rule.(map[string]any)
	assert.True(t, ok, "oidc-client-bound should be a map")

	// Issuer, client, audience, and token-purpose checks all have to pass.
	patterns, _, _ := unstructured.NestedSlice(ruleMap, "patternMatching", "patterns")
	assert.Len(t, patterns, 4, "issuer, client, audience, and purpose patterns are required")
	expectPattern(t, patterns[0], "auth.identity.iss", "eq", oidc.IssuerURL)
	expectPattern(t, patterns[1], "auth.identity.azp", "eq", oidc.ClientID)
	audiencePattern, ok := patterns[2].(map[string]any)
	assert.True(t, ok)
	assert.Equal(t,
		`has(auth.identity.aud) && (auth.identity.aud == "maas-api" || "maas-api" in auth.identity.aud)`,
		audiencePattern["predicate"],
	)
	expectPattern(t, patterns[3], "auth.identity.token_use", "eq", oidc.AccessTokenPurpose)

	// TokenReview identities have no top-level iss claim and remain on their path.
	whenSlice, _, _ := unstructured.NestedSlice(ruleMap, "when")
	assert.Len(t, whenSlice, 1, "should have exactly one when predicate")
	whenMap, ok := whenSlice[0].(map[string]any)
	assert.True(t, ok)
	predicate, _ := whenMap["predicate"].(string)
	assert.Contains(t, predicate, "has(auth.identity.iss)",
		"when predicate must select external OIDC identities")
	assert.Contains(t, predicate, `Bearer [^.]+\\.[^.]+\\.[^.]+`,
		"when predicate should match only JWT-shaped Bearer tokens")
}

func TestBuildGatewayAuthPolicySpec_DeniesNewClientIdentityHeaders(t *testing.T) {
	obj := gatewayAuthPolicySpecTestObject(t, nil)
	rule := nestedMapRequired(t, obj, "spec", "defaults", "rules", "authorization", "deny-client-identity-headers")
	patterns, found, err := unstructured.NestedSlice(rule, "patternMatching", "patterns")
	assert.NoError(t, err)
	assert.True(t, found)

	predicates := make(map[string]bool)
	for _, pattern := range patterns {
		patternMap, ok := pattern.(map[string]any)
		assert.True(t, ok)
		predicate, _ := patternMap["predicate"].(string)
		predicates[predicate] = true
	}
	assert.True(t, predicates[`!("x-maas-identity" in request.headers)`])
	assert.True(t, predicates[`!("x-maas-admin-scope" in request.headers)`])
}

func expectPattern(t *testing.T, pattern any, selector, operator, value string) {
	t.Helper()
	patternMap, ok := pattern.(map[string]any)
	assert.True(t, ok, "pattern should be a map")
	assert.Equal(t, selector, patternMap["selector"])
	assert.Equal(t, operator, patternMap["operator"])
	assert.Equal(t, value, patternMap["value"])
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
