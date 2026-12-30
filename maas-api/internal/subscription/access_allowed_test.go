package subscription_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/authpolicy"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
)

// selectAnswer holds the fields of an answer that decide about access.
type selectAnswer struct {
	allowed bool
	err     string
}

func createAccessPolicy(name, user string, modelNames ...string) *unstructured.Unstructured {
	modelRefs := make([]any, len(modelNames))
	for i, modelName := range modelNames {
		modelRefs[i] = map[string]any{"name": modelName, "namespace": "llm"}
	}
	policy := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"subjects":  map[string]any{"users": []any{user}},
			"modelRefs": modelRefs,
		},
	}}
	policy.SetName(name)
	return policy
}

// createOwnedSubscription creates a subscription of the group name+"-users" with the Ready
// condition that the phase stands for: main reads the condition and 3.5 the phase.
func createOwnedSubscription(t *testing.T, name, phase, readyStatus, readyReason string, modelNames ...string) *unstructured.Unstructured {
	t.Helper()
	modelRefs := make([]map[string]any, len(modelNames))
	for i, modelName := range modelNames {
		modelRefs[i] = map[string]any{"name": modelName, "namespace": "llm"}
	}
	sub := createSubscriptionWithModelRefs(name, []string{name + "-users"}, modelRefs)
	status := map[string]any{
		"phase":      phase,
		"conditions": []any{map[string]any{"type": "Ready", "status": readyStatus, "reason": readyReason}},
	}
	if err := unstructured.SetNestedMap(sub.Object, status, "status"); err != nil {
		t.Fatalf("set status of %s: %v", name, err)
	}
	return sub
}

// The gateway policy of 3.6 takes accessAllowed and selectedGuardrailChecks from the maas-api of
// 3.5 until an upgrade has replaced it. The field main has the answers of main (4bff86bab) for the
// same objects. This release may refuse what main allows, never the other way around.
func TestHandler_SelectSubscription_AccessAllowed(t *testing.T) {
	now := &metav1.Time{Time: time.Now()}
	deletedSub := createOwnedSubscription(t, "deleted", phaseActive, "True", "", "granted")
	deletedSub.SetDeletionTimestamp(now)
	deletedPolicy := createAccessPolicy("deleted", "alice", "granted-by-deleted-policy")
	deletedPolicy.SetDeletionTimestamp(now)

	aliased := func(name, alias string) *unstructured.Unstructured {
		ref := createMaaSModelRef(name, "llm", "LLMInferenceService")
		if err := unstructured.SetNestedField(ref.Object, alias, "status", "resolvedModelAlias"); err != nil {
			t.Fatalf("set alias of %s: %v", name, err)
		}
		return ref
	}
	modelRefs := &fakeModelLister{items: []*unstructured.Unstructured{
		aliased("granted", "publishers/llm/models/granted"),
		aliased("not-granted", "publishers/llm/models/not-granted"),
		aliased("shared-not-granted", "shared"),
		aliased("shared-granted", "shared"),
		// The alias of a granted model is the name of one that isn't granted.
		aliased("exact", "publishers/llm/models/exact"),
		aliased("takes-exact", "exact"),
	}}
	subscriptions := &fakeLister{subscriptions: []*unstructured.Unstructured{
		createOwnedSubscription(t, "gold", phaseActive, "True", "",
			"granted", "not-granted", "granted-by-deleted-policy", "shared-not-granted", "shared-granted", "exact", "takes-exact"),
		createOwnedSubscription(t, "silver", phaseActive, "True", "", "granted"),
		createOwnedSubscription(t, "degraded", "Degraded", "False", "PartialFailure", "granted"),
		createOwnedSubscription(t, "failed", "Failed", "False", "ReconcileFailed", "granted"),
		deletedSub,
	}}
	policies := &fakeLister{subscriptions: []*unstructured.Unstructured{
		createAccessPolicy("policy", "alice", "granted", "shared-granted", "takes-exact"),
		deletedPolicy,
	}}
	failing := &fakeLister{err: errors.New("cache is not synced")}

	gold := func(model string) string {
		return `{"username":"alice","groups":["gold-users"],"requestedSubscription":"gold","requestedModel":"` + model + `"}`
	}
	const (
		allowed = true
		denied  = false
	)
	tests := []struct {
		name          string
		request       string
		subscriptions *fakeLister
		policies      *fakeLister
		main          selectAnswer
		want          selectAnswer
	}{
		{name: "granted model", request: gold("llm/granted"), main: selectAnswer{allowed, ""}, want: selectAnswer{allowed, ""}},
		{name: "alias of a granted model", request: gold("publishers/llm/models/granted"), main: selectAnswer{allowed, ""}, want: selectAnswer{allowed, ""}},
		{
			name: "namespace/name of the subscription", main: selectAnswer{allowed, ""}, want: selectAnswer{allowed, ""},
			request: `{"username":"alice","groups":["gold-users"],"requestedSubscription":"test-ns/gold","requestedModel":"llm/granted"}`,
		},
		{name: "model without a policy", request: gold("llm/not-granted"), main: selectAnswer{denied, "access_denied"}, want: selectAnswer{denied, ""}},
		{name: "alias of a model without a policy", request: gold("publishers/llm/models/not-granted"), main: selectAnswer{denied, "access_denied"}, want: selectAnswer{denied, ""}},
		{name: "policy that is being deleted", request: gold("llm/granted-by-deleted-policy"), main: selectAnswer{denied, "access_denied"}, want: selectAnswer{denied, ""}},
		{name: "shared alias, one model granted", request: gold("shared"), main: selectAnswer{allowed, ""}, want: selectAnswer{allowed, ""}},
		{name: "shared alias as a pair", request: gold("llm/shared"), main: selectAnswer{allowed, ""}, want: selectAnswer{denied, "model_not_in_subscription"}},
		{name: "name that is the alias of a granted model", request: gold("llm/exact"), main: selectAnswer{denied, "access_denied"}, want: selectAnswer{denied, ""}},
		{name: "model that isn't in the subscription", request: gold("llm/other"), main: selectAnswer{denied, "access_denied"}, want: selectAnswer{denied, "model_not_in_subscription"}},
		{name: "no model", request: gold(""), main: selectAnswer{allowed, ""}, want: selectAnswer{allowed, ""}},
		{
			name: "user name that differs by a space", main: selectAnswer{denied, "access_denied"}, want: selectAnswer{denied, ""},
			request: `{"username":"alice ","groups":["gold-users"],"requestedSubscription":"gold","requestedModel":"llm/granted"}`,
		},
		{
			name: "subscription of another group", main: selectAnswer{denied, "access_denied"}, want: selectAnswer{denied, "access_denied"},
			request: `{"username":"alice","groups":["gold-users"],"requestedSubscription":"silver","requestedModel":"llm/granted"}`,
		},
		{
			name: "unknown subscription", main: selectAnswer{denied, "not_found"}, want: selectAnswer{denied, "not_found"},
			request: `{"username":"alice","groups":["gold-users"],"requestedSubscription":"bronze","requestedModel":"llm/granted"}`,
		},
		{
			name: "subscription that is being deleted", main: selectAnswer{denied, "not_found"}, want: selectAnswer{denied, ""},
			request: `{"username":"alice","groups":["deleted-users"],"requestedSubscription":"deleted","requestedModel":"llm/granted"}`,
		},
		{
			name: "degraded subscription", main: selectAnswer{allowed, ""}, want: selectAnswer{allowed, ""},
			request: `{"username":"alice","groups":["degraded-users"],"requestedSubscription":"degraded","requestedModel":"llm/granted"}`,
		},
		{
			name: "failed subscription", main: selectAnswer{denied, "model_unhealthy"}, want: selectAnswer{denied, "model_unhealthy"},
			request: `{"username":"alice","groups":["failed-users"],"requestedSubscription":"failed","requestedModel":"llm/granted"}`,
		},
		{
			name: "only subscription", main: selectAnswer{allowed, ""}, want: selectAnswer{allowed, ""},
			request: `{"username":"alice","groups":["silver-users"],"requestedModel":"llm/granted"}`,
		},
		{
			name: "no subscription", main: selectAnswer{denied, "not_found"}, want: selectAnswer{denied, "not_found"},
			request: `{"username":"alice","groups":["bronze-users"],"requestedModel":"llm/granted"}`,
		},
		{
			name: "several subscriptions", main: selectAnswer{denied, "multiple_subscriptions"}, want: selectAnswer{denied, "multiple_subscriptions"},
			request: `{"username":"alice","groups":["gold-users","silver-users"],"requestedModel":"llm/granted"}`,
		},
		{name: "no user", request: `{"groups":["gold-users"]}`, main: selectAnswer{denied, "bad_request"}, want: selectAnswer{denied, "bad_request"}},
		{name: "no JSON", request: `{`, main: selectAnswer{denied, "bad_request"}, want: selectAnswer{denied, "bad_request"}},
		{
			name: "policies can't be read", request: gold("llm/granted"), policies: failing,
			main: selectAnswer{denied, "internal_error"}, want: selectAnswer{denied, ""},
		},
		{
			name: "subscriptions can't be read", request: gold("llm/granted"), subscriptions: failing,
			main: selectAnswer{denied, "internal_error"}, want: selectAnswer{denied, "internal_error"},
		},
	}

	gin.SetMode(gin.TestMode)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.subscriptions == nil {
				tt.subscriptions = subscriptions
			}
			if tt.policies == nil {
				tt.policies = policies
			}
			log := logger.New(false)
			selector := subscription.NewSelector(log, tt.subscriptions, modelRefs, authpolicy.NewChecker(log, tt.policies))
			router := gin.New()
			router.POST("/select", subscription.NewHandler(log, selector).SelectSubscription)
			w := httptest.NewRecorder()

			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/select", strings.NewReader(tt.request)))

			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("answer %q: %v", w.Body, err)
			}
			accessAllowed, ok := body["accessAllowed"].(bool)
			if !ok {
				t.Fatalf("answer has no accessAllowed: %s", w.Body)
			}
			errorCode, _ := body["error"].(string)
			if got := (selectAnswer{accessAllowed, errorCode}); got != tt.want {
				t.Errorf("answer = %+v, want %+v: %s", got, tt.want, w.Body)
			}
			if accessAllowed && !tt.main.allowed {
				t.Errorf("allowed, but main denies: %s", w.Body)
			}

			selectedChecks, found := body["selectedGuardrailChecks"]
			if errorCode != "" {
				if found {
					t.Errorf("error answer has selectedGuardrailChecks: %s", w.Body)
				}
				return
			}
			// The policy of 3.6 denies when the field is missing or null, or names a check it doesn't know.
			if checks, ok := selectedChecks.(map[string]any); !ok || len(checks) != 0 {
				t.Errorf("selectedGuardrailChecks isn't an empty map: %s", w.Body)
			}
		})
	}
}
