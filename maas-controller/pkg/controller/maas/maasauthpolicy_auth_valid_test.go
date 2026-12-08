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
	"encoding/json"
	"testing"

	authorinocel "github.com/kuadrant/authorino/pkg/expressions/cel"
	authorinojson "github.com/kuadrant/authorino/pkg/json"
	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/rego"
	authv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestGatewayAuthValidRule runs the generated auth-valid rule on the input Authorino gives it.
// Authorino leaves apiKeyValidation out when the call to maas-api fails, so a failed key and a
// token differ only in their identity. The cases take key identities from the generated
// authentication rules, and token identities from the types Authorino stores.
func TestGatewayAuthValidRule(t *testing.T) {
	r := &MaaSAuthPolicyReconciler{
		InfraNamespace:   "maas-system",
		GatewayName:      "maas-default-gateway",
		GatewayNamespace: "gateway-ns",
		ClusterAudience:  "https://kubernetes.default.svc",
		MetadataCacheTTL: 60,
		AuthzCacheTTL:    60,
	}
	oidc := &oidcConfig{IssuerURL: "https://issuer.example.com", ClientID: "maas-client", TTL: 300}
	spec := r.buildGatewayAuthPolicySpec(oidc, true, "", "models-as-a-service", "test-gateway-ns", "test-gateway", nil)
	obj := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}

	rule := nestedMapRequired(t, obj, "spec", "defaults", "rules", "authorization", "auth-valid")
	if when, found := rule["when"]; found {
		t.Fatalf("auth-valid must run on every path, got when: %v", when)
	}
	authValid := compileGatewayRego(t, nestedStringRequired(t, obj, "spec", "defaults", "rules", "authorization", "auth-valid", "opa", "rego"))

	keyCases := []struct {
		name string
		// validation is maas-api's reply. Nil means the call failed.
		validation  map[string]any
		wantAllowed bool
	}{
		{name: "failed validation"},
		{name: "validation error reply", validation: map[string]any{"error": "service unavailable"}},
		{name: "invalid key", validation: map[string]any{"valid": false, "reason": "key not found"}},
		{name: "expired key", validation: map[string]any{"valid": true, "expiresAt": "2020-01-01T00:00:00Z"}},
		{name: "valid key", validation: map[string]any{"valid": true}, wantAllowed: true},
		{name: "valid key that expires later", validation: map[string]any{"valid": true, "expiresAt": "2099-01-01T00:00:00Z"}, wantAllowed: true},
	}
	for header, identity := range apiKeyIdentities(t, obj) {
		for _, tc := range keyCases {
			t.Run(header+" "+tc.name, func(t *testing.T) {
				// given
				auth := map[string]any{"identity": identity}
				if tc.validation != nil {
					auth["metadata"] = map[string]any{"apiKeyValidation": tc.validation}
				}

				// when
				allowed := gatewayRegoAllows(t, authValid, auth)

				// then
				if allowed != tc.wantAllowed {
					t.Errorf("allowed = %v, want %v", allowed, tc.wantAllowed)
				}
			})
		}
	}

	tokenCases := []struct {
		name        string
		identity    any
		wantAllowed bool
	}{
		{
			name: "Kubernetes token",
			identity: authv1.TokenReviewStatus{
				Authenticated: true,
				User:          authv1.UserInfo{Username: "system:serviceaccount:ns:sa", Groups: []string{"system:authenticated"}},
			},
			wantAllowed: true,
		},
		{
			name:        "OIDC token",
			identity:    map[string]any{"iss": "https://issuer.example.com", "sub": "subject-1", "groups": []any{"users"}},
			wantAllowed: true,
		},
		{name: "missing identity"},
	}
	for _, tc := range tokenCases {
		t.Run(tc.name, func(t *testing.T) {
			// given
			auth := map[string]any{"identity": tc.identity}

			// when
			allowed := gatewayRegoAllows(t, authValid, auth)

			// then
			if allowed != tc.wantAllowed {
				t.Errorf("allowed = %v, want %v", allowed, tc.wantAllowed)
			}
		})
	}
}

// apiKeyIdentities resolves the generated API-key authentication rules, by the header that
// carries the key. The gateway must validate each identity, since auth-valid denies a key
// without a validation result.
func apiKeyIdentities(t *testing.T, obj *unstructured.Unstructured) map[string]any {
	t.Helper()
	authentication := []string{"spec", "defaults", "rules", "authentication"}
	bearerRequest := gatewayAuthorizationJSON(t, map[string]any{
		"request": map[string]any{"headers": map[string]any{"authorization": "Bearer sk-oai-test"}},
	})
	bearer, err := (&authorinojson.JSONValue{
		Pattern: nestedStringRequired(t, obj, append(authentication, "api-keys", "plain", "selector")...),
	}).ResolveFor(bearerRequest)
	if err != nil {
		t.Fatalf("resolve api-keys identity: %v", err)
	}
	xAPIKeyRequest := gatewayAuthorizationJSON(t, map[string]any{
		"request": map[string]any{"headers": map[string]any{"x-api-key": "sk-oai-test"}},
	})
	xAPIKey, err := compileAuthorinoCEL(t,
		nestedStringRequired(t, obj, append(authentication, "api-keys-x-api-key", "plain", "expression")...),
	).ResolveFor(xAPIKeyRequest)
	if err != nil {
		t.Fatalf("resolve api-keys-x-api-key identity: %v", err)
	}

	identities := map[string]any{"authorization": bearer, "x-api-key": xAPIKey}
	validates, err := authorinocel.NewPredicate(nestedWhenPredicateRequired(t, obj, "spec", "defaults", "rules", "metadata", "apiKeyValidation", "when"))
	if err != nil {
		t.Fatalf("compile apiKeyValidation when: %v", err)
	}
	for header, identity := range identities {
		validated, err := validates.Matches(gatewayAuthorizationJSON(t, map[string]any{"auth": map[string]any{"identity": identity}}))
		if err != nil || !validated {
			t.Fatalf("key from %s with identity %#v is not validated: err=%v", header, identity, err)
		}
	}
	return identities
}

// compileGatewayRego prepares a generated rule as Authorino does: in Rego v0 syntax, with allow
// false by default.
// https://github.com/Kuadrant/authorino/blob/v0.26.4/pkg/evaluators/authorization/opa.go
func compileGatewayRego(t *testing.T, rule string) rego.PreparedEvalQuery {
	t.Helper()
	query, err := rego.New(
		rego.SetRegoVersion(ast.RegoV0),
		rego.Module("rule.rego", "package gateway\ndefault allow = false\n"+rule),
		rego.Query("data.gateway.allow"),
	).PrepareForEval(t.Context())
	if err != nil {
		t.Fatalf("compile rego: %v", err)
	}
	return query
}

func gatewayRegoAllows(t *testing.T, query rego.PreparedEvalQuery, auth map[string]any) bool {
	t.Helper()
	var input map[string]any
	if err := json.Unmarshal([]byte(gatewayAuthorizationJSON(t, map[string]any{"auth": auth})), &input); err != nil {
		t.Fatalf("decode authorization JSON: %v", err)
	}
	results, err := query.Eval(t.Context(), rego.EvalInput(input))
	if err != nil {
		t.Fatalf("evaluate rego: %v", err)
	}
	return results.Allowed()
}
