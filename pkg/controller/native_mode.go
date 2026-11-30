package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/inference/v1alpha1"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/resolver"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/tenant"
)

const (
	reasonNativeRoutingResolved  = "NativeRoutingResolved"
	reasonNativeRoutingPending   = "NativeRoutingPending"
	reasonNativeRoutingWithdrawn = "NativeRoutingWithdrawn"
	reasonNativeLegacyRoutes     = "NativeLegacyRoutesPresent"
)

// reconcileNativeHomeModel publishes validated provider facts for MaaS to
// consume. MaaS owns the Proxy, Policy, and ingress route in native mode, so
// AIGC does not publish an ExtProc overlay or per-model HTTPRoute here.
func (r *Reconciler) reconcileNativeHomeModel(
	ctx context.Context,
	req reconcile.Request,
	model *v1alpha1.ExternalModel,
	tenantContext modelTenantContext,
	set *resolver.ResolvedRouteSet,
	previouslyResolvedRevoked bool,
	report modelStatusReporter,
) (reconcile.Result, error) {
	if len(model.Spec.GatewayRefs) != 0 {
		return reconcile.Result{}, report(false, reasonNativeLegacyRoutes,
			"native Praxis currently accepts tenant-local ExternalModels without gatewayRefs", nil, nil)
	}

	gateway := v1alpha1.NamespacedObjectReference{
		Name: tenantContext.gatewayName, Namespace: tenantContext.gatewayNamespace,
	}
	legacyRoutes, err := r.nativeLegacyRoutesPresent(ctx, req.Namespace)
	if err != nil {
		return reconcile.Result{}, err
	}
	if legacyRoutes {
		return reconcile.Result{}, report(false, reasonNativeLegacyRoutes,
			"native Praxis will not remove or bypass existing AIGC routes; complete a separately approved serving cutover first", nil, nil)
	}

	routes := resolvedRoutesFor(set, model.Namespace+"/"+model.Name)
	withdrawn, withdrawalMessage := nativeModelExplicitlyWithdrawn(model, set)
	if len(routes) == 0 && !withdrawn && previouslyResolvedRevoked {
		withdrawn = true
		withdrawalMessage = "previously resolved cross-namespace provider reference is no longer permitted; publishing an empty routing revision"
	}
	if len(routes) == 0 && !withdrawn {
		return reconcile.Result{}, report(false, reasonProviderNotReady,
			"no validated provider route is available for native Praxis", nil, nil)
	}

	// Provider credentials must be projected in the platform Gateway
	// namespace, where MaaS places the dedicated Praxis workload identity.
	localized := append([]resolver.Route(nil), routes...)
	copies := localizeRoutes(gateway.Namespace, localized)
	state := attachedModel{model: model, copies: copies}
	home := attachmentTenant{
		namespace: gateway.Namespace,
		tenantID:  tenant.ID(tenantContext.aitenant.GetName()),
		gateway:   gateway,
	}
	if len(copies) > 0 {
		if err := r.applyCredentialCopies(ctx, state, home); err != nil {
			return reconcile.Result{}, err
		}
	}

	if valid, err := r.livePraxisBeforeWrite(ctx, req.Namespace, tenantContext); err != nil {
		return reconcile.Result{}, err
	} else if !valid {
		return reconcile.Result{Requeue: true}, nil
	}
	routing, err := r.resolvedRoutingStatus(ctx, model, gateway, gateway.Namespace, localized, copies)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("resolve native provider facts: %w", err)
	}
	if routing == nil {
		return reconcile.Result{}, report(false, reasonProviderNotReady,
			"ExternalModel identity is not persisted yet; native provider facts are unavailable", nil, nil)
	}

	// Clean controller-owned legacy auxiliary state only after confirming that
	// no per-model or attached route is active for this tenant namespace.
	if err := r.deleteExternalModelRouteFiltersForTenant(ctx, req.Namespace); err != nil {
		return reconcile.Result{}, err
	}
	if err := r.deleteLegacyExternalModelRouteFilter(ctx, tenant.ID(tenantContext.aitenant.GetName())); err != nil {
		return reconcile.Result{}, err
	}
	if err := r.cleanupModelTransport(ctx, req.Namespace, nil); err != nil {
		return reconcile.Result{}, err
	}
	if err := r.deleteOwnedOverlayConfigMap(ctx, req.Namespace); err != nil {
		return reconcile.Result{}, err
	}

	ready := false
	reason := reasonNativeRoutingPending
	message := fmt.Sprintf("waiting for MaaS to serve and authorize native routing revision %s", routing.Revision)
	if withdrawn {
		reason = reasonNativeRoutingWithdrawn
		message = withdrawalMessage
	} else {
		ready, err = r.nativeExternalModelRoutingReady(ctx, model, gateway, routing.Revision)
		if err != nil {
			return reconcile.Result{}, err
		}
		if ready {
			reason = reasonNativeRoutingResolved
			message = fmt.Sprintf("MaaS is serving native provider facts revision %s with model authorization ready", routing.Revision)
		} else {
			// Publish current, validated facts while the ExternalModel remains
			// Pending. MaaS consumes resolvedRouting regardless of this Ready
			// condition, so waiting here does not create a publication cycle.
			if err := report(false, reason, message, nil, routing); err != nil {
				return reconcile.Result{}, err
			}
			// The status write above may itself have been the last input MaaS
			// needed. Re-read the API and accept the acknowledgement only after
			// the exact source and routing revision are visible there.
			ready, err = r.nativeExternalModelRoutingReady(ctx, model, gateway, routing.Revision)
			if err != nil {
				return reconcile.Result{}, err
			}
			if ready {
				reason = reasonNativeRoutingResolved
				message = fmt.Sprintf("MaaS is serving native provider facts revision %s with model authorization ready", routing.Revision)
			}
		}
	}
	if ready || withdrawn {
		if err := report(ready, reason, message, nil, routing); err != nil {
			return reconcile.Result{}, err
		}
	}
	// AIGC status is desired input to MaaS, not proof that the corresponding
	// native Proxy revision has reached service. Retain stale credential copies
	// until MaaS acknowledges this exact revision after its desired, published,
	// and serving revisions match. The timed requeue covers clusters where the
	// MaaSModelRef status watch is not available to this controller.
	desiredCopies := localizeRoutes(gateway.Namespace, set.Routes())
	served, err := r.collectNativeCredentialCopiesAfterServingAck(ctx, gateway, desiredCopies)
	if err != nil {
		return reconcile.Result{}, err
	}
	if after := nativeModelServingRequeueAfter(ready, served); after > 0 {
		return reconcile.Result{RequeueAfter: after}, nil
	}
	// The desired set protects credentials for other home models that are still
	// being reconciled and have not published their status yet.
	return reconcile.Result{}, nil
}

// nativeModelServingRequeueAfter keeps checking a model's own Ready gate even
// after the tenant-wide serving acknowledgement becomes current. The two
// observations can become true in separate reconciliations; stopping after the
// serving acknowledgement would leave a model Pending if that acknowledgement
// arrived just after nativeExternalModelRoutingReady returned false.
func nativeModelServingRequeueAfter(ready, served bool) time.Duration {
	if ready && served {
		return 0
	}
	return attachmentRequeueInterval
}

// nativeModelHasResolvedDeniedReference identifies a provider reference that
// AIGC previously resolved for this ExternalModel generation and that the
// current resolver now marks as not permitted. Native routing is published by
// MaaS, so there is no AIGC overlay left to use as the prior-serving record.
// Requiring the same source UID, generation, selected Gateway, provider name,
// and namespace avoids treating a newly invalid model update as a withdrawal.
func nativeModelHasResolvedDeniedReference(
	model *v1alpha1.ExternalModel,
	set *resolver.ResolvedRouteSet,
	gateway v1alpha1.NamespacedObjectReference,
) bool {
	if model == nil || set == nil || model.UID == "" || model.Generation < 1 || gateway.Name == "" || gateway.Namespace == "" {
		return false
	}
	var prior *v1alpha1.ExternalModelResolvedRoutingStatus
	for i := range model.Status.ResolvedRouting {
		snapshot := &model.Status.ResolvedRouting[i]
		if snapshot.Name == gateway.Name && snapshot.Namespace == gateway.Namespace &&
			snapshot.SourceUID == string(model.UID) && snapshot.ObservedGeneration == model.Generation {
			prior = snapshot
			break
		}
	}
	if prior == nil {
		return false
	}

	modelRef := model.Namespace + "/" + model.Name
	var modelRoutes *resolver.ModelRoutes
	for i := range set.Models {
		if set.Models[i].ModelRef == modelRef {
			modelRoutes = &set.Models[i]
			break
		}
	}
	if modelRoutes == nil {
		return false
	}

	denied := make(map[types.NamespacedName]bool)
	for _, skip := range modelRoutes.Skips {
		if skip.Reason != resolver.SkipRefNotPermitted {
			continue
		}
		for _, ref := range model.Spec.ExternalProviderRefs {
			providerNamespace := ref.Ref.Namespace
			if providerNamespace == "" {
				providerNamespace = model.Namespace
			}
			if providerNamespace != model.Namespace && ref.Ref.Name == skip.ProviderRef {
				denied[types.NamespacedName{Namespace: providerNamespace, Name: ref.Ref.Name}] = true
			}
		}
	}
	for _, provider := range prior.Providers {
		providerNamespace := provider.Provider.Namespace
		if providerNamespace == "" {
			providerNamespace = model.Namespace
		}
		if denied[types.NamespacedName{Namespace: providerNamespace, Name: provider.Provider.Name}] {
			return true
		}
	}
	return false
}

// nativeModelExplicitlyWithdrawn distinguishes an intentional empty route
// set from missing, invalid, or unready provider inputs. Only an empty
// providerRef list or an all-zero-weight binding set authorizes the native
// consumer to remove the last-known serving candidate.
func nativeModelExplicitlyWithdrawn(model *v1alpha1.ExternalModel, set *resolver.ResolvedRouteSet) (bool, string) {
	if model == nil {
		return false, ""
	}
	if len(model.Spec.ExternalProviderRefs) == 0 {
		return true, "all ExternalModel provider references were explicitly removed"
	}
	modelRef := model.Namespace + "/" + model.Name
	if explicitlyWeightDisabledModels(set)[modelRef] {
		return true, "all ExternalModel provider references are explicitly disabled by weight"
	}
	return false, ""
}

func allNativeModelsExplicitlyWithdrawn(set *resolver.ResolvedRouteSet, models []*v1alpha1.ExternalModel) bool {
	if set == nil || len(models) == 0 || len(set.Models) != len(models) {
		return false
	}
	byRef := make(map[string]*v1alpha1.ExternalModel, len(models))
	for _, model := range models {
		if model != nil {
			byRef[model.Namespace+"/"+model.Name] = model
		}
	}
	for _, routes := range set.Models {
		if len(routes.Routes) != 0 {
			return false
		}
		model := byRef[routes.ModelRef]
		if model == nil {
			return false
		}
		if withdrawn, _ := nativeModelExplicitlyWithdrawn(model, set); !withdrawn {
			return false
		}
	}
	return true
}

// nativeLegacyRoutesPresent is a migration fence. AIGC must not withdraw a
// legacy model route until MaaS has a native serving revision to cut over to.
// This first native lane refuses such a tenant and leaves its current route in
// place; new native tenants have no AIGC routes to begin with.
func (r *Reconciler) nativeLegacyRoutesPresent(ctx context.Context, namespace string) (bool, error) {
	if r.APIReader == nil {
		return false, errors.New("APIReader is required to verify live legacy routes before native Praxis publication")
	}
	routes := &unstructured.UnstructuredList{}
	routes.SetGroupVersionKind(schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRouteList"})
	if err := r.APIReader.List(ctx, routes, client.InNamespace(namespace), client.MatchingLabels{"app.kubernetes.io/managed-by": "ai-gateway-controller"}); err != nil {
		return false, fmt.Errorf("list legacy ExternalModel HTTPRoutes in %s: %w", namespace, err)
	}
	for i := range routes.Items {
		if routes.Items[i].GetLabels()["inference.opendatahub.io/external-model"] != "" {
			return true, nil
		}
	}
	attachments, err := r.listAttachmentRoutes(ctx, r.APIReader, client.MatchingLabels{tenant.LabelAttachmentTenant: namespace})
	if err != nil {
		return false, err
	}
	return len(attachments) > 0, nil
}
