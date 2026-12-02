package tenantreconcile

import (
	"context"
	"errors"
	"path/filepath"
	goruntime "runtime"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

const testPreProcessingYAML = `apiVersion: llm-d.ai/v1alpha1
kind: PayloadProcessorConfig
plugins:
- type: model-provider-resolver
profiles:
- name: default
  plugins:
    request:
    - pluginRef: model-provider-resolver
`

const requestOnlyProcessingYAML = `apiVersion: llm-d.ai/v1alpha1
kind: PayloadProcessorConfig
plugins:
- type: model-provider-resolver
- type: api-translation
profiles:
- name: default
  plugins:
    request:
    - pluginRef: model-provider-resolver
    - pluginRef: api-translation
    response: []
`

const responseAPITranslationProcessingYAML = `apiVersion: llm-d.ai/v1alpha1
kind: PayloadProcessorConfig
plugins:
- type: model-provider-resolver
- type: api-translation
profiles:
- name: default
  plugins:
    request:
    - pluginRef: model-provider-resolver
    - pluginRef: api-translation
    response:
    - pluginRef: api-translation
`

const externalMeteringStreamingProcessingYAML = `apiVersion: llm-d.ai/v1alpha1
kind: PayloadProcessorConfig
plugins:
- type: external-metering-streaming
profiles:
- name: default
  plugins:
    request: []
    response:
    - pluginRef: external-metering-streaming
`

const secondProfileResponseProcessingYAML = `apiVersion: llm-d.ai/v1alpha1
kind: PayloadProcessorConfig
plugins:
- type: model-provider-resolver
- type: api-translation
profiles:
- name: default
  plugins:
    request:
    - pluginRef: model-provider-resolver
    response: []
- name: anthropic
  plugins:
    request:
    - pluginRef: api-translation
    response:
    - pluginRef: api-translation
`

const postProcessingYAML = `apiVersion: llm-d.ai/v1alpha1
kind: PayloadProcessorConfig
plugins:
- type: model-provider-resolver
- type: external-metering
profiles:
- name: default
  plugins:
    request:
    - pluginRef: model-provider-resolver
    response: []
postProcessing:
  plugins:
  - pluginRef: external-metering
`

const profilePickerYAML = `apiVersion: llm-d.ai/v1alpha1
kind: PayloadProcessorConfig
plugins:
- type: model-provider-resolver
profilePicker:
  pluginRef: single-profile-picker
profiles:
- name: default
  plugins:
    request:
    - pluginRef: model-provider-resolver
    response: []
`

func TestIPPResponseProcessingNeeded(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "request plugins only", raw: requestOnlyProcessingYAML, want: false},
		{name: "response api-translation", raw: responseAPITranslationProcessingYAML, want: true},
		{name: "response chunk processor", raw: externalMeteringStreamingProcessingYAML, want: true},
		{name: "one of two profiles has a response plugin", raw: secondProfileResponseProcessingYAML, want: true},
		{name: "postProcessing runs on every response", raw: postProcessingYAML, want: true},
		{name: "field the parser does not model", raw: profilePickerYAML, want: true},
		{name: "invalid YAML", raw: "profiles: [", want: true},
		{name: "no profiles", raw: "apiVersion: llm-d.ai/v1alpha1\nkind: PayloadProcessorConfig\n", want: true},
		{name: "empty", raw: "", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := ippResponseProcessingNeeded(tt.raw)
			assert.Equal(t, tt.want, got, reason)
			assert.NotEmpty(t, reason)
		})
	}
}

func TestIPPResponseProcessingNeededForRenderedDefault(t *testing.T) {
	raw, found, err := renderedIPPProcessingConfig(renderOverlayResources(t, "tenant-ns"))
	require.NoError(t, err)
	require.True(t, found, "rendered plugins ConfigMap has no %s", ippProcessingConfigKey)

	needed, reason := ippResponseProcessingNeeded(raw)
	assert.False(t, needed, "the shipped profile should take ipp off the response path: %s", reason)
}

func TestResolveIPPResponseOff(t *testing.T) {
	const (
		gatewayNS = "openshift-ingress"
		cfgUID    = types.UID("cfg-uid")
	)
	params := PlatformParams{GatewayNamespace: gatewayNS}
	rendered := []unstructured.Unstructured{*renderedPluginsConfigMap(requestOnlyProcessingYAML)}

	liveConfigMap := func(processing string, annotations map[string]string, owners ...metav1.OwnerReference) *corev1.ConfigMap {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:            PayloadProcessingPluginsConfigMapForTenant(""),
				Namespace:       gatewayNS,
				Annotations:     annotations,
				OwnerReferences: owners,
			},
			Data: map[string]string{"custom-pre-processing-ipp-config.yaml": testPreProcessingYAML},
		}
		if processing != "" {
			cm.Data[ippProcessingConfigKey] = processing
		}
		return cm
	}
	unmanaged := map[string]string{AnnotationManaged: "false"}

	tests := []struct {
		name     string
		live     *corev1.ConfigMap
		rendered []unstructured.Unstructured
		wantOff  bool
	}{
		{
			name:     "unmanaged live default",
			live:     liveConfigMap(requestOnlyProcessingYAML, unmanaged),
			rendered: rendered,
			wantOff:  true,
		},
		{
			name:     "unmanaged live response plugin wins over the rendered default",
			live:     liveConfigMap(responseAPITranslationProcessingYAML, unmanaged),
			rendered: rendered,
			wantOff:  false,
		},
		{
			name: "live controlled by another owner",
			live: liveConfigMap(responseAPITranslationProcessingYAML, nil, metav1.OwnerReference{
				APIVersion: "v1", Kind: "ConfigMap", Name: "other", UID: "other-uid", Controller: ptr.To(true),
			}),
			rendered: rendered,
			wantOff:  false,
		},
		{
			name:     "managed live is replaced by the rendered default",
			live:     liveConfigMap(responseAPITranslationProcessingYAML, map[string]string{AnnotationManaged: "true"}),
			rendered: rendered,
			wantOff:  true,
		},
		{
			name:     "no live ConfigMap uses the rendered default",
			rendered: rendered,
			wantOff:  true,
		},
		{
			name:     "unmanaged live without the IPP config",
			live:     liveConfigMap("", unmanaged),
			rendered: rendered,
			wantOff:  false,
		},
		{
			name:    "nothing rendered",
			wantOff: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder()
			if tt.live != nil {
				builder = builder.WithObjects(tt.live)
			}
			off, reason, err := resolveIPPResponseOff(t.Context(), builder.Build(), tt.rendered, params, cfgUID)
			require.NoError(t, err)
			assert.Equal(t, tt.wantOff, off, reason)
		})
	}

	t.Run("read error", func(t *testing.T) {
		reader := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("connection refused")
			},
		}).Build()
		_, _, err := resolveIPPResponseOff(t.Context(), reader, rendered, params, cfgUID)
		require.Error(t, err)
	})
}

func TestPatchPayloadProcessingEnvoyFilterIPPResponseModes(t *testing.T) {
	ippPre := map[string]any{
		"request_header_mode":  "SEND",
		"response_header_mode": "SKIP",
		"request_body_mode":    "FULL_DUPLEX_STREAMED",
		"response_body_mode":   "NONE",
		"request_trailer_mode": "SEND",
	}
	tests := []struct {
		name        string
		responseOff bool
		wantIPPMode map[string]any
	}{
		{
			name: "response on",
			wantIPPMode: map[string]any{
				"request_header_mode":   "SEND",
				"response_header_mode":  "SEND",
				"request_body_mode":     "FULL_DUPLEX_STREAMED",
				"response_body_mode":    "FULL_DUPLEX_STREAMED",
				"request_trailer_mode":  "SEND",
				"response_trailer_mode": "SEND",
			},
		},
		{
			name:        "response off",
			responseOff: true,
			wantIPPMode: map[string]any{
				"request_header_mode":   "SEND",
				"response_header_mode":  "SKIP",
				"request_body_mode":     "FULL_DUPLEX_STREAMED",
				"response_body_mode":    "NONE",
				"request_trailer_mode":  "SEND",
				"response_trailer_mode": "SKIP",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ef := requireResource(t, renderOverlayResources(t, "tenant-ns"), GVKEnvoyFilter, PayloadProcessingEnvoyFilterName(""))
			params := PlatformParams{
				GatewayNamespace: "gateway-ns",
				GatewayName:      "custom-gateway",
				AppNamespace:     "tenant-ns",
				IPPResponseOff:   tt.responseOff,
			}
			require.NoError(t, patchPayloadProcessingEnvoyFilter(logr.Discard(), ef, params))

			modes := extProcModesByFilter(t, ef)
			require.Len(t, modes[ippFilterName], 2, "WasmPlugin and RHCL wasm anchors")
			for _, mode := range modes[ippFilterName] {
				assert.Equal(t, tt.wantIPPMode, mode)
			}
			require.Len(t, modes["envoy.filters.http.ext_proc.ipp-pre"], 2)
			for _, mode := range modes["envoy.filters.http.ext_proc.ipp-pre"] {
				assert.Equal(t, ippPre, mode)
			}
		})
	}
}

func TestDisableIPPResponseProcessingRequiresAnIPPInsert(t *testing.T) {
	patches := []any{map[string]any{"patch": map[string]any{"value": map[string]any{"name": "envoy.filters.http.ext_proc.ipp-pre"}}}}
	require.Error(t, disableIPPResponseProcessing(patches))
}

func TestRunPlatformRendersIPPResponseModesFromPluginsConfigMap(t *testing.T) {
	const (
		tenantNs = "models-as-a-service"
		appNs    = "redhat-ods-applications"
		gwNS     = "openshift-ingress"
		gwName   = "maas-default-gateway"
	)
	tests := []struct {
		name         string
		live         *corev1.ConfigMap
		wantHeader   string
		wantBody     string
		wantTrailers string
	}{
		{
			name:         "first install renders the product default",
			wantHeader:   "SKIP",
			wantBody:     "NONE",
			wantTrailers: "SKIP",
		},
		{
			name: "edited profile with a response plugin",
			live: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:        PayloadProcessingPluginsConfigMapForTenant(""),
					Namespace:   gwNS,
					Annotations: map[string]string{AnnotationManaged: "false"},
				},
				Data: map[string]string{
					"custom-pre-processing-ipp-config.yaml": testPreProcessingYAML,
					ippProcessingConfigKey:                  responseAPITranslationProcessingYAML,
				},
			},
			wantHeader:   "SEND",
			wantBody:     "FULL_DUPLEX_STREAMED",
			wantTrailers: "SEND",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			utilruntime.Must(clientgoscheme.AddToScheme(scheme))
			utilruntime.Must(maasv1alpha1.AddToScheme(scheme))
			utilruntime.Must(gwapiv1.Install(scheme))
			tenant := &maasv1alpha1.MaasTenantConfig{
				ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNs},
			}
			mcfg := &maasv1alpha1.Config{
				ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
			}
			gateway := &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gwName, Namespace: gwNS}}
			seed := []client.Object{mcfg, gateway, tenant, readyMaaSAPIDeploymentFor(t, appNs, tenant)}
			if tt.live != nil {
				seed = append(seed, tt.live)
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).
				WithTypeConverters(managedfields.NewDeducedTypeConverter()).
				WithObjects(seed...).Build()

			result, err := RunPlatform(t.Context(), logr.Discard(), cl, scheme, tenant,
				PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: gwNS, Name: gwName}},
				overlayManifestPath(t), appNs, "controller-ns", "https://kubernetes.default.svc", mcfg)
			require.NoError(t, err)

			tenantID, err := TenantIdentifierFor(tenant)
			require.NoError(t, err)
			require.NotNil(t, result.IPPEnvoyFilter)
			assert.Equal(t, types.NamespacedName{Namespace: gwNS, Name: PayloadProcessingEnvoyFilterName(tenantID)}, result.IPPEnvoyFilter.Name)
			assert.False(t, result.IPPEnvoyFilter.Unmanaged)
			assert.Equal(t, tt.wantHeader == "SKIP", result.IPPEnvoyFilter.ResponseOff)
			assert.NotEmpty(t, result.IPPEnvoyFilter.Reason)
			ef := &unstructured.Unstructured{}
			ef.SetGroupVersionKind(GVKEnvoyFilter)
			require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Namespace: gwNS, Name: PayloadProcessingEnvoyFilterName(tenantID)}, ef))
			modes := extProcModesByFilter(t, ef)[ippFilterName]
			require.NotEmpty(t, modes)
			for _, mode := range modes {
				assert.Equal(t, tt.wantHeader, mode["response_header_mode"])
				assert.Equal(t, tt.wantBody, mode["response_body_mode"])
				assert.Equal(t, tt.wantTrailers, mode["response_trailer_mode"])
			}
		})
	}
}

func overlayManifestPath(t *testing.T) string {
	t.Helper()
	_, currentFile, _, ok := goruntime.Caller(0)
	require.True(t, ok)
	return filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", "..", "..", "..", "maas-api", "deploy", "overlays", "odh"))
}

func readyMaaSAPIDeploymentFor(t *testing.T, namespace string, tenant client.Object) *appsv1.Deployment {
	t.Helper()
	tenantID, err := TenantIdentifierFor(tenant)
	require.NoError(t, err)
	replicas := int32(1)
	name := MaaSAPIDeploymentName(tenantID)
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Generation: 1},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "maas-api", Image: "test"}}},
			},
		},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 1, UpdatedReplicas: 1, AvailableReplicas: 1, ReadyReplicas: 1, Replicas: 1,
		},
	}
}

// extProcModesByFilter returns the processing_mode of every ext_proc insert in the
// EnvoyFilter, keyed by filter name.
func extProcModesByFilter(t *testing.T, ef *unstructured.Unstructured) map[string][]map[string]any {
	t.Helper()
	configPatches, found, err := unstructured.NestedSlice(ef.Object, "spec", "configPatches")
	require.NoError(t, err)
	require.True(t, found)
	modes := map[string][]map[string]any{}
	for _, p := range configPatches {
		patch, ok := p.(map[string]any)
		require.True(t, ok)
		name, _, _ := unstructured.NestedString(patch, "patch", "value", "name")
		mode, found, err := unstructured.NestedMap(patch, "patch", "value", "typed_config", "processing_mode")
		require.NoError(t, err)
		if name == "" || !found {
			continue
		}
		modes[name] = append(modes[name], mode)
	}
	return modes
}

func renderedPluginsConfigMap(processing string) *unstructured.Unstructured {
	cm := &unstructured.Unstructured{}
	cm.SetGroupVersionKind(GVKConfigMap)
	cm.SetName(PayloadProcessingPluginsConfigMapName)
	cm.SetNamespace("openshift-ingress")
	_ = unstructured.SetNestedStringMap(cm.Object, map[string]string{
		"custom-pre-processing-ipp-config.yaml": testPreProcessingYAML,
		ippProcessingConfigKey:                  processing,
	}, "data")
	return cm
}

func TestRunPlatformLeavesUnmanagedIPPEnvoyFilter(t *testing.T) {
	const (
		tenantNs = "models-as-a-service"
		appNs    = "redhat-ods-applications"
		gwNS     = "openshift-ingress"
		gwName   = "maas-default-gateway"
	)
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(maasv1alpha1.AddToScheme(scheme))
	utilruntime.Must(gwapiv1.Install(scheme))
	tenant := &maasv1alpha1.MaasTenantConfig{
		ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: tenantNs},
	}
	mcfg := &maasv1alpha1.Config{
		ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")},
	}
	gateway := &gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: gwName, Namespace: gwNS}}
	key := types.NamespacedName{Namespace: gwNS, Name: PayloadProcessingEnvoyFilterName("")}
	// A runbook workaround froze the EnvoyFilter before the upgrade.
	frozen := newTestEnvoyFilter(key, map[string]string{AnnotationManaged: "false"})
	require.NoError(t, unstructured.SetNestedField(frozen.Object, int64(99), "spec", "priority"))
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithTypeConverters(managedfields.NewDeducedTypeConverter()).
		WithObjects(mcfg, gateway, tenant, readyMaaSAPIDeploymentFor(t, appNs, tenant), frozen).Build()

	result, err := RunPlatform(t.Context(), logr.Discard(), cl, scheme, tenant,
		PlatformContext{GatewayRef: maasv1alpha1.TenantGatewayRef{Namespace: gwNS, Name: gwName}},
		overlayManifestPath(t), appNs, "controller-ns", "https://kubernetes.default.svc", mcfg)
	require.NoError(t, err)
	require.NotNil(t, result.IPPEnvoyFilter)
	assert.Equal(t, key, result.IPPEnvoyFilter.Name)
	assert.True(t, result.IPPEnvoyFilter.Unmanaged)
	assert.True(t, result.IPPEnvoyFilter.ResponseOff, "the product default profile has no response plugins")

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(GVKEnvoyFilter)
	require.NoError(t, cl.Get(t.Context(), key, live))
	priority, _, err := unstructured.NestedInt64(live.Object, "spec", "priority")
	require.NoError(t, err)
	assert.Equal(t, int64(99), priority, "ApplyRendered leaves an unmanaged EnvoyFilter as it is")
	_, found, err := unstructured.NestedSlice(live.Object, "spec", "configPatches")
	require.NoError(t, err)
	assert.False(t, found)
}

func TestInspectIPPEnvoyFilter(t *testing.T) {
	const (
		gwNS   = "openshift-ingress"
		tenant = "team-a"
		reason = "rendered ConfigMap: no profile has response plugins"
	)
	cfgUID := types.UID("cfg-uid")
	params := PlatformParams{GatewayNamespace: gwNS, TenantIdentifier: tenant}
	key := types.NamespacedName{Namespace: gwNS, Name: PayloadProcessingEnvoyFilterName(tenant)}
	envoyFilter := func(annotations map[string]string, owner types.UID) *unstructured.Unstructured {
		ef := newTestEnvoyFilter(key, annotations)
		if owner != "" {
			ef.SetOwnerReferences([]metav1.OwnerReference{{
				APIVersion: "maas.opendatahub.io/v1alpha1", Kind: "Config", Name: "owner", UID: owner, Controller: ptr.To(true),
			}})
		}
		return ef
	}
	rendered := []unstructured.Unstructured{*envoyFilter(nil, "")}
	reported := &IPPEnvoyFilterState{Name: key, ResponseOff: true, Reason: reason}
	deployment := &unstructured.Unstructured{}
	deployment.SetGroupVersionKind(GVKDeployment)
	deployment.SetNamespace(key.Namespace)
	deployment.SetName(key.Name)

	tests := []struct {
		name      string
		resources []unstructured.Unstructured
		live      *unstructured.Unstructured
		getErr    error
		want      *IPPEnvoyFilterState
	}{
		{name: "no rendered EnvoyFilter", resources: []unstructured.Unstructured{*deployment}, want: &IPPEnvoyFilterState{}},
		{name: "first create", resources: rendered, want: reported},
		{name: "managed", resources: rendered, live: envoyFilter(nil, cfgUID), want: reported},
		{
			name:      "unmanaged",
			resources: rendered,
			live:      envoyFilter(map[string]string{AnnotationManaged: "false"}, cfgUID),
			want:      &IPPEnvoyFilterState{Name: key, Unmanaged: true, ResponseOff: true, Reason: reason},
		},
		{name: "controlled by another owner", resources: rendered, live: envoyFilter(nil, "other-uid"), want: &IPPEnvoyFilterState{}},
		{name: "unreadable", resources: rendered, getErr: errors.New("boom"), want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			utilruntime.Must(clientgoscheme.AddToScheme(scheme))
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.live != nil {
				builder = builder.WithObjects(tt.live)
			}
			if tt.getErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return tt.getErr
					},
				})
			}

			got := inspectIPPEnvoyFilter(t.Context(), logr.Discard(), builder.Build(), tt.resources, params, true, reason, cfgUID)

			assert.Equal(t, tt.want, got)
		})
	}
}

func newTestEnvoyFilter(key types.NamespacedName, annotations map[string]string) *unstructured.Unstructured {
	ef := &unstructured.Unstructured{}
	ef.SetGroupVersionKind(GVKEnvoyFilter)
	ef.SetNamespace(key.Namespace)
	ef.SetName(key.Name)
	ef.SetAnnotations(annotations)
	return ef
}
