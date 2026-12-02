package tenantreconcile

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	maasv1alpha1 "github.com/opendatahub-io/models-as-a-service/maas-controller/api/maas/v1alpha1"
)

const (
	// ippFilterName is the ext_proc filter that runs the payload processor after auth.
	ippFilterName = "envoy.filters.http.ext_proc.ipp"

	// ippProcessingConfigKey is the plugins ConfigMap key the payload-processing Deployment
	// loads (--config-file /config/custom-ipp-config.yaml).
	ippProcessingConfigKey = "custom-ipp-config.yaml"
)

type ippPluginRef struct {
	PluginRef string `json:"pluginRef" yaml:"pluginRef"`
}

type ippProfilePlugins struct {
	Request  []ippPluginRef `json:"request"  yaml:"request"`
	Response []ippPluginRef `json:"response" yaml:"response"`
}

type ippProfile struct {
	Name    string            `json:"name"    yaml:"name"`
	Plugins ippProfilePlugins `json:"plugins" yaml:"plugins"`
}

type ippPlugin struct {
	Type       string         `json:"type"                 yaml:"type"`
	Name       string         `json:"name,omitempty"       yaml:"name,omitempty"`
	Parameters map[string]any `json:"parameters,omitempty" yaml:"parameters,omitempty"`
}

// ippProcessorConfig models only the IPP config fields the response decision reads, so a
// strict parse rejects every other field.
type ippProcessorConfig struct {
	APIVersion string       `json:"apiVersion" yaml:"apiVersion"`
	Kind       string       `json:"kind"       yaml:"kind"`
	Plugins    []ippPlugin  `json:"plugins"    yaml:"plugins"`
	Profiles   []ippProfile `json:"profiles"   yaml:"profiles"`
}

func parseIPPProcessorConfig(raw string) (ippProcessorConfig, error) {
	var cfg ippProcessorConfig
	if err := yaml.UnmarshalStrict([]byte(raw), &cfg); err != nil {
		return ippProcessorConfig{}, fmt.Errorf("parse yaml: %w", err)
	}
	if cfg.Kind != "" && cfg.Kind != "PayloadProcessorConfig" {
		return ippProcessorConfig{}, fmt.Errorf("unexpected kind %q", cfg.Kind)
	}
	return cfg, nil
}

// HasIPPProcessingConfig reports whether cm carries the config the payload-processing
// Deployment loads.
func HasIPPProcessingConfig(cm *corev1.ConfigMap) bool {
	_, ok := cm.Data[ippProcessingConfigKey]
	return ok
}

// ippResponseProcessingNeeded reports whether the IPP config in raw needs ext_proc.ipp on
// the response path, and why. Only a config that parses strictly, has a profile and lists
// no response plugin in any profile answers false. Fields the parser does not model fail
// the parse and keep response processing on; postProcessing is one, and the IPP runs it on
// every response.
func ippResponseProcessingNeeded(raw string) (bool, string) {
	cfg, err := parseIPPProcessorConfig(raw)
	if err != nil {
		return true, fmt.Sprintf("cannot read the IPP config: %v", err)
	}
	if len(cfg.Profiles) == 0 {
		return true, "the IPP config has no profiles"
	}
	for _, profile := range cfg.Profiles {
		if len(profile.Plugins.Response) > 0 {
			return true, fmt.Sprintf("profile %q has response plugins", profile.Name)
		}
	}
	return false, "no profile has response plugins"
}

// resolveIPPResponseOff reports whether ext_proc.ipp leaves the response path for the
// tenant, and why. The answer comes from the plugins ConfigMap the IPP loads: the live one
// when ApplyRendered leaves it as it is, otherwise the rendered one this reconcile applies.
// A read error is returned rather than read as "on", which would move a tenant back to the
// failing modes and rebuild its gateway listeners over a transient error.
func resolveIPPResponseOff(
	ctx context.Context,
	reader client.Reader,
	rendered []unstructured.Unstructured,
	params PlatformParams,
	configUID types.UID,
) (bool, string, error) {
	key := types.NamespacedName{
		Namespace: params.GatewayNamespace,
		Name:      PayloadProcessingPluginsConfigMapForTenant(params.TenantIdentifier),
	}
	live := &corev1.ConfigMap{}
	err := reader.Get(ctx, key, live)
	switch {
	case err == nil && (isUnmanaged(live) || isControlledByOther(live, configUID)):
		raw, ok := live.Data[ippProcessingConfigKey]
		if !ok {
			return false, fmt.Sprintf("ConfigMap %s has no %s", key, ippProcessingConfigKey), nil
		}
		needed, reason := ippResponseProcessingNeeded(raw)
		return !needed, fmt.Sprintf("ConfigMap %s: %s", key, reason), nil
	case err != nil && !apierrors.IsNotFound(err):
		return false, "", fmt.Errorf("get ConfigMap %s: %w", key, err)
	}

	raw, found, err := renderedIPPProcessingConfig(rendered)
	if err != nil {
		return false, "", err
	}
	if !found {
		return false, fmt.Sprintf("rendered ConfigMap %s has no %s", PayloadProcessingPluginsConfigMapName, ippProcessingConfigKey), nil
	}
	needed, reason := ippResponseProcessingNeeded(raw)
	return !needed, "rendered ConfigMap: " + reason, nil
}

// configUID returns the UID ApplyRendered owns objects with; empty without a Config.
func configUID(mcfg *maasv1alpha1.Config) types.UID {
	if mcfg == nil {
		return ""
	}
	return mcfg.UID
}

// renderedIPPProcessingConfig returns the IPP config from the rendered plugins ConfigMap,
// which still has its base name: PostRender renames it per tenant.
func renderedIPPProcessingConfig(rendered []unstructured.Unstructured) (string, bool, error) {
	for i := range rendered {
		r := &rendered[i]
		if r.GroupVersionKind() != GVKConfigMap || r.GetName() != PayloadProcessingPluginsConfigMapName {
			continue
		}
		raw, found, err := unstructured.NestedString(r.Object, "data", ippProcessingConfigKey)
		if err != nil {
			return "", false, fmt.Errorf("read rendered ConfigMap %s: %w", PayloadProcessingPluginsConfigMapName, err)
		}
		return raw, found, nil
	}
	return "", false, nil
}

// disableIPPResponseProcessing sets response SKIP/NONE/SKIP on every patch that inserts
// ext_proc.ipp. The three modes change together: the IPP answers response headers only with
// its first body chunk, so header SEND with body NONE hangs every request, and header SKIP
// with a streamed body turns that answer into one Envoy rejects.
func disableIPPResponseProcessing(configPatches []any) error {
	disabled := 0
	for i := range configPatches {
		patch, ok := configPatches[i].(map[string]any)
		if !ok {
			return fmt.Errorf("EnvoyFilter configPatches[%d] is not an object", i)
		}
		if name, _, _ := unstructured.NestedString(patch, "patch", "value", "name"); name != ippFilterName {
			continue
		}
		modePath := []string{"patch", "value", "typed_config", "processing_mode"}
		mode, _, err := unstructured.NestedMap(patch, modePath...)
		if err != nil {
			return fmt.Errorf("read configPatches[%d] processing_mode: %w", i, err)
		}
		if mode == nil {
			mode = map[string]any{}
		}
		mode["response_header_mode"] = "SKIP"
		mode["response_body_mode"] = "NONE"
		mode["response_trailer_mode"] = "SKIP"
		if err := unstructured.SetNestedMap(patch, mode, modePath...); err != nil {
			return fmt.Errorf("write configPatches[%d] processing_mode: %w", i, err)
		}
		disabled++
	}
	if disabled == 0 {
		return errors.New("EnvoyFilter configPatches: no " + ippFilterName + " insert")
	}
	return nil
}

// IPPEnvoyFilterState is the tenant's payload-processing EnvoyFilter as a reconcile left it,
// for the IPPResponseModesApplied condition.
type IPPEnvoyFilterState struct {
	// Name is the EnvoyFilter; empty when maas-controller doesn't apply one for the tenant.
	Name types.NamespacedName
	// Unmanaged reports opendatahub.io/managed=false on the live EnvoyFilter, which
	// ApplyRendered leaves as it is, ipp response modes and filter order included.
	Unmanaged bool
	// ResponseOff and Reason are the ipp response decision the reconcile rendered.
	ResponseOff bool
	Reason      string
}

// inspectIPPEnvoyFilter reports on the tenant's payload-processing EnvoyFilter in resources
// before they are applied. ApplyRendered also skips one controlled by another owner, which
// reports an empty Name. A failed read is logged and returns nil, which leaves the condition
// as it is rather than failing the reconcile.
func inspectIPPEnvoyFilter(
	ctx context.Context,
	log logr.Logger,
	reader client.Reader,
	resources []unstructured.Unstructured,
	params PlatformParams,
	responseOff bool,
	reason string,
	cfgUID types.UID,
) *IPPEnvoyFilterState {
	key := types.NamespacedName{
		Namespace: params.GatewayNamespace,
		Name:      PayloadProcessingEnvoyFilterName(params.TenantIdentifier),
	}
	if !slices.ContainsFunc(resources, func(r unstructured.Unstructured) bool {
		return r.GroupVersionKind() == GVKEnvoyFilter && r.GetNamespace() == key.Namespace && r.GetName() == key.Name
	}) {
		return &IPPEnvoyFilterState{}
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(GVKEnvoyFilter)
	err := reader.Get(ctx, key, live)
	switch {
	case err != nil && !apierrors.IsNotFound(err):
		log.Error(err, "Cannot read the payload-processing EnvoyFilter; keeping the IPPResponseModesApplied condition", "envoyFilter", key)
		return nil
	case err == nil && isControlledByOther(live, cfgUID):
		return &IPPEnvoyFilterState{}
	}
	return &IPPEnvoyFilterState{
		Name:        key,
		Unmanaged:   err == nil && isUnmanaged(live),
		ResponseOff: responseOff,
		Reason:      reason,
	}
}
