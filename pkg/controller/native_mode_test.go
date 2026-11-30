package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/inference/v1alpha1"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/resolver"
)

func TestNativeModelExplicitWithdrawalRequiresIntentionalEmptyInputs(t *testing.T) {
	modelRef := "tenant/chat"
	newModel := func() *v1alpha1.ExternalModel {
		zero := 0
		return &v1alpha1.ExternalModel{ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: "tenant"}, Spec: v1alpha1.ExternalModelSpec{
			ExternalProviderRefs: []v1alpha1.ExternalProviderRef{
				{Ref: v1alpha1.ExternalProviderReference{Name: "provider-a"}, Weight: &zero},
				{Ref: v1alpha1.ExternalProviderReference{Name: "provider-b"}, Weight: &zero},
			},
		}}
	}

	t.Run("removed all provider references", func(t *testing.T) {
		model := newModel()
		model.Spec.ExternalProviderRefs = nil
		if withdrawn, _ := nativeModelExplicitlyWithdrawn(model, &resolver.ResolvedRouteSet{}); !withdrawn {
			t.Fatal("empty provider reference list was not treated as an explicit withdrawal")
		}
	})
	t.Run("all bindings explicitly disabled", func(t *testing.T) {
		model := newModel()
		set := &resolver.ResolvedRouteSet{Models: []resolver.ModelRoutes{{
			ModelRef: modelRef,
			Skips: []resolver.Skip{
				{ModelRef: modelRef, ProviderRef: "provider-a", Reason: resolver.SkipWeightDisabled},
				{ModelRef: modelRef, ProviderRef: "provider-b", Reason: resolver.SkipWeightDisabled},
			},
		}}}
		if withdrawn, _ := nativeModelExplicitlyWithdrawn(model, set); !withdrawn {
			t.Fatal("all-zero-weight provider bindings were not treated as an explicit withdrawal")
		}
	})
	t.Run("unready provider retains last-known state", func(t *testing.T) {
		model := newModel()
		model.Spec.ExternalProviderRefs[0].Weight = nil
		set := &resolver.ResolvedRouteSet{Models: []resolver.ModelRoutes{{
			ModelRef: modelRef,
			Skips:    []resolver.Skip{{ModelRef: modelRef, ProviderRef: "provider-a", Reason: resolver.SkipProviderNotReady}},
		}}}
		if withdrawn, _ := nativeModelExplicitlyWithdrawn(model, set); withdrawn {
			t.Fatal("an unready provider was treated as an explicit withdrawal")
		}
	})
}

func TestNativeModelServingRequeuesUntilModelAndTenantAreReady(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ready  bool
		served bool
		want   time.Duration
	}{
		{name: "model readiness pending after exact tenant acknowledgement", served: true, want: attachmentRequeueInterval},
		{name: "tenant acknowledgement pending", ready: true, want: attachmentRequeueInterval},
		{name: "both pending", want: attachmentRequeueInterval},
		{name: "both ready", ready: true, served: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := nativeModelServingRequeueAfter(tc.ready, tc.served); got != tc.want {
				t.Fatalf("requeue delay = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestNativeRoutingPendingKeepsExternalModelPending(t *testing.T) {
	r, model := reconcilerFixture(t)

	if err := r.updateModelStatus(context.Background(), model, false, reasonNativeRoutingPending,
		"waiting for MaaS to serve the native routing revision", nil, nil); err != nil {
		t.Fatalf("update native ExternalModel status: %v", err)
	}

	got := getModel(t, r, model)
	if got.Status.Phase != modelPhasePending || readyReason(got) != reasonNativeRoutingPending {
		t.Fatalf("native model awaiting MaaS serving acknowledgement = %#v; want Pending with reason %s",
			got.Status, reasonNativeRoutingPending)
	}
}

func TestNativeModelHasResolvedDeniedReferenceRequiresCurrentMatchingIdentity(t *testing.T) {
	model := &v1alpha1.ExternalModel{ObjectMeta: metav1.ObjectMeta{
		Name: "chat", Namespace: "tenant", UID: types.UID("model-uid"), Generation: 4,
	}, Spec: v1alpha1.ExternalModelSpec{ExternalProviderRefs: []v1alpha1.ExternalProviderRef{{
		Ref: v1alpha1.ExternalProviderReference{Namespace: "shared", Name: "provider-a"},
	}}}}
	gateway := v1alpha1.NamespacedObjectReference{Name: "gateway", Namespace: "gateway-system"}
	model.Status.ResolvedRouting = []v1alpha1.ExternalModelResolvedRoutingStatus{{
		NamespacedObjectReference: gateway,
		ObservedGeneration:        model.Generation,
		SourceUID:                 string(model.UID),
		Providers: []v1alpha1.ExternalModelResolvedProviderStatus{{
			Provider: v1alpha1.NamespacedObjectReference{Name: "provider-a", Namespace: "shared"},
		}},
	}}
	denied := &resolver.ResolvedRouteSet{Models: []resolver.ModelRoutes{{
		ModelRef: "tenant/chat",
		Skips:    []resolver.Skip{{ModelRef: "tenant/chat", ProviderRef: "provider-a", Reason: resolver.SkipRefNotPermitted}},
	}}}

	if !nativeModelHasResolvedDeniedReference(model, denied, gateway) {
		t.Fatal("previously resolved provider denied by the current ReferenceGrant was not identified")
	}

	stale := model.DeepCopy()
	stale.Status.ResolvedRouting[0].ObservedGeneration--
	if nativeModelHasResolvedDeniedReference(stale, denied, gateway) {
		t.Fatal("a prior ExternalModel generation was treated as a current provider revocation")
	}

	wrongProvider := &resolver.ResolvedRouteSet{Models: []resolver.ModelRoutes{{
		ModelRef: "tenant/chat",
		Skips:    []resolver.Skip{{ModelRef: "tenant/chat", ProviderRef: "other-provider", Reason: resolver.SkipRefNotPermitted}},
	}}}
	if nativeModelHasResolvedDeniedReference(model, wrongProvider, gateway) {
		t.Fatal("a different provider reference was treated as the previously resolved provider")
	}

	unready := &resolver.ResolvedRouteSet{Models: []resolver.ModelRoutes{{
		ModelRef: "tenant/chat",
		Skips:    []resolver.Skip{{ModelRef: "tenant/chat", ProviderRef: "provider-a", Reason: resolver.SkipProviderNotReady}},
	}}}
	if nativeModelHasResolvedDeniedReference(model, unready, gateway) {
		t.Fatal("an unready provider was treated as a ReferenceGrant revocation")
	}
}

func TestAllNativeModelsExplicitlyWithdrawnRejectsUnreadySibling(t *testing.T) {
	zero := 0
	first := &v1alpha1.ExternalModel{ObjectMeta: testExternalModelObjectMeta("chat-a"), Spec: v1alpha1.ExternalModelSpec{
		ExternalProviderRefs: []v1alpha1.ExternalProviderRef{{Ref: v1alpha1.ExternalProviderReference{Name: "provider-a"}, Weight: &zero}},
	}}
	second := &v1alpha1.ExternalModel{ObjectMeta: testExternalModelObjectMeta("chat-b"), Spec: v1alpha1.ExternalModelSpec{
		ExternalProviderRefs: []v1alpha1.ExternalProviderRef{{Ref: v1alpha1.ExternalProviderReference{Name: "provider-b"}}},
	}}
	set := &resolver.ResolvedRouteSet{Models: []resolver.ModelRoutes{
		{ModelRef: "tenant/chat-a", Skips: []resolver.Skip{{ModelRef: "tenant/chat-a", ProviderRef: "provider-a", Reason: resolver.SkipWeightDisabled}}},
		{ModelRef: "tenant/chat-b", Skips: []resolver.Skip{{ModelRef: "tenant/chat-b", ProviderRef: "provider-b", Reason: resolver.SkipProviderNotReady}}},
	}}
	if allNativeModelsExplicitlyWithdrawn(set, []*v1alpha1.ExternalModel{first, second}) {
		t.Fatal("one unready sibling was hidden by another model's explicit withdrawal")
	}
	second.Spec.ExternalProviderRefs = nil
	set.Models[1].Skips = nil
	if !allNativeModelsExplicitlyWithdrawn(set, []*v1alpha1.ExternalModel{first, second}) {
		t.Fatal("all models with empty or disabled bindings should be recognized as an intentional empty set")
	}
}

func TestNativeLegacyRoutesPresentUsesLiveAPIReader(t *testing.T) {
	scheme := controllerTestScheme(t)
	routeGVK := schema.GroupVersionKind{Group: "gateway.networking.k8s.io", Version: "v1", Kind: "HTTPRoute"}
	scheme.AddKnownTypeWithName(routeGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(routeGVK.GroupVersion().WithKind("HTTPRouteList"), &unstructured.UnstructuredList{})

	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(routeGVK)
	route.SetNamespace("tenant")
	route.SetName("legacy-externalmodel-route")
	route.SetLabels(map[string]string{
		"app.kubernetes.io/managed-by":            "ai-gateway-controller",
		"inference.opendatahub.io/external-model": "chat",
	})

	cached := fake.NewClientBuilder().WithScheme(scheme).Build()
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(route).Build()
	reconciler := &Reconciler{Client: cached, APIReader: live}

	present, err := reconciler.nativeLegacyRoutesPresent(context.Background(), "tenant")
	if err != nil {
		t.Fatalf("check live legacy routes: %v", err)
	}
	if !present {
		t.Fatal("cache miss allowed native publication while the live API still has a legacy route")
	}

	reconciler.APIReader = nil
	if present, err := reconciler.nativeLegacyRoutesPresent(context.Background(), "tenant"); err == nil || present {
		t.Fatalf("missing APIReader result = (%t, %v), want fail-closed error", present, err)
	}
}

func testExternalModelObjectMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: "tenant"}
}
