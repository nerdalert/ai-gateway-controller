package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/inference/v1alpha1"
)

var maasModelRefGVK = schema.GroupVersionKind{
	Group: "maas.opendatahub.io", Version: "v1alpha1", Kind: "MaaSModelRef",
}

var maasExternalModelRoutingAckGVK = schema.GroupVersionKind{
	Group: "maas.opendatahub.io", Version: "v1alpha1", Kind: "MaaSExternalModelRoutingAck",
}

var externalModelServingGatewayGVK = schema.GroupVersionKind{
	Group: "gateway.networking.k8s.io", Version: "v1", Kind: "Gateway",
}

var nativeServingProxyGVK = schema.GroupVersionKind{
	Group: "praxis.io", Version: "v1alpha1", Kind: "Proxy",
}

const nativeExternalModelRoutingAckFinalizer = "maas.opendatahub.io/native-externalmodel-ack-cleanup"

type nativeServingRevision struct {
	revision        string
	resourceVersion string
	sourceUID       string
	generation      int64
	current         bool
}

// nativeTenantRoutingServed reports whether every MaaSModelRef on this
// Gateway has acknowledged the current AIGC source revision and exact
// ExternalModel resourceVersion. The tenant-wide check matters because one
// credential collection pass can retire copies used by several models.
func (r *Reconciler) nativeTenantRoutingServed(ctx context.Context, gateway v1alpha1.NamespacedObjectReference) (bool, error) {
	present, served, err := r.nativeTenantServingState(ctx, gateway)
	return present && served, err
}

// nativeExternalModelRoutingReady reports whether MaaS has made this model's
// current native routing revision Ready. MaaSModelRef Phase=Ready requires the
// model's governance pairing, its admission to the routing snapshot, an
// Accepted Policy attached to the Proxy, and the exact Proxy revision serving.
// This per-model gate is separate from the tenant-wide acknowledgement used
// for credential collection and withdrawal cleanup.
func (r *Reconciler) nativeExternalModelRoutingReady(
	ctx context.Context,
	model *v1alpha1.ExternalModel,
	gateway v1alpha1.NamespacedObjectReference,
	routingRevision string,
) (bool, error) {
	if model == nil || model.Name == "" || model.Namespace == "" || gateway.Name == "" || gateway.Namespace == "" || routingRevision == "" {
		return false, nil
	}
	if r.APIReader == nil {
		return false, errors.New("APIReader is required to verify native ExternalModel serving readiness")
	}

	current := &v1alpha1.ExternalModel{}
	key := client.ObjectKeyFromObject(model)
	if err := r.APIReader.Get(ctx, key, current); err != nil {
		if apierrors.IsNotFound(err) || apiMeta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("read ExternalModel %s/%s before native Ready status: %w", key.Namespace, key.Name, err)
	}
	if current.UID != model.UID || current.Generation != model.Generation ||
		!current.DeletionTimestamp.IsZero() || current.Status.ObservedGeneration != current.Generation {
		return false, nil
	}
	factsCurrent := false
	for _, route := range current.Status.ResolvedRouting {
		if route.Name != gateway.Name || route.Namespace != gateway.Namespace {
			continue
		}
		if route.Revision == routingRevision && route.SourceUID == string(current.UID) && route.ObservedGeneration == current.Generation {
			factsCurrent = true
			break
		}
	}
	if !factsCurrent {
		return false, nil
	}
	readyCondition := apiMeta.FindStatusCondition(current.Status.Conditions, conditionReady)
	wasReady := readyCondition != nil && readyCondition.Status == "True"

	refs := &unstructured.UnstructuredList{}
	refs.SetGroupVersionKind(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"))
	if err := r.APIReader.List(ctx, refs, client.InNamespace(current.Namespace)); err != nil {
		if apiMeta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("list MaaSModelRefs for native ExternalModel %s/%s: %w", current.Namespace, current.Name, err)
	}

	matched := 0
	for i := range refs.Items {
		ref := &refs.Items[i]
		matchesGateway, err := nativeMaaSModelRefMatchesGateway(ref, current, gateway)
		if err != nil {
			return false, err
		}
		if !matchesGateway {
			continue
		}
		matched++
		ready, err := nativeMaaSModelRefServesRoutingRevision(ref, current, routingRevision, wasReady)
		if err != nil {
			return false, err
		}
		if !ready {
			return false, nil
		}
	}
	return matched > 0, nil
}

func nativeMaaSModelRefMatchesGateway(
	ref *unstructured.Unstructured,
	model *v1alpha1.ExternalModel,
	gateway v1alpha1.NamespacedObjectReference,
) (bool, error) {
	kind, _, kindErr := unstructured.NestedString(ref.Object, "spec", "modelRef", "kind")
	name, _, nameErr := unstructured.NestedString(ref.Object, "spec", "modelRef", "name")
	if kindErr != nil || nameErr != nil {
		return false, fmt.Errorf("read MaaSModelRef %s/%s modelRef identity for native Ready status", ref.GetNamespace(), ref.GetName())
	}
	if kind != "ExternalModel" || name != model.Name || !ref.GetDeletionTimestamp().IsZero() {
		return false, nil
	}
	gatewayName, _, _ := unstructured.NestedString(ref.Object, "status", "httpRouteGatewayName")
	gatewayNamespace, _, _ := unstructured.NestedString(ref.Object, "status", "httpRouteGatewayNamespace")
	return gatewayName == gateway.Name && gatewayNamespace == gateway.Namespace, nil
}

func nativeMaaSModelRefServesRoutingRevision(
	ref *unstructured.Unstructured,
	model *v1alpha1.ExternalModel,
	routingRevision string,
	externalModelWasReady bool,
) (bool, error) {
	phase, _, phaseErr := unstructured.NestedString(ref.Object, "status", "phase")
	servedRevision, _, revisionErr := unstructured.NestedString(ref.Object, "status", "servedExternalModelRoutingRevision")
	servedResourceVersion, _, resourceVersionErr := unstructured.NestedString(ref.Object, "status", "servedExternalModelRoutingResourceVersion")
	if phaseErr != nil || revisionErr != nil || resourceVersionErr != nil {
		return false, fmt.Errorf("read MaaSModelRef %s/%s native serving status", ref.GetNamespace(), ref.GetName())
	}
	if phase != "Ready" || servedRevision != routingRevision || !nativeMaaSModelRefReadyForCurrentGeneration(ref) {
		return false, nil
	}
	// Setting ExternalModel Ready itself changes metadata.resourceVersion.
	// Once the current source facts and revision have already been admitted
	// and the ExternalModel is Ready, that status-only version change must
	// not make readiness oscillate while MaaS refreshes its exact-version
	// acknowledgement. First publication still requires the exact version.
	if servedResourceVersion != model.ResourceVersion && !externalModelWasReady {
		return false, nil
	}
	return true, nil
}

// nativeMaaSModelRefReadyForCurrentGeneration prevents a stale Ready status
// from satisfying AIGC readiness after MaaSModelRef spec changes. MaaS writes
// the Ready condition with observedGeneration during reconciliation; the
// phase and serving-revision fields alone can remain from the previous spec
// until that reconcile completes.
func nativeMaaSModelRefReadyForCurrentGeneration(ref *unstructured.Unstructured) bool {
	if ref == nil || ref.GetGeneration() < 1 {
		return false
	}
	conditions, found, err := unstructured.NestedSlice(ref.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		typ, _, _ := unstructured.NestedString(condition, "type")
		status, _, _ := unstructured.NestedString(condition, "status")
		if typ != "Ready" || status != "True" {
			continue
		}
		observedGeneration, hasObserved, observedErr := unstructured.NestedInt64(condition, "observedGeneration")
		if observedErr == nil && hasObserved && observedGeneration == ref.GetGeneration() {
			return true
		}
	}
	return false
}

func (r *Reconciler) nativeTenantServingState(ctx context.Context, gateway v1alpha1.NamespacedObjectReference) (present, served bool, err error) {
	if gateway.Name == "" || gateway.Namespace == "" {
		return false, false, nil
	}
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}

	models := &unstructured.UnstructuredList{}
	models.SetGroupVersionKind(schema.GroupVersionKind{Group: "inference.opendatahub.io", Version: "v1alpha1", Kind: "ExternalModelList"})
	if err := reader.List(ctx, models); err != nil {
		return false, false, fmt.Errorf("list ExternalModels for native serving acknowledgement: %w", err)
	}
	routingByModel := make(map[string]nativeServingRevision)
	for i := range models.Items {
		model := &models.Items[i]
		routing, found, err := unstructured.NestedSlice(model.Object, "status", "resolvedRouting")
		if err != nil {
			return false, false, fmt.Errorf("read ExternalModel %s/%s resolvedRouting: %w", model.GetNamespace(), model.GetName(), err)
		}
		if !found {
			continue
		}
		for _, raw := range routing {
			entry, ok := raw.(map[string]any)
			if !ok {
				return false, false, fmt.Errorf("ExternalModel %s/%s has a malformed resolvedRouting entry", model.GetNamespace(), model.GetName())
			}
			name, _, _ := unstructured.NestedString(entry, "name")
			namespace, _, _ := unstructured.NestedString(entry, "namespace")
			if name != gateway.Name || namespace != gateway.Namespace {
				continue
			}
			present = true
			key := model.GetNamespace() + "/" + model.GetName()
			if _, exists := routingByModel[key]; exists {
				return false, false, fmt.Errorf("ExternalModel %s has duplicate resolvedRouting entries for Gateway %s/%s", key, gateway.Namespace, gateway.Name)
			}
			revision, _, _ := unstructured.NestedString(entry, "revision")
			sourceUID, _, _ := unstructured.NestedString(entry, "sourceUID")
			observed, observedFound, observedErr := unstructured.NestedInt64(entry, "observedGeneration")
			topObserved, topFound, topErr := unstructured.NestedInt64(model.Object, "status", "observedGeneration")
			current := revision != "" && sourceUID == string(model.GetUID()) &&
				observedFound && observedErr == nil && observed == model.GetGeneration() &&
				topFound && topErr == nil && topObserved == model.GetGeneration() &&
				model.GetResourceVersion() != ""
			routingByModel[key] = nativeServingRevision{
				revision: revision, resourceVersion: model.GetResourceVersion(), sourceUID: string(model.GetUID()),
				generation: model.GetGeneration(), current: current,
			}
		}
	}

	refs := &unstructured.UnstructuredList{}
	refs.SetGroupVersionKind(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"))
	if err := reader.List(ctx, refs); err != nil {
		if apiMeta.IsNoMatchError(err) {
			return present, false, nil
		}
		return false, false, fmt.Errorf("list MaaSModelRefs for native serving acknowledgement: %w", err)
	}

	refsByModel := make(map[string][]*unstructured.Unstructured)
	unmatchedRouteRef := false
	for i := range refs.Items {
		ref := &refs.Items[i]
		kind, _, kindErr := unstructured.NestedString(ref.Object, "spec", "modelRef", "kind")
		name, _, nameErr := unstructured.NestedString(ref.Object, "spec", "modelRef", "name")
		if kindErr != nil || nameErr != nil {
			return false, false, fmt.Errorf("read MaaSModelRef %s/%s modelRef identity", ref.GetNamespace(), ref.GetName())
		}
		if kind != "ExternalModel" || name == "" {
			continue
		}
		key := ref.GetNamespace() + "/" + name
		_, hasRouting := routingByModel[key]
		gatewayName, _, _ := unstructured.NestedString(ref.Object, "status", "httpRouteGatewayName")
		gatewayNamespace, _, _ := unstructured.NestedString(ref.Object, "status", "httpRouteGatewayNamespace")
		if !hasRouting && (gatewayName != gateway.Name || gatewayNamespace != gateway.Namespace) {
			continue
		}
		present = true
		if !hasRouting {
			unmatchedRouteRef = true
			continue
		}
		refsByModel[key] = append(refsByModel[key], ref)
	}

	if unmatchedRouteRef {
		return present, false, nil
	}
	served, err = r.nativeTenantRoutingAcknowledged(ctx, reader, gateway, routingByModel, refsByModel)
	return present, served, err
}

func (r *Reconciler) nativeTenantRoutingAcknowledged(
	ctx context.Context,
	reader client.Reader,
	gateway v1alpha1.NamespacedObjectReference,
	routingByModel map[string]nativeServingRevision,
	refsByModel map[string][]*unstructured.Unstructured,
) (bool, error) {
	acks := &unstructured.UnstructuredList{}
	acks.SetGroupVersionKind(maasExternalModelRoutingAckGVK.GroupVersion().WithKind("MaaSExternalModelRoutingAckList"))
	if err := reader.List(ctx, acks); err != nil && !apiMeta.IsNoMatchError(err) {
		return false, fmt.Errorf("list MaaSExternalModelRoutingAcks for native serving acknowledgement: %w", err)
	}
	acksByModel := make(map[string]*unstructured.Unstructured, len(acks.Items))
	for i := range acks.Items {
		ack := &acks.Items[i]
		modelName, _, _ := unstructured.NestedString(ack.Object, "spec", "externalModelRef", "name")
		gatewayName, _, _ := unstructured.NestedString(ack.Object, "spec", "gateway", "name")
		gatewayNamespace, _, _ := unstructured.NestedString(ack.Object, "spec", "gateway", "namespace")
		if modelName == "" || gatewayName != gateway.Name || gatewayNamespace != gateway.Namespace {
			continue
		}
		acksByModel[ack.GetNamespace()+"/"+modelName] = ack
	}

	matched := 0
	var currentGatewayUID string
	gatewayIdentityRead := false
	gatewayExists := false
	for key, current := range routingByModel {
		if !current.current {
			return false, nil
		}
		modelRefs := refsByModel[key]
		activeRefs := 0
		for _, ref := range modelRefs {
			if ref.GetDeletionTimestamp().IsZero() {
				activeRefs++
			}
		}
		if activeRefs > 0 {
			for _, ref := range modelRefs {
				if !ref.GetDeletionTimestamp().IsZero() {
					continue
				}
				if !nativeModelRefServingAckMatches(ref, current) {
					return false, nil
				}
			}
			matched++
			continue
		}
		if !gatewayIdentityRead {
			var gatewayErr error
			currentGatewayUID, gatewayExists, gatewayErr = nativeServingGatewayUID(ctx, reader, gateway)
			if gatewayErr != nil {
				return false, gatewayErr
			}
			gatewayIdentityRead = true
		}
		if !gatewayExists {
			return false, nil
		}
		ack := acksByModel[key]
		acknowledged, err := nativeExternalModelServingAckMatches(ctx, reader, ack, gateway, currentGatewayUID, current)
		if err != nil {
			return false, err
		}
		if !acknowledged {
			return false, nil
		}
		matched++
	}
	return matched > 0, nil
}

func nativeServingGatewayUID(
	ctx context.Context,
	reader client.Reader,
	ref v1alpha1.NamespacedObjectReference,
) (string, bool, error) {
	gateway := &unstructured.Unstructured{}
	gateway.SetGroupVersionKind(externalModelServingGatewayGVK)
	key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
	if err := reader.Get(ctx, key, gateway); err != nil {
		if apierrors.IsNotFound(err) || apiMeta.IsNoMatchError(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read Gateway %s/%s for native serving acknowledgement: %w", key.Namespace, key.Name, err)
	}
	uid := string(gateway.GetUID())
	return uid, uid != "", nil
}

func nativeModelRefServingAckMatches(ref *unstructured.Unstructured, current nativeServingRevision) bool {
	servedRevision, _, revisionErr := unstructured.NestedString(ref.Object, "status", "servedExternalModelRoutingRevision")
	servedResourceVersion, _, resourceVersionErr := unstructured.NestedString(ref.Object, "status", "servedExternalModelRoutingResourceVersion")
	return revisionErr == nil && resourceVersionErr == nil && servedRevision == current.revision && servedResourceVersion == current.resourceVersion
}

type nativeExternalModelAckIdentity struct {
	modelUID, gatewayName, gatewayNamespace, gatewayUID string
	sourceResourceVersion, sourceRevision               string
	sourceGeneration, proxyGeneration                   int64
	proxyName, proxyUID                                 string
	desiredRevision, publishedRevision, servingRevision string
	overlayDigest                                       string
	overlayGeneration, servingReplicas                  int64
}

type nativeServingProxyState struct {
	name, uid                                           string
	generation, observedGeneration                      int64
	desiredRevision, publishedRevision, servingRevision string
	desiredDigest, servingDigest                        string
	desiredOverlayGeneration, servingOverlayGeneration  int64
	servingReplicas                                     int64
	ready                                               bool
}

func nativeExternalModelServingAckMatches(
	ctx context.Context,
	reader client.Reader,
	ack *unstructured.Unstructured,
	gateway v1alpha1.NamespacedObjectReference,
	currentGatewayUID string,
	current nativeServingRevision,
) (bool, error) {
	if ack == nil || (!ack.GetDeletionTimestamp().IsZero() &&
		!slices.Contains(ack.GetFinalizers(), nativeExternalModelRoutingAckFinalizer)) {
		return false, nil
	}
	identity, valid := parseNativeExternalModelAckIdentity(ack, gateway, currentGatewayUID, current)
	if !valid {
		return false, nil
	}
	proxy, found, err := readNativeServingProxyState(ctx, reader, gateway.Namespace, identity.proxyName)
	if err != nil || !found {
		return false, err
	}
	return nativeServingProxyMatchesAck(proxy, identity), nil
}

func parseNativeExternalModelAckIdentity(
	ack *unstructured.Unstructured,
	gateway v1alpha1.NamespacedObjectReference,
	currentGatewayUID string,
	current nativeServingRevision,
) (nativeExternalModelAckIdentity, bool) {
	identity := nativeExternalModelAckIdentity{}
	var err error
	if identity.modelUID, _, err = unstructured.NestedString(ack.Object, "spec", "externalModelUID"); err != nil {
		return identity, false
	}
	if identity.gatewayName, _, err = unstructured.NestedString(ack.Object, "spec", "gateway", "name"); err != nil {
		return identity, false
	}
	if identity.gatewayNamespace, _, err = unstructured.NestedString(ack.Object, "spec", "gateway", "namespace"); err != nil {
		return identity, false
	}
	if identity.gatewayUID, _, err = unstructured.NestedString(ack.Object, "spec", "gatewayUID"); err != nil {
		return identity, false
	}
	if identity.sourceGeneration, _, err = unstructured.NestedInt64(ack.Object, "status", "observedSourceGeneration"); err != nil {
		return identity, false
	}
	if identity.sourceResourceVersion, _, err = unstructured.NestedString(ack.Object, "status", "observedSourceResourceVersion"); err != nil {
		return identity, false
	}
	if identity.sourceRevision, _, err = unstructured.NestedString(ack.Object, "status", "observedRoutingRevision"); err != nil {
		return identity, false
	}
	if identity.proxyGeneration, _, err = unstructured.NestedInt64(ack.Object, "status", "proxyGeneration"); err != nil {
		return identity, false
	}
	if identity.proxyName, _, err = unstructured.NestedString(ack.Object, "status", "proxyName"); err != nil {
		return identity, false
	}
	if identity.proxyUID, _, err = unstructured.NestedString(ack.Object, "status", "proxyUID"); err != nil {
		return identity, false
	}
	if identity.desiredRevision, _, err = unstructured.NestedString(ack.Object, "status", "proxyDesiredRevision"); err != nil {
		return identity, false
	}
	if identity.publishedRevision, _, err = unstructured.NestedString(ack.Object, "status", "proxyPublishedRevision"); err != nil {
		return identity, false
	}
	if identity.servingRevision, _, err = unstructured.NestedString(ack.Object, "status", "proxyServingRevision"); err != nil {
		return identity, false
	}
	if identity.overlayDigest, _, err = unstructured.NestedString(ack.Object, "status", "routingOverlayDigest"); err != nil {
		return identity, false
	}
	if identity.overlayGeneration, _, err = unstructured.NestedInt64(ack.Object, "status", "routingOverlayGeneration"); err != nil {
		return identity, false
	}
	if identity.servingReplicas, _, err = unstructured.NestedInt64(ack.Object, "status", "servingReplicas"); err != nil {
		return identity, false
	}
	valid := identity.modelUID == current.sourceUID && identity.gatewayName == gateway.Name &&
		identity.gatewayNamespace == gateway.Namespace && identity.gatewayUID != "" &&
		identity.gatewayUID == currentGatewayUID && identity.sourceGeneration == current.generation &&
		identity.sourceResourceVersion == current.resourceVersion && identity.sourceRevision == current.revision &&
		identity.proxyGeneration > 0 && identity.proxyName != "" && identity.proxyUID != "" &&
		identity.desiredRevision != "" && identity.desiredRevision == identity.publishedRevision &&
		identity.publishedRevision == identity.servingRevision && len(identity.overlayDigest) == 64 &&
		identity.overlayGeneration > 0 && identity.servingReplicas > 0
	return identity, valid
}

func readNativeServingProxyState(
	ctx context.Context,
	reader client.Reader,
	namespace, name string,
) (nativeServingProxyState, bool, error) {
	proxy := &unstructured.Unstructured{}
	proxy.SetGroupVersionKind(nativeServingProxyGVK)
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, proxy); err != nil {
		if apierrors.IsNotFound(err) || apiMeta.IsNoMatchError(err) {
			return nativeServingProxyState{}, false, nil
		}
		return nativeServingProxyState{}, false, fmt.Errorf("read live Praxis Proxy for native serving acknowledgement: %w", err)
	}
	state, present, err := nativeServingProxyStatus(proxy)
	if err != nil || !present {
		return state, false, err
	}
	return state, true, nil
}

func nativeServingProxyStatus(proxy *unstructured.Unstructured) (nativeServingProxyState, bool, error) {
	state := nativeServingProxyState{name: proxy.GetName(), uid: string(proxy.GetUID()), generation: proxy.GetGeneration()}
	fields := []struct {
		path []string
		dest *int64
	}{
		{path: []string{"observedGeneration"}, dest: &state.observedGeneration},
		{path: []string{"desiredRoutingOverlayGeneration"}, dest: &state.desiredOverlayGeneration},
		{path: []string{"servingRoutingOverlayGeneration"}, dest: &state.servingOverlayGeneration},
		{path: []string{"servingReplicas"}, dest: &state.servingReplicas},
	}
	present := true
	for _, field := range fields {
		value, found, err := unstructured.NestedInt64(proxy.Object, append([]string{"status"}, field.path...)...)
		if err != nil {
			return state, false, fmt.Errorf("read integer serving status from Praxis Proxy %s/%s: %w", proxy.GetNamespace(), proxy.GetName(), err)
		}
		if !found {
			present = false
		}
		*field.dest = value
	}
	var err error
	if state.desiredRevision, _, err = unstructured.NestedString(proxy.Object, "status", "desiredRevision"); err != nil {
		return state, false, fmt.Errorf("read desired revision from Praxis Proxy %s/%s: %w", proxy.GetNamespace(), proxy.GetName(), err)
	}
	if state.publishedRevision, _, err = unstructured.NestedString(proxy.Object, "status", "publishedRevision"); err != nil {
		return state, false, fmt.Errorf("read published revision from Praxis Proxy %s/%s: %w", proxy.GetNamespace(), proxy.GetName(), err)
	}
	if state.servingRevision, _, err = unstructured.NestedString(proxy.Object, "status", "servingRevision"); err != nil {
		return state, false, fmt.Errorf("read serving revision from Praxis Proxy %s/%s: %w", proxy.GetNamespace(), proxy.GetName(), err)
	}
	if state.desiredDigest, _, err = unstructured.NestedString(proxy.Object, "status", "desiredRoutingOverlayDigest"); err != nil {
		return state, false, fmt.Errorf("read desired overlay digest from Praxis Proxy %s/%s: %w", proxy.GetNamespace(), proxy.GetName(), err)
	}
	if state.servingDigest, _, err = unstructured.NestedString(proxy.Object, "status", "servingRoutingOverlayDigest"); err != nil {
		return state, false, fmt.Errorf("read serving overlay digest from Praxis Proxy %s/%s: %w", proxy.GetNamespace(), proxy.GetName(), err)
	}
	conditions, foundConditions, err := unstructured.NestedSlice(proxy.Object, "status", "conditions")
	if err != nil {
		return state, false, fmt.Errorf("read conditions from Praxis Proxy %s/%s: %w", proxy.GetNamespace(), proxy.GetName(), err)
	}
	present = present && foundConditions
	state.ready = nativeServingProxyReady(conditions, state.generation)
	return state, present, nil
}

func nativeServingProxyReady(conditions []any, generation int64) bool {
	for _, raw := range conditions {
		condition, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		conditionType, _, _ := unstructured.NestedString(condition, "type")
		status, _, _ := unstructured.NestedString(condition, "status")
		conditionGeneration, found, err := unstructured.NestedInt64(condition, "observedGeneration")
		if conditionType == "Ready" && status == "True" && found && err == nil && conditionGeneration == generation {
			return true
		}
	}
	return false
}

func nativeServingProxyMatchesAck(proxy nativeServingProxyState, ack nativeExternalModelAckIdentity) bool {
	return proxy.name == ack.proxyName && proxy.uid == ack.proxyUID &&
		proxy.generation == ack.proxyGeneration && proxy.observedGeneration == ack.proxyGeneration &&
		proxy.desiredRevision == ack.desiredRevision && proxy.publishedRevision == ack.publishedRevision &&
		proxy.servingRevision == ack.servingRevision && proxy.desiredDigest == ack.overlayDigest &&
		proxy.servingDigest == ack.overlayDigest && proxy.desiredOverlayGeneration == ack.overlayGeneration &&
		proxy.servingOverlayGeneration == ack.overlayGeneration && proxy.servingReplicas == ack.servingReplicas &&
		proxy.servingReplicas > 0 && proxy.ready
}

// nativeExternalModelRoutingServed checks the acknowledgement for one model
// only. Provider transport deletion is narrower than tenant-wide credential
// collection: an unrelated model or tenant must not keep this provider's
// finalizer blocked. The serving acknowledgement must still match the exact
// current routing revision and ExternalModel resourceVersion.
func (r *Reconciler) nativeExternalModelRoutingServed(
	ctx context.Context,
	namespace, name string,
	uid string,
	gateway v1alpha1.NamespacedObjectReference,
) (bool, error) {
	if namespace == "" || name == "" || uid == "" || gateway.Name == "" || gateway.Namespace == "" {
		return false, nil
	}
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	var model v1alpha1.ExternalModel
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &model); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("read ExternalModel %s/%s for provider withdrawal acknowledgement: %w", namespace, name, err)
	}
	if string(model.UID) != uid || model.ResourceVersion == "" || model.Status.ObservedGeneration != model.Generation {
		return false, nil
	}
	var revision string
	for _, routing := range model.Status.ResolvedRouting {
		if routing.NamespacedObjectReference != gateway {
			continue
		}
		if revision != "" {
			return false, fmt.Errorf("ExternalModel %s/%s has duplicate native routing for Gateway %s/%s",
				namespace, name, gateway.Namespace, gateway.Name)
		}
		if routing.SourceUID != uid || routing.ObservedGeneration != model.Generation || routing.Revision == "" {
			return false, nil
		}
		revision = routing.Revision
	}
	if revision == "" {
		return false, nil
	}

	refs := &unstructured.UnstructuredList{}
	refs.SetGroupVersionKind(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"))
	if err := reader.List(ctx, refs, client.InNamespace(namespace)); err != nil {
		if apiMeta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("list MaaSModelRefs in %s for provider withdrawal acknowledgement: %w", namespace, err)
	}
	active := 0
	for i := range refs.Items {
		ref := &refs.Items[i]
		kind, _, _ := unstructured.NestedString(ref.Object, "spec", "modelRef", "kind")
		modelName, _, _ := unstructured.NestedString(ref.Object, "spec", "modelRef", "name")
		if kind != "ExternalModel" || modelName != name {
			continue
		}
		if !ref.GetDeletionTimestamp().IsZero() {
			continue
		}
		active++
		servedRevision, _, revisionErr := unstructured.NestedString(ref.Object, "status", "servedExternalModelRoutingRevision")
		servedResourceVersion, _, resourceVersionErr := unstructured.NestedString(ref.Object, "status", "servedExternalModelRoutingResourceVersion")
		if revisionErr != nil || resourceVersionErr != nil {
			return false, fmt.Errorf("read MaaSModelRef %s/%s provider withdrawal acknowledgement", namespace, ref.GetName())
		}
		if servedRevision != revision || servedResourceVersion != model.ResourceVersion {
			return false, nil
		}
	}
	if active > 0 {
		return true, nil
	}
	// Once the last MaaSModelRef is deleted, MaaS retains a durable routing
	// acknowledgement for this ExternalModel/Gateway. Use the same live Gateway
	// and Proxy identity checks as tenant-wide credential collection; absence of
	// refs alone is never proof that the reduced snapshot is serving.
	key := namespace + "/" + name
	current := nativeServingRevision{
		revision: revision, resourceVersion: model.ResourceVersion, sourceUID: uid,
		generation: model.Generation, current: true,
	}
	return r.nativeTenantRoutingAcknowledged(ctx, reader, gateway,
		map[string]nativeServingRevision{key: current}, map[string][]*unstructured.Unstructured{key: nil})
}

// nativeCredentialCleanupReady reports whether any native routing facts or
// MaaSModelRef status point at this Gateway namespace and whether every such
// Gateway has an exact serving acknowledgement. Unverified native state keeps
// all credential copies during generic cleanup paths as well as the native
// reconcile path.
func (r *Reconciler) nativeCredentialCleanupReady(ctx context.Context, gatewayNamespace string) (bool, bool, error) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	gateways := make(map[string]v1alpha1.NamespacedObjectReference)
	models := &unstructured.UnstructuredList{}
	models.SetGroupVersionKind(schema.GroupVersionKind{Group: "inference.opendatahub.io", Version: "v1alpha1", Kind: "ExternalModelList"})
	if err := reader.List(ctx, models); err != nil {
		return false, false, fmt.Errorf("list ExternalModels for native credential cleanup gate: %w", err)
	}
	for i := range models.Items {
		routing, found, err := unstructured.NestedSlice(models.Items[i].Object, "status", "resolvedRouting")
		if err != nil {
			return false, false, fmt.Errorf("read ExternalModel %s/%s resolvedRouting for credential cleanup: %w", models.Items[i].GetNamespace(), models.Items[i].GetName(), err)
		}
		if !found {
			continue
		}
		for _, raw := range routing {
			entry, ok := raw.(map[string]any)
			if !ok {
				return false, false, fmt.Errorf("ExternalModel %s/%s has a malformed resolvedRouting entry", models.Items[i].GetNamespace(), models.Items[i].GetName())
			}
			name, _, _ := unstructured.NestedString(entry, "name")
			namespace, _, _ := unstructured.NestedString(entry, "namespace")
			if namespace != gatewayNamespace {
				continue
			}
			if name == "" {
				return true, false, nil
			}
			gateways[name+"/"+namespace] = v1alpha1.NamespacedObjectReference{Name: name, Namespace: namespace}
		}
	}

	refs := &unstructured.UnstructuredList{}
	refs.SetGroupVersionKind(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"))
	if err := reader.List(ctx, refs); err != nil {
		if !apiMeta.IsNoMatchError(err) {
			return false, false, fmt.Errorf("list MaaSModelRefs for native credential cleanup gate: %w", err)
		}
	} else {
		for i := range refs.Items {
			name, _, _ := unstructured.NestedString(refs.Items[i].Object, "status", "httpRouteGatewayName")
			namespace, _, _ := unstructured.NestedString(refs.Items[i].Object, "status", "httpRouteGatewayNamespace")
			if namespace != gatewayNamespace {
				continue
			}
			if name == "" {
				return true, false, nil
			}
			gateways[name+"/"+namespace] = v1alpha1.NamespacedObjectReference{Name: name, Namespace: namespace}
		}
	}
	if len(gateways) == 0 {
		return false, false, nil
	}
	for _, gateway := range gateways {
		present, served, err := r.nativeTenantServingState(ctx, gateway)
		if err != nil {
			return true, false, err
		}
		if !present || !served {
			return true, false, nil
		}
	}
	return true, true, nil
}

// collectNativeCredentialCopiesAfterServingAck leaves all credential copies
// untouched until MaaS reports the current routing revisions for this Gateway.
func (r *Reconciler) collectNativeCredentialCopiesAfterServingAck(
	ctx context.Context,
	gateway v1alpha1.NamespacedObjectReference,
	desiredCopies []credentialCopy,
) (bool, error) {
	served, err := r.nativeTenantRoutingServed(ctx, gateway)
	if err != nil || !served {
		return served, err
	}
	if err := r.gcTenantStateWithNativeCredentialCopies(ctx, gateway.Namespace, nil, nil, desiredCopies); err != nil {
		return false, fmt.Errorf("collect stale native provider credentials: %w", err)
	}
	return true, nil
}
