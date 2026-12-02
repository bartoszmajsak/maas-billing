package maas

import (
	"context"
	"errors"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/managedfields"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

const (
	ippTestAnnotate  = "kubectl annotate envoyfilter payload-processing -n openshift-ingress opendatahub.io/managed-"
	ippTestOffReason = "rendered ConfigMap: no profile has response plugins"
	ippTestOnReason  = `rendered ConfigMap: profile "default" has response plugins`
)

var ippTestEnvoyFilter = types.NamespacedName{Namespace: "openshift-ingress", Name: "payload-processing"}

func ippTestTenant() *maasv1alpha1.MaasTenantConfig {
	return &maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{
		Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: "models-as-a-service",
	}}
}

func ippTestCondition(status metav1.ConditionStatus, reason string) *metav1.Condition {
	return &metav1.Condition{
		Type: tenantreconcile.ConditionTypeIPPResponseModesApplied, Status: status, Reason: reason, Message: "earlier",
	}
}

func recordedIPPEvents(recorder *events.FakeRecorder) []string {
	var recorded []string
	for len(recorder.Events) > 0 {
		recorded = append(recorded, <-recorder.Events)
	}
	return recorded
}

func TestSetIPPResponseModesCondition(t *testing.T) {
	tests := []struct {
		name        string
		existing    *metav1.Condition
		state       *tenantreconcile.IPPEnvoyFilterState
		wantStatus  metav1.ConditionStatus // empty: no condition
		wantReason  string
		wantMessage []string
	}{
		{
			name:        "not inspected this reconcile",
			existing:    ippTestCondition(metav1.ConditionFalse, reasonIPPEnvoyFilterUnmanaged),
			wantStatus:  metav1.ConditionFalse,
			wantReason:  reasonIPPEnvoyFilterUnmanaged,
			wantMessage: []string{"earlier"},
		},
		{
			name:     "no IPP EnvoyFilter",
			existing: ippTestCondition(metav1.ConditionTrue, reasonIPPResponseProcessingOff),
			state:    &tenantreconcile.IPPEnvoyFilterState{},
		},
		{
			name:        "response off",
			state:       &tenantreconcile.IPPEnvoyFilterState{Name: ippTestEnvoyFilter, ResponseOff: true, Reason: ippTestOffReason},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  reasonIPPResponseProcessingOff,
			wantMessage: []string{"(" + ippTestOffReason + ")"},
		},
		{
			name:        "response on",
			state:       &tenantreconcile.IPPEnvoyFilterState{Name: ippTestEnvoyFilter, Reason: ippTestOnReason},
			wantStatus:  metav1.ConditionTrue,
			wantReason:  reasonIPPResponseProcessingOn,
			wantMessage: []string{ippTestOnReason, "envoyproxy/envoy#47449"},
		},
		{
			name:        "EnvoyFilter frozen",
			existing:    ippTestCondition(metav1.ConditionTrue, reasonIPPResponseProcessingOff),
			state:       &tenantreconcile.IPPEnvoyFilterState{Name: ippTestEnvoyFilter, Unmanaged: true, ResponseOff: true, Reason: ippTestOffReason},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  reasonIPPEnvoyFilterUnmanaged,
			wantMessage: []string{"would turn ipp response processing off (" + ippTestOffReason + ")", ippTestAnnotate},
		},
		{
			name:        "oversized multibyte reason keeps the command",
			state:       &tenantreconcile.IPPEnvoyFilterState{Name: ippTestEnvoyFilter, Unmanaged: true, Reason: "cannot read the IPP config: " + strings.Repeat("é", 2000)},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  reasonIPPEnvoyFilterUnmanaged,
			wantMessage: []string{ippTestAnnotate},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tenant := ippTestTenant()
			if tt.existing != nil {
				tenant.Status.Conditions = []metav1.Condition{*tt.existing}
			}

			setIPPResponseModesCondition(tenant, tt.state)

			got := apimeta.FindStatusCondition(tenant.Status.Conditions, tenantreconcile.ConditionTypeIPPResponseModesApplied)
			if tt.wantStatus == "" {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.wantStatus, got.Status)
			assert.Equal(t, tt.wantReason, got.Reason)
			assert.True(t, utf8.ValidString(got.Message))
			for _, want := range tt.wantMessage {
				assert.Contains(t, got.Message, want)
			}
		})
	}
}

func TestRecordIPPResponseModesTransition(t *testing.T) {
	off := &tenantreconcile.IPPEnvoyFilterState{Name: ippTestEnvoyFilter, ResponseOff: true, Reason: ippTestOffReason}
	frozen := &tenantreconcile.IPPEnvoyFilterState{Name: ippTestEnvoyFilter, Unmanaged: true, ResponseOff: true, Reason: ippTestOffReason}
	tests := []struct {
		name         string
		stored       *metav1.Condition
		state        *tenantreconcile.IPPEnvoyFilterState
		wantEvent    string // "<type> <reason> " prefix; empty: no event
		wantContains []string
	}{
		{
			name:         "first report",
			state:        off,
			wantEvent:    "Normal ResponseProcessingOff ",
			wantContains: []string{ippTestOffReason, "rebuilds the gateway listeners"},
		},
		{
			name:         "modes flipped",
			stored:       ippTestCondition(metav1.ConditionTrue, reasonIPPResponseProcessingOff),
			state:        &tenantreconcile.IPPEnvoyFilterState{Name: ippTestEnvoyFilter, Reason: ippTestOnReason},
			wantEvent:    "Normal ResponseProcessingOn ",
			wantContains: []string{ippTestOnReason},
		},
		{
			name:         "EnvoyFilter frozen",
			stored:       ippTestCondition(metav1.ConditionTrue, reasonIPPResponseProcessingOff),
			state:        frozen,
			wantEvent:    "Warning EnvoyFilterUnmanaged ",
			wantContains: []string{ippTestAnnotate},
		},
		{
			name:      "EnvoyFilter released",
			stored:    ippTestCondition(metav1.ConditionFalse, reasonIPPEnvoyFilterUnmanaged),
			state:     off,
			wantEvent: "Normal ResponseProcessingOff ",
		},
		{
			name:   "same status and reason as stored",
			stored: ippTestCondition(metav1.ConditionTrue, reasonIPPResponseProcessingOff),
			state:  off,
		},
		{
			name:   "condition removed",
			stored: ippTestCondition(metav1.ConditionTrue, reasonIPPResponseProcessingOff),
			state:  &tenantreconcile.IPPEnvoyFilterState{},
		},
		{
			name:         "oversized reason keeps the note within the events API limit",
			state:        &tenantreconcile.IPPEnvoyFilterState{Name: ippTestEnvoyFilter, Unmanaged: true, Reason: strings.Repeat("é", 2000)},
			wantEvent:    "Warning EnvoyFilterUnmanaged ",
			wantContains: []string{ippTestAnnotate},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tenant := ippTestTenant()
			if tt.stored != nil {
				tenant.Status.Conditions = []metav1.Condition{*tt.stored}
			}
			setIPPResponseModesCondition(tenant, tt.state)
			recorder := events.NewFakeRecorder(2)
			r := &TenantReconciler{Recorder: recorder}

			r.recordIPPResponseModesTransition(tenant, tt.stored)

			recorded := recordedIPPEvents(recorder)
			if tt.wantEvent == "" {
				assert.Empty(t, recorded)
				return
			}
			require.Len(t, recorded, 1)
			require.True(t, strings.HasPrefix(recorded[0], tt.wantEvent), "event %q", recorded[0])
			note := strings.TrimPrefix(recorded[0], tt.wantEvent)
			assert.LessOrEqual(t, len(note), eventNoteMaxLen)
			assert.True(t, utf8.ValidString(note))
			for _, want := range tt.wantContains {
				assert.Contains(t, note, want)
			}
		})
	}

	t.Run("no recorder", func(t *testing.T) {
		tenant := ippTestTenant()
		setIPPResponseModesCondition(tenant, frozen)
		r := &TenantReconciler{}
		assert.NotPanics(t, func() { r.recordIPPResponseModesTransition(tenant, nil) })
	})
}

// A status write that fails leaves the stored condition as it was, so the retry would record
// the transition a second time if the event went out before the write.
func TestSetFinalStatusRecordsIPPTransitionAfterTheWrite(t *testing.T) {
	for _, tt := range []struct {
		name       string
		failWrite  bool
		wantEvents int
	}{
		{name: "status stored", wantEvents: 1},
		{name: "status write conflicts", failWrite: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(tenantTestScheme(t)).
				WithObjects(ippTestTenant()).
				WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{})
			if tt.failWrite {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					SubResourceUpdate: func(_ context.Context, _ client.Client, _ string, obj client.Object, _ ...client.SubResourceUpdateOption) error {
						return apierrors.NewConflict(schema.GroupResource{Group: "maas.opendatahub.io", Resource: "maastenantconfigs"},
							obj.GetName(), errors.New("the object has been modified"))
					},
				})
			}
			cl := builder.Build()
			recorder := events.NewFakeRecorder(2)
			r := &TenantReconciler{Client: cl, Recorder: recorder}
			tenant := &maasv1alpha1.MaasTenantConfig{}
			require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(ippTestTenant()), tenant))
			stored := storedIPPResponseModesCondition(tenant)
			setIPPResponseModesCondition(tenant, &tenantreconcile.IPPEnvoyFilterState{
				Name: ippTestEnvoyFilter, ResponseOff: true, Reason: ippTestOffReason,
			})

			_, err := r.setFinalStatus(t.Context(), tenant, stored)

			if tt.failWrite {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Len(t, recordedIPPEvents(recorder), tt.wantEvents)
		})
	}
}

// ippWiringFixture runs Reconcile against a fake cluster with the real platform overlay, so a
// call that setIPPResponseModesCondition or recordIPPResponseModesTransition is dropped from
// shows up as a missing condition or event.
type ippWiringFixture struct {
	reconciler *TenantReconciler
	client     client.Client
	recorder   *events.FakeRecorder
}

func newIPPWiringFixture(t *testing.T) *ippWiringFixture {
	t.Helper()
	scheme := tenantTestScheme(t)
	utilruntime.Must(gwapiv1.Install(scheme))
	mapper := apimeta.NewDefaultRESTMapper(nil)
	for gvk := range scheme.AllKnownTypes() {
		mapper.Add(gvk, apimeta.RESTScopeNamespace)
	}
	mapper.Add(tenantreconcile.GVKAuthConfig, apimeta.RESTScopeNamespace)
	mapper.Add(tenantreconcile.GVKEnvoyFilter, apimeta.RESTScopeNamespace)

	tenant := ippTestTenant()
	tenant.Annotations = map[string]string{tenantreconcile.AnnotationPayloadProcessingType: tenantreconcile.PayloadProcessingTypeIPP}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).
		WithTypeConverters(managedfields.NewDeducedTypeConverter()).
		WithStatusSubresource(&maasv1alpha1.MaasTenantConfig{}).
		WithObjects(
			tenant,
			&maasv1alpha1.Config{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.ConfigInstanceName, UID: types.UID("cfg-uid")}},
			&gwapiv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: testTenantGatewayName, Namespace: testTenantGatewayNamespace}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tenantreconcile.MaaSDBSecretName, Namespace: "redhat-ods-applications"},
				Data: map[string][]byte{tenantreconcile.MaaSDBSecretKey: []byte("postgres://maas")}},
		).Build()

	_, file, _, ok := goruntime.Caller(0)
	require.True(t, ok)
	recorder := events.NewFakeRecorder(20)
	return &ippWiringFixture{
		client:   cl,
		recorder: recorder,
		reconciler: &TenantReconciler{
			Client: cl, APIReader: cl, Scheme: scheme, Recorder: recorder,
			ManifestPath:        filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "maas-api", "deploy", "overlays", "odh")),
			AppNamespace:        "redhat-ods-applications",
			ControllerNamespace: "redhat-ods-applications",
			TenantNamespace:     tenant.Namespace,
			GatewayName:         testTenantGatewayName,
			GatewayNamespace:    testTenantGatewayNamespace,
			ClusterAudience:     "https://kubernetes.default.svc",
		},
	}
}

func (f *ippWiringFixture) reconcile(t *testing.T) {
	t.Helper()
	_, err := f.reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ippTestTenant())})
	require.NoError(t, err)
}

func (f *ippWiringFixture) tenant(t *testing.T) *maasv1alpha1.MaasTenantConfig {
	t.Helper()
	tenant := &maasv1alpha1.MaasTenantConfig{}
	require.NoError(t, f.client.Get(t.Context(), client.ObjectKeyFromObject(ippTestTenant()), tenant))
	return tenant
}

func (f *ippWiringFixture) condition(t *testing.T) *metav1.Condition {
	t.Helper()
	return apimeta.FindStatusCondition(f.tenant(t).Status.Conditions, tenantreconcile.ConditionTypeIPPResponseModesApplied)
}

func (f *ippWiringFixture) setMaaSAPIReady(t *testing.T) {
	t.Helper()
	dep := &appsv1.Deployment{}
	require.NoError(t, f.client.Get(t.Context(), types.NamespacedName{Namespace: "redhat-ods-applications", Name: tenantreconcile.MaaSAPIDeploymentName("")}, dep))
	dep.Status = appsv1.DeploymentStatus{
		ObservedGeneration: dep.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1,
	}
	require.NoError(t, f.client.Status().Update(t.Context(), dep))
}

func (f *ippWiringFixture) setResponsePlugin(t *testing.T, plugin string) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: testTenantGatewayNamespace, Name: tenantreconcile.PayloadProcessingPluginsConfigMapForTenant("")}
	require.NoError(t, f.client.Get(t.Context(), key, cm))
	const configKey = "custom-ipp-config.yaml"
	cm.Data[configKey] = strings.ReplaceAll(cm.Data[configKey], "response: []", "response:\n    - pluginRef: "+plugin)
	require.NoError(t, f.client.Update(t.Context(), cm))
}

func (f *ippWiringFixture) setEnvoyFilterManaged(t *testing.T, managed string) {
	t.Helper()
	ef := &unstructured.Unstructured{}
	ef.SetGroupVersionKind(tenantreconcile.GVKEnvoyFilter)
	key := types.NamespacedName{Namespace: testTenantGatewayNamespace, Name: tenantreconcile.PayloadProcessingEnvoyFilterName("")}
	require.NoError(t, f.client.Get(t.Context(), key, ef))
	annotations := ef.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	if managed == "" {
		delete(annotations, tenantreconcile.AnnotationManaged)
	} else {
		annotations[tenantreconcile.AnnotationManaged] = managed
	}
	ef.SetAnnotations(annotations)
	require.NoError(t, f.client.Update(t.Context(), ef))
}

func TestReconcileReportsIPPResponseModes(t *testing.T) {
	f := newIPPWiringFixture(t)

	// maas-api is not ready: the DeploymentPending branch stores and records.
	f.reconcile(t)
	cond := f.condition(t)
	require.NotNil(t, cond)
	assert.Equal(t, reasonIPPResponseProcessingOff, cond.Reason)
	assert.Len(t, recordedIPPEvents(f.recorder), 1)

	f.reconcile(t)
	assert.Empty(t, recordedIPPEvents(f.recorder), "a stored condition that stays the same records nothing")

	// maas-api is ready: setFinalStatus stores and records.
	f.setMaaSAPIReady(t)
	f.reconcile(t)
	assert.True(t, apimeta.IsStatusConditionTrue(f.tenant(t).Status.Conditions, tenantreconcile.ReadyConditionType), "setFinalStatus ran")
	assert.Empty(t, recordedIPPEvents(f.recorder))

	f.setResponsePlugin(t, "model-provider-resolver")
	f.reconcile(t)
	require.NotNil(t, f.condition(t))
	assert.Equal(t, reasonIPPResponseProcessingOn, f.condition(t).Reason)
	assert.Len(t, recordedIPPEvents(f.recorder), 1)

	f.setEnvoyFilterManaged(t, "false")
	f.reconcile(t)
	assert.Equal(t, metav1.ConditionFalse, f.condition(t).Status)
	assert.Equal(t, reasonIPPEnvoyFilterUnmanaged, f.condition(t).Reason)
	frozen := recordedIPPEvents(f.recorder)
	require.Len(t, frozen, 1)
	assert.True(t, strings.HasPrefix(frozen[0], "Warning "), frozen[0])

	f.setEnvoyFilterManaged(t, "")
	f.reconcile(t)
	assert.Equal(t, reasonIPPResponseProcessingOn, f.condition(t).Reason)
	assert.Len(t, recordedIPPEvents(f.recorder), 1)
}
