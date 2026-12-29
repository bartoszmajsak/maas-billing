package subscription_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/authpolicy"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/subscription"
)

// aliasedModelRef builds a MaaSModelRef with the given status.resolvedModelAlias.
func aliasedModelRef(t *testing.T, name, namespace, kind, alias string) *unstructured.Unstructured {
	t.Helper()
	ref := createMaaSModelRef(name, namespace, kind)
	require.NoError(t, unstructured.SetNestedField(ref.Object, alias, "status", "resolvedModelAlias"))
	return ref
}

func TestSelect_BodyRoutedModel(t *testing.T) {
	sub := createSubscriptionWithModelRefs("sub1", []string{"g1"}, []map[string]any{
		{"name": "renamed-ref", "namespace": "llm"},
		{"name": "no-alias", "namespace": "llm"},
		{"name": "qwen", "namespace": "llm"},
		{"name": "orphan", "namespace": "llm"}, // no MaaSModelRef
	})
	models := &fakeModelLister{items: []*unstructured.Unstructured{
		aliasedModelRef(t, "renamed-ref", "llm", "ExternalModel", "gpt-renamed"),
		aliasedModelRef(t, "no-alias", "llm", "ExternalModel", ""),
		aliasedModelRef(t, "qwen", "llm", "LLMInferenceService", "Qwen/Qwen3-0.6B"),
	}}
	authorized := map[authpolicy.ModelKey]bool{}
	for _, name := range []string{"renamed-ref", "no-alias", "qwen", "orphan"} {
		authorized[authpolicy.ModelKey{Namespace: "llm", Name: name}] = true
	}
	selector := subscription.NewSelector(logger.New(false), &fakeLister{subscriptions: []*unstructured.Unstructured{sub}}, models,
		&fakeAccessChecker{authorized: authorized})

	for requestedModel, want := range map[string]*string{
		"llm/renamed-ref": new("gpt-renamed"),
		"gpt-renamed":     new("gpt-renamed"),
		"llm/no-alias":    new(""), // unknown alias: present but empty
		"llm/orphan":      new(""), // unknown kind: present but empty
		"llm/qwen":        nil,     // LLMInferenceService: routed by path
		"":                nil,
	} {
		for _, requestedSubscription := range []string{"sub1", ""} {
			response, err := selector.Select([]string{"g1"}, "", requestedSubscription, requestedModel)
			require.NoError(t, err)
			require.True(t, response.AccessAllowed)
			assert.Equal(t, want, response.BodyRoutedModel, "model %q, subscription %q", requestedModel, requestedSubscription)
		}
	}

	// Absent (nil) lets the gateway check pass; empty must be sent so it fails.
	omitted, err := json.Marshal(subscription.SelectResponse{})
	require.NoError(t, err)
	assert.NotContains(t, string(omitted), "bodyRoutedModel")
	empty, err := json.Marshal(subscription.SelectResponse{BodyRoutedModel: new("")})
	require.NoError(t, err)
	assert.Contains(t, string(empty), `"bodyRoutedModel":""`)
}
