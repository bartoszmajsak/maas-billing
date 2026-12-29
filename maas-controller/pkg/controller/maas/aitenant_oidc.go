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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
	"github.com/opendatahub-io/models-as-a-service/maas-controller/pkg/platform/tenantreconcile"
)

// recordNewTenantIdentityMode records that a new tenant identifies its external
// OIDC users by the subject claim. It runs before a pass writes
// status.tenantNamespace: a tenant with that but no record is an existing one.
func (r *AITenantReconciler) recordNewTenantIdentityMode(ctx context.Context, key types.NamespacedName) error {
	return r.recordOIDCIdentityMode(ctx, key, func(aitenant *maasv1alpha1.AITenant) error {
		if existed, err := r.tenantExistedBefore(ctx, aitenant); err != nil || existed {
			return err
		}
		return r.patchOIDCIdentityMode(ctx, aitenant, "NewTenant",
			"external OIDC users are identified by the subject claim unless the use-oidc-sub annotation is \"false\"")
	})
}

// recordExistingTenantIdentityMode keeps the login name for a tenant that was set
// up before the subject claim became the default. It does so once: removing the
// annotation later switches the tenant for good.
func (r *AITenantReconciler) recordExistingTenantIdentityMode(ctx context.Context, key types.NamespacedName) error {
	return r.recordOIDCIdentityMode(ctx, key, func(aitenant *maasv1alpha1.AITenant) error {
		if aitenant.Status.TenantNamespace == "" {
			// The pass has ended before it could tell whether the tenant is new.
			return nil
		}
		// The annotation goes first, the condition alone means the subject. The lock
		// keeps a value that an administrator sets at the same time.
		if _, set := aitenant.Annotations[tenantreconcile.AnnotationUseOIDCSub]; !set {
			base := aitenant.DeepCopy()
			setMapValue(&aitenant.Annotations, tenantreconcile.AnnotationUseOIDCSub, "false")
			err := r.Patch(ctx, aitenant, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
			if err != nil && !apierrors.IsConflict(err) && r.Recorder != nil {
				r.Recorder.Eventf(base, nil, corev1.EventTypeWarning, "OIDCIdentityModeNotRecorded", "Reconcile", "%s",
					truncateMessage(fmt.Sprintf("external OIDC users keep their login name, but recording that failed: %v", err), eventNoteMaxLen))
			}
			if err != nil {
				return err
			}
		}
		return r.patchOIDCIdentityMode(ctx, aitenant, "PreExistingTenant",
			"the tenant existed before the subject claim became the default; it keeps the login name while the use-oidc-sub annotation is \"false\"")
	})
}

// recordOIDCIdentityMode calls record for a tenant without a recorded identity
// mode, and again when another writer has changed the tenant in between.
func (r *AITenantReconciler) recordOIDCIdentityMode(ctx context.Context, key types.NamespacedName, record func(aitenant *maasv1alpha1.AITenant) error) error {
	cached := &maasv1alpha1.AITenant{}
	if err := r.Get(ctx, key, cached); err != nil {
		return client.IgnoreNotFound(err)
	}
	if tenantreconcile.OIDCIdentityModeRecorded(cached) {
		return nil
	}

	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		// Read past the cache, which can lag behind the record.
		aitenant := &maasv1alpha1.AITenant{}
		if err := r.get(ctx, key, aitenant); err != nil {
			return client.IgnoreNotFound(err)
		}
		if tenantreconcile.OIDCIdentityModeRecorded(aitenant) || !aitenant.DeletionTimestamp.IsZero() {
			return nil
		}
		return record(aitenant)
	})
	if err != nil {
		return fmt.Errorf("record the OIDC identity mode of AITenant %s: %w", key, err)
	}
	return nil
}

// tenantExistedBefore reports whether an earlier release has set up a tenant that
// has no recorded identity mode, or a legacy Tenant is migrated to it. An earlier
// release leaves the namespace in the status. A restore from a backup can lose the
// status, but brings back the MaasTenantConfig.
func (r *AITenantReconciler) tenantExistedBefore(ctx context.Context, aitenant *maasv1alpha1.AITenant) (bool, error) {
	if aitenant.Status.TenantNamespace != "" {
		return true, nil
	}
	namespace := r.tenantNamespaceName(aitenant)
	for _, obj := range []client.Object{
		&maasv1alpha1.MaasTenantConfig{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.MaasTenantConfigInstanceName, Namespace: namespace}},
		&maasv1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: maasv1alpha1.TenantInstanceName, Namespace: namespace}},
	} {
		if err := r.get(ctx, client.ObjectKeyFromObject(obj), obj); isNotFoundError(err) {
			continue
		} else if err != nil {
			return false, fmt.Errorf("get %T in %s: %w", obj, namespace, err)
		}
		// One that is being deleted belonged to an earlier AITenant of the same name.
		if obj.GetDeletionTimestamp().IsZero() {
			return true, nil
		}
	}
	return false, nil
}

// patchOIDCIdentityMode writes only this condition. It is not one of
// aitenantOwnedConditionTypes, so updateAITenantStatus keeps what it finds and a
// pass that started before the record does not remove it.
func (r *AITenantReconciler) patchOIDCIdentityMode(ctx context.Context, aitenant *maasv1alpha1.AITenant, reason, message string) error {
	base := aitenant.DeepCopy()
	apimeta.SetStatusCondition(&aitenant.Status.Conditions, metav1.Condition{
		Type:               tenantreconcile.ConditionOIDCIdentityModeDefaulted,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: aitenant.Generation,
	})
	return r.Status().Patch(ctx, aitenant, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}
