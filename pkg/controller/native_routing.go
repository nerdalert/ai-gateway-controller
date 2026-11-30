package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	v1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/inference/v1alpha1"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/envelope"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/resolver"
)

// resolvedRoutingStatus snapshots only facts needed to configure a native
// Praxis route. Secret data is read only to validate that the referenced key
// exists; the status contains the reference and resource identity, never bytes.
func (r *Reconciler) resolvedRoutingStatus(
	ctx context.Context,
	model *v1alpha1.ExternalModel,
	gateway v1alpha1.NamespacedObjectReference,
	tenantNamespace string,
	routes []resolver.Route,
	copies []credentialCopy,
) (*v1alpha1.ExternalModelResolvedRoutingStatus, error) {
	if r.APIReader == nil {
		return nil, errors.New("APIReader is required to fingerprint native routing inputs")
	}
	if model == nil || model.UID == "" || model.Generation < 1 {
		// The API server assigns UID and generation before serving objects. Fake
		// clients and pre-persisted unit inputs may not have them; those inputs
		// cannot produce a consumable revision and deliberately publish no facts.
		return nil, nil
	}
	var liveModel v1alpha1.ExternalModel
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: model.Namespace, Name: model.Name}, &liveModel); err != nil {
		return nil, fmt.Errorf("read current ExternalModel %s/%s: %w", model.Namespace, model.Name, err)
	}
	if liveModel.UID != model.UID || liveModel.Generation != model.Generation {
		return nil, fmt.Errorf("ExternalModel %s/%s changed while native routing was being resolved", model.Namespace, model.Name)
	}
	if gateway.Name == "" || gateway.Namespace == "" || tenantNamespace == "" {
		return nil, errors.New("native routing requires a resolved tenant Gateway and namespace")
	}
	clientModel := liveModel.Name
	if liveModel.Spec.ModelName != "" {
		clientModel = liveModel.Spec.ModelName
	}
	status := &v1alpha1.ExternalModelResolvedRoutingStatus{
		NamespacedObjectReference: gateway,
		ObservedGeneration:        liveModel.Generation,
		SourceUID:                 string(liveModel.UID),
		ModelName:                 clientModel,
		Providers:                 make([]v1alpha1.ExternalModelResolvedProviderStatus, 0, len(routes)),
	}
	for _, route := range routes {
		if route.Model != liveModel.Name || route.Namespace != liveModel.Namespace || route.ClientName != clientModel {
			return nil, fmt.Errorf("resolved route does not belong to ExternalModel %s/%s and client model %q", liveModel.Namespace, liveModel.Name, clientModel)
		}
		binding, err := r.resolvedProviderStatus(ctx, &liveModel, gateway, tenantNamespace, route, copies)
		if err != nil {
			return nil, err
		}
		status.Providers = append(status.Providers, binding)
	}
	sort.Slice(status.Providers, func(i, j int) bool {
		a, b := status.Providers[i], status.Providers[j]
		if a.Provider.Namespace != b.Provider.Namespace {
			return a.Provider.Namespace < b.Provider.Namespace
		}
		if a.Provider.Name != b.Provider.Name {
			return a.Provider.Name < b.Provider.Name
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		return a.TargetModel < b.TargetModel
	})
	revision, err := routingRevision(status)
	if err != nil {
		return nil, err
	}
	status.Revision = revision
	return status, nil
}

func (r *Reconciler) resolvedProviderStatus(
	ctx context.Context,
	model *v1alpha1.ExternalModel,
	gateway v1alpha1.NamespacedObjectReference,
	tenantNamespace string,
	route resolver.Route,
	copies []credentialCopy,
) (v1alpha1.ExternalModelResolvedProviderStatus, error) {
	providerNamespace := normalizedSecretNamespace(route.ProviderNamespace, route.Namespace)
	var provider v1alpha1.ExternalProvider
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: providerNamespace, Name: route.Provider}, &provider); err != nil {
		return v1alpha1.ExternalModelResolvedProviderStatus{}, fmt.Errorf("read resolved ExternalProvider %s/%s: %w", providerNamespace, route.Provider, err)
	}
	if provider.UID == "" || provider.Generation < 1 || provider.Status.ObservedGeneration != provider.Generation ||
		provider.Spec.Endpoint != route.Endpoint || provider.Spec.Provider != route.ProviderType || provider.Status.Phase != resolver.PhaseReady {
		return v1alpha1.ExternalModelResolvedProviderStatus{}, fmt.Errorf("ExternalProvider %s/%s changed after route validation", providerNamespace, route.Provider)
	}
	if provider.Namespace != model.Namespace {
		permitted, err := r.referencePermittedLive(ctx, model.Namespace, types.NamespacedName{Namespace: provider.Namespace, Name: provider.Name})
		if err != nil {
			return v1alpha1.ExternalModelResolvedProviderStatus{}, err
		}
		if !permitted {
			return v1alpha1.ExternalModelResolvedProviderStatus{}, fmt.Errorf("ExternalProvider %s/%s is not permitted by a current ReferenceGrant", provider.Namespace, provider.Name)
		}
	}
	if route.Weight < 1 || route.Weight > 100 {
		return v1alpha1.ExternalModelResolvedProviderStatus{}, fmt.Errorf("ExternalProvider %s/%s route weight %d is outside the supported range 1-100", providerNamespace, route.Provider, route.Weight)
	}
	if err := validateResolvedRouteAgainstLiveSpec(model, &provider, route, copies, tenantNamespace); err != nil {
		return v1alpha1.ExternalModelResolvedProviderStatus{}, err
	}
	binding := v1alpha1.ExternalModelResolvedProviderStatus{
		Provider:           v1alpha1.NamespacedObjectReference{Name: provider.Name, Namespace: provider.Namespace},
		ProviderUID:        string(provider.UID),
		ProviderGeneration: provider.Generation,
		ProviderType:       route.ProviderType,
		Endpoint:           route.Endpoint,
		Port:               route.Port,
		APIFormat:          route.APIFormat,
		Path:               route.Path,
		TargetModel:        route.TargetModel,
		Weight:             int32(route.Weight),
	}
	if route.AuthType != "" {
		auth, err := r.resolvedCredentialStatus(ctx, route, tenantNamespace, copies)
		if err != nil {
			return v1alpha1.ExternalModelResolvedProviderStatus{}, err
		}
		binding.Authentication = auth
	}
	if route.TLSCACertificates != "" || route.TLSCredentialName != "" {
		tlsStatus, err := r.resolvedTLSStatus(ctx, gateway, route)
		if err != nil {
			return v1alpha1.ExternalModelResolvedProviderStatus{}, err
		}
		binding.TLS = tlsStatus
	}
	return binding, nil
}

func (r *Reconciler) resolvedCredentialStatus(
	ctx context.Context,
	route resolver.Route,
	tenantNamespace string,
	copies []credentialCopy,
) (*v1alpha1.ExternalModelCredentialReferenceStatus, error) {
	strategy, header, err := envelope.StrategyFor(route)
	if err != nil {
		return nil, fmt.Errorf("derive credential strategy for %s/%s: %w", normalizedSecretNamespace(route.ProviderNamespace, route.Namespace), route.Provider, err)
	}
	sourceNamespace, sourceName := route.SecretRefNamespace(), route.SecretName
	for _, copyRef := range copies {
		if copyRef.name == route.SecretName && tenantNamespace == route.SecretNamespace {
			sourceNamespace, sourceName = copyRef.sourceNamespace, copyRef.sourceName
			break
		}
	}
	var secret corev1.Secret
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: sourceNamespace, Name: sourceName}, &secret); err != nil {
		return nil, fmt.Errorf("read provider credential Secret %s/%s: %w", sourceNamespace, sourceName, err)
	}
	if secret.UID == "" || secret.ResourceVersion == "" {
		return nil, fmt.Errorf("provider credential Secret %s/%s has no API resource identity", sourceNamespace, sourceName)
	}
	if _, ok := secret.Data[route.SecretKey]; !ok {
		return nil, fmt.Errorf("provider credential Secret %s/%s is missing key %s", sourceNamespace, sourceName, route.SecretKey)
	}
	targetNamespace, targetName := route.SecretRefNamespace(), route.SecretName
	target := secret
	if sourceNamespace != targetNamespace || sourceName != targetName {
		if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: targetNamespace, Name: targetName}, &target); err != nil {
			return nil, fmt.Errorf("read tenant credential copy Secret %s/%s: %w", targetNamespace, targetName, err)
		}
		annotations := target.GetAnnotations()
		if annotations[annotationCredentialSourceUID] != string(secret.UID) ||
			annotations[annotationCredentialSourceResourceVersion] != secret.ResourceVersion {
			return nil, fmt.Errorf("tenant credential copy Secret %s/%s does not match current source Secret %s/%s identity", targetNamespace, targetName, sourceNamespace, sourceName)
		}
		targetValue, ok := target.Data[route.SecretKey]
		if !ok || !bytes.Equal(targetValue, secret.Data[route.SecretKey]) {
			return nil, fmt.Errorf("tenant credential copy Secret %s/%s does not match current source Secret %s/%s data", targetNamespace, targetName, sourceNamespace, sourceName)
		}
	}
	if target.UID == "" || target.ResourceVersion == "" {
		return nil, fmt.Errorf("credential Secret %s/%s has no API resource identity", targetNamespace, targetName)
	}
	return &v1alpha1.ExternalModelCredentialReferenceStatus{
		Strategy: strategy,
		Header:   header,
		SecretRef: v1alpha1.NamespacedObjectReference{
			Name: targetName, Namespace: targetNamespace,
		},
		SecretUID: string(target.UID), SecretResourceVersion: target.ResourceVersion,
		Key: route.SecretKey,
		SourceSecretRef: v1alpha1.NamespacedObjectReference{
			Name: sourceName, Namespace: sourceNamespace,
		},
		SourceSecretUID: string(secret.UID), SourceSecretResourceVersion: secret.ResourceVersion,
	}, nil
}

func (r *Reconciler) resolvedTLSStatus(
	ctx context.Context,
	gateway v1alpha1.NamespacedObjectReference,
	route resolver.Route,
) (*v1alpha1.ExternalModelTLSReferenceStatus, error) {
	status := &v1alpha1.ExternalModelTLSReferenceStatus{CAFilePath: route.TLSCACertificates}
	if route.TLSCredentialName == "" {
		return status, nil
	}
	var secret corev1.Secret
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: gateway.Namespace, Name: route.TLSCredentialName}, &secret); err != nil {
		return nil, fmt.Errorf("read provider CA Secret %s/%s: %w", gateway.Namespace, route.TLSCredentialName, err)
	}
	if secret.UID == "" || secret.ResourceVersion == "" {
		return nil, fmt.Errorf("provider CA Secret %s/%s has no API resource identity", gateway.Namespace, route.TLSCredentialName)
	}
	ca := secret.Data["cacert"]
	if len(ca) == 0 {
		ca = secret.Data["ca.crt"]
	}
	if !x509.NewCertPool().AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("provider CA Secret %s/%s has no valid cacert or ca.crt certificate", gateway.Namespace, route.TLSCredentialName)
	}
	ref := v1alpha1.NamespacedObjectReference{Name: secret.Name, Namespace: secret.Namespace}
	status.CredentialRef = &ref
	status.CredentialSecretUID = string(secret.UID)
	status.CredentialSecretResourceVersion = secret.ResourceVersion
	return status, nil
}

// validateResolvedRouteAgainstLiveSpec repeats route resolution from the
// direct API reads above. A cached ExternalProvider can lag a Secret/auth,
// endpoint, TLS, path-template, or provider-type update while its old Ready
// status still exists. Publishing that route with the live generation would
// incorrectly make stale facts look current to MaaS.
func validateResolvedRouteAgainstLiveSpec(
	model *v1alpha1.ExternalModel,
	provider *v1alpha1.ExternalProvider,
	route resolver.Route,
	copies []credentialCopy,
	tenantNamespace string,
) error {
	var providerRef *v1alpha1.ExternalProviderRef
	for i := range model.Spec.ExternalProviderRefs {
		ref := &model.Spec.ExternalProviderRefs[i]
		if ref.Weight != nil && *ref.Weight <= 0 {
			continue
		}
		namespace := normalizedSecretNamespace(ref.Ref.Namespace, model.Namespace)
		if ref.Ref.Name != provider.Name || namespace != provider.Namespace {
			continue
		}
		if providerRef != nil {
			return fmt.Errorf("ExternalModel %s/%s has ambiguous references to ExternalProvider %s/%s", model.Namespace, model.Name, provider.Namespace, provider.Name)
		}
		providerRef = ref
	}
	if providerRef == nil {
		return fmt.Errorf("ExternalModel %s/%s no longer references ExternalProvider %s/%s", model.Namespace, model.Name, provider.Namespace, provider.Name)
	}

	currentModel := model.DeepCopy()
	currentModel.Spec.ExternalProviderRefs = []v1alpha1.ExternalProviderRef{*providerRef.DeepCopy()}
	resolved, err := resolver.ResolveWithAPITranslation([]*v1alpha1.ExternalModel{currentModel}, []*v1alpha1.ExternalProvider{provider}, route.APITranslationEnabled)
	if err != nil {
		return fmt.Errorf("resolve current ExternalProvider %s/%s for native routing: %w", provider.Namespace, provider.Name, err)
	}
	currentRoutes := resolved.Routes()
	if len(currentRoutes) != 1 {
		return fmt.Errorf("current ExternalModel %s/%s reference to ExternalProvider %s/%s resolved to %d routes, want one", model.Namespace, model.Name, provider.Namespace, provider.Name, len(currentRoutes))
	}
	expected := currentRoutes[0]
	actual := route
	for _, copyRef := range copies {
		if copyRef.name == actual.SecretName && actual.SecretRefNamespace() == tenantNamespace {
			if copyRef.sourceNamespace != expected.SecretRefNamespace() || copyRef.sourceName != expected.SecretName || copyRef.key != expected.SecretKey {
				return fmt.Errorf("credential copy for ExternalProvider %s/%s does not match the current route reference", provider.Namespace, provider.Name)
			}
			// Normalize to the resolver's source reference exactly. The source
			// namespace may be implicit when the credential is in the model's
			// namespace, while the localized copy always has an explicit target
			// namespace (which may be the Gateway namespace).
			actual.SecretName = expected.SecretName
			actual.SecretNamespace = expected.SecretNamespace
			break
		}
	}
	// localizeRoutes only changes these fields after resolution; normalize them
	// before comparing all request, transport, and credential facts.
	actual.StableID = expected.StableID
	if !reflect.DeepEqual(actual, expected) {
		return fmt.Errorf("resolved route for ExternalProvider %s/%s does not match the current ExternalModel and provider specs", provider.Namespace, provider.Name)
	}
	return nil
}

// routingRevision hashes the ordered resolved contract with a versioned
// domain separator. encoding/json emits struct fields in declaration order;
// providers are sorted by resolvedRoutingStatus before this is called.
func routingRevision(status *v1alpha1.ExternalModelResolvedRoutingStatus) (string, error) {
	if status == nil || status.SourceUID == "" || status.ObservedGeneration < 1 || status.ModelName == "" {
		return "", errors.New("native routing revision requires source identity and model name")
	}
	canonical := struct {
		Version            int                                            `json:"version"`
		Gateway            v1alpha1.NamespacedObjectReference             `json:"gateway"`
		SourceUID          string                                         `json:"sourceUID"`
		ObservedGeneration int64                                          `json:"observedGeneration"`
		ModelName          string                                         `json:"modelName"`
		Providers          []v1alpha1.ExternalModelResolvedProviderStatus `json:"providers"`
	}{2, status.NamespacedObjectReference, status.SourceUID, status.ObservedGeneration, status.ModelName, status.Providers}
	encoded, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("marshal native routing revision input: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func setResolvedRouting(model *v1alpha1.ExternalModel, routing *v1alpha1.ExternalModelResolvedRoutingStatus) {
	if model == nil {
		return
	}
	model.Status.ResolvedRouting = nil
	if routing != nil {
		model.Status.ResolvedRouting = []v1alpha1.ExternalModelResolvedRoutingStatus{*routing}
	}
}

func recordPendingProviderWithdrawals(
	model *v1alpha1.ExternalModel,
	previous []v1alpha1.ExternalModelResolvedRoutingStatus,
	next *v1alpha1.ExternalModelResolvedRoutingStatus,
) {
	if model == nil {
		return
	}
	retained := make(map[string]struct{})
	if next != nil {
		for _, provider := range next.Providers {
			retained[pendingProviderWithdrawalKey(provider.Provider, provider.ProviderUID, next.NamespacedObjectReference)] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(model.Status.PendingProviderWithdrawals))
	for _, pending := range model.Status.PendingProviderWithdrawals {
		seen[pendingProviderWithdrawalKey(pending.Provider, pending.ProviderUID, pending.Gateway)] = struct{}{}
	}
	for _, old := range previous {
		for _, provider := range old.Providers {
			key := pendingProviderWithdrawalKey(provider.Provider, provider.ProviderUID, old.NamespacedObjectReference)
			if _, stillResolved := retained[key]; stillResolved {
				continue
			}
			if _, alreadyPending := seen[key]; alreadyPending {
				continue
			}
			model.Status.PendingProviderWithdrawals = append(model.Status.PendingProviderWithdrawals,
				v1alpha1.ExternalModelProviderWithdrawalStatus{
					Provider: provider.Provider, ProviderUID: provider.ProviderUID,
					Gateway: old.NamespacedObjectReference,
				})
			seen[key] = struct{}{}
		}
	}
}

func pendingProviderWithdrawalKey(
	provider v1alpha1.NamespacedObjectReference,
	providerUID string,
	gateway v1alpha1.NamespacedObjectReference,
) string {
	return provider.Namespace + "/" + provider.Name + "@" + providerUID + "->" + gateway.Namespace + "/" + gateway.Name
}

func routingIsCurrent(model *v1alpha1.ExternalModel, gateway v1alpha1.NamespacedObjectReference, sourceUID string, generation int64, revision string) bool {
	if model == nil || sourceUID == "" || generation < 1 || revision == "" || model.UID != types.UID(sourceUID) || model.Generation != generation {
		return false
	}
	for _, routing := range model.Status.ResolvedRouting {
		if routing.NamespacedObjectReference == gateway && routing.SourceUID == sourceUID &&
			routing.ObservedGeneration == generation && routing.Revision == revision {
			return true
		}
	}
	return false
}

func normalizedSecretNamespace(namespace, fallback string) string {
	if strings.TrimSpace(namespace) == "" {
		return fallback
	}
	return namespace
}
