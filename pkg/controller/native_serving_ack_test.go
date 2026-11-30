package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/inference/v1alpha1"
)

const testNativeRoutingRevision = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type listCountingClient struct {
	client.Client
	lists int
	err   error
}

func (c *listCountingClient) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	c.lists++
	return c.err
}

func TestNativeCredentialCollectionWaitsForExactMaaSServingRevision(t *testing.T) {
	ctx := context.Background()
	model := nativeServingAckExternalModel("public-chat")
	ref := nativeServingAckModelRef("public-chat-ref", model.Name, "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", "17")
	scheme := controllerTestScheme(t)
	scheme.AddKnownTypeWithName(maasModelRefGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"), &unstructured.UnstructuredList{})
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, ref).Build()
	listErr := errors.New("credential GC must wait")
	gcClient := &listCountingClient{err: listErr}
	r := &Reconciler{Client: gcClient, APIReader: reader}

	collected, err := r.collectNativeCredentialCopiesAfterServingAck(ctx, v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"}, nil)
	if err != nil || collected {
		t.Fatalf("stale MaaS acknowledgement returned (%v, %v), want (false, nil)", collected, err)
	}
	if gcClient.lists != 0 {
		t.Fatalf("credential GC ran %d list operations before the Proxy serving acknowledgement", gcClient.lists)
	}

	if err := unstructured.SetNestedField(ref.Object, testNativeRoutingRevision, "status", "servedExternalModelRoutingRevision"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(ref.Object, "16", "status", "servedExternalModelRoutingResourceVersion"); err != nil {
		t.Fatal(err)
	}
	if err := reader.Update(ctx, ref); err != nil {
		t.Fatalf("update stale resourceVersion acknowledgement: %v", err)
	}
	collected, err = r.collectNativeCredentialCopiesAfterServingAck(ctx, v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"}, nil)
	if err != nil || collected {
		t.Fatalf("stale ExternalModel resourceVersion returned (%v, %v), want (false, nil)", collected, err)
	}
	if gcClient.lists != 0 {
		t.Fatalf("credential GC ran %d list operations with a stale ExternalModel resourceVersion", gcClient.lists)
	}
	if err := unstructured.SetNestedField(ref.Object, model.ResourceVersion, "status", "servedExternalModelRoutingResourceVersion"); err != nil {
		t.Fatal(err)
	}
	if err := reader.Update(ctx, ref); err != nil {
		t.Fatalf("update MaaS serving acknowledgement: %v", err)
	}
	collected, err = r.collectNativeCredentialCopiesAfterServingAck(ctx, v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"}, nil)
	if collected || !errors.Is(err, listErr) {
		t.Fatalf("current MaaS acknowledgement returned (%v, %v), want GC attempted and injected error returned", collected, err)
	}
	if gcClient.lists != 1 {
		t.Fatalf("credential GC list operations = %d, want one after exact serving acknowledgement", gcClient.lists)
	}
}

func TestNativeExternalModelReadinessWaitsForCurrentMaaSModelRefServingAck(t *testing.T) {
	ctx := context.Background()
	model := nativeServingAckExternalModel("public-chat")
	gateway := v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"}
	ref := nativeServingAckModelRef("public-chat-ref", model.Name, testNativeRoutingRevision, model.ResourceVersion)
	ref.SetGeneration(1)
	if err := unstructured.SetNestedField(ref.Object, "Ready", "status", "phase"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(ref.Object, []any{map[string]any{
		"type": "Ready", "status": "True", "observedGeneration": int64(1),
	}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	scheme := controllerTestScheme(t)
	scheme.AddKnownTypeWithName(maasModelRefGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"), &unstructured.UnstructuredList{})
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, ref).Build()
	r := &Reconciler{APIReader: reader}

	ready, err := r.nativeExternalModelRoutingReady(ctx, model, gateway, testNativeRoutingRevision)
	if err != nil || !ready {
		t.Fatalf("exact current MaaS serving acknowledgement returned (%v, %v), want (true, nil)", ready, err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*unstructured.Unstructured)
	}{
		{name: "pending MaaS phase", mutate: func(ref *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(ref.Object, "Pending", "status", "phase"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "stale routing revision", mutate: func(ref *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(ref.Object, "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", "status", "servedExternalModelRoutingRevision"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "stale source resourceVersion before first Ready", mutate: func(ref *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(ref.Object, "16", "status", "servedExternalModelRoutingResourceVersion"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fresh := &unstructured.Unstructured{}
			fresh.SetGroupVersionKind(maasModelRefGVK)
			if err := reader.Get(ctx, client.ObjectKeyFromObject(ref), fresh); err != nil {
				t.Fatalf("get current MaaSModelRef before mutation: %v", err)
			}
			tc.mutate(fresh)
			if err := reader.Update(ctx, fresh); err != nil {
				t.Fatalf("update MaaSModelRef: %v", err)
			}
			ready, err := r.nativeExternalModelRoutingReady(ctx, model, gateway, testNativeRoutingRevision)
			if err != nil || ready {
				t.Fatalf("MaaS status returned (%v, %v), want (false, nil)", ready, err)
			}
			if err := unstructured.SetNestedField(fresh.Object, "Ready", "status", "phase"); err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedField(fresh.Object, testNativeRoutingRevision, "status", "servedExternalModelRoutingRevision"); err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedField(fresh.Object, model.ResourceVersion, "status", "servedExternalModelRoutingResourceVersion"); err != nil {
				t.Fatal(err)
			}
			if err := reader.Update(ctx, fresh); err != nil {
				t.Fatalf("restore exact MaaS serving acknowledgement: %v", err)
			}
		})
	}

	// AIGC's own Ready status update changes the ExternalModel resourceVersion.
	// Permit the already-Ready, same-routing-revision acknowledgement to remain
	// stable while MaaS refreshes its resourceVersion observation.
	model.Status.Conditions = append(model.Status.Conditions, metav1.Condition{
		Type: conditionReady, Status: metav1.ConditionTrue, Reason: reasonNativeRoutingResolved,
		ObservedGeneration: model.Generation,
	})
	if err := reader.Update(ctx, model); err != nil {
		t.Fatalf("mark ExternalModel Ready for status-only version transition: %v", err)
	}
	currentRef := &unstructured.Unstructured{}
	currentRef.SetGroupVersionKind(maasModelRefGVK)
	if err := reader.Get(ctx, client.ObjectKeyFromObject(ref), currentRef); err != nil {
		t.Fatalf("get current MaaSModelRef before stale acknowledgement update: %v", err)
	}
	if err := unstructured.SetNestedField(currentRef.Object, "16", "status", "servedExternalModelRoutingResourceVersion"); err != nil {
		t.Fatal(err)
	}
	if err := reader.Update(ctx, currentRef); err != nil {
		t.Fatalf("write prior exact-revision acknowledgement: %v", err)
	}
	ready, err = r.nativeExternalModelRoutingReady(ctx, model, gateway, testNativeRoutingRevision)
	if err != nil || !ready {
		t.Fatalf("same-revision acknowledgement after ExternalModel Ready status update returned (%v, %v), want (true, nil)", ready, err)
	}
}

func TestNativeExternalModelReadinessRejectsStaleMaaSModelRefGeneration(t *testing.T) {
	ctx := context.Background()
	model := nativeServingAckExternalModel("public-chat")
	ref := nativeServingAckModelRef("public-chat-ref", model.Name, testNativeRoutingRevision, model.ResourceVersion)
	ref.SetGeneration(2)
	if err := unstructured.SetNestedField(ref.Object, "Ready", "status", "phase"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedSlice(ref.Object, []any{map[string]any{
		"type": "Ready", "status": "True", "observedGeneration": int64(1),
	}}, "status", "conditions"); err != nil {
		t.Fatal(err)
	}
	scheme := controllerTestScheme(t)
	scheme.AddKnownTypeWithName(maasModelRefGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"), &unstructured.UnstructuredList{})
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, ref).Build()
	r := &Reconciler{APIReader: reader}
	ready, err := r.nativeExternalModelRoutingReady(ctx, model,
		v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"}, testNativeRoutingRevision)
	if err != nil || ready {
		t.Fatalf("stale Ready condition returned (%v, %v), want (false, nil)", ready, err)
	}
}

func TestNativeRoutingRevisionServedRequiresEveryMatchingMaaSModelRef(t *testing.T) {
	ctx := context.Background()
	model := &v1alpha1.ExternalModel{}
	model.Name = "public-chat"
	model.Namespace = "tenant-models"

	current := nativeServingAckExternalModel(model.Name)
	first := nativeServingAckModelRef("public-chat-ref-a", model.Name, testNativeRoutingRevision, current.ResourceVersion)
	second := nativeServingAckModelRef("public-chat-ref-b", model.Name, "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", current.ResourceVersion)
	scheme := controllerTestScheme(t)
	scheme.AddKnownTypeWithName(maasModelRefGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"), &unstructured.UnstructuredList{})
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current, first, second).Build()
	r := &Reconciler{APIReader: reader}

	served, err := r.nativeTenantRoutingServed(ctx, v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"})
	if err != nil || served {
		t.Fatalf("partially acknowledged revision returned (%v, %v), want (false, nil)", served, err)
	}
	if err := unstructured.SetNestedField(second.Object, testNativeRoutingRevision, "status", "servedExternalModelRoutingRevision"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(second.Object, current.ResourceVersion, "status", "servedExternalModelRoutingResourceVersion"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(second.Object, "16", "status", "servedExternalModelRoutingResourceVersion"); err != nil {
		t.Fatal(err)
	}
	if err := reader.Update(ctx, second); err != nil {
		t.Fatalf("update sibling with stale ExternalModel resourceVersion: %v", err)
	}
	served, err = r.nativeTenantRoutingServed(ctx, v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"})
	if err != nil || served {
		t.Fatalf("stale source version on one MaaSModelRef returned (%v, %v), want (false, nil)", served, err)
	}
	if err := unstructured.SetNestedField(second.Object, current.ResourceVersion, "status", "servedExternalModelRoutingResourceVersion"); err != nil {
		t.Fatal(err)
	}
	if err := reader.Update(ctx, second); err != nil {
		t.Fatalf("update second MaaSModelRef acknowledgement: %v", err)
	}
	served, err = r.nativeTenantRoutingServed(ctx, v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"})
	if err != nil || !served {
		t.Fatalf("fully acknowledged revision returned (%v, %v), want (true, nil)", served, err)
	}
}

func TestNativeRoutingAckSurvivesMaaSModelRefDeletionAndRejectsStaleIdentity(t *testing.T) {
	ctx := context.Background()
	model := nativeServingAckExternalModel("public-chat")
	scheme := controllerTestScheme(t)
	scheme.AddKnownTypeWithName(nativeServingProxyGVK, &unstructured.Unstructured{})
	ack := nativeServingAckRoutingAck(model, testNativeRoutingRevision, model.ResourceVersion)
	gatewayObject := nativeServingAckGateway("tenant-gateway-uid")
	proxy := nativeServingAckProxy()
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, ack, gatewayObject, proxy).Build()
	r := &Reconciler{APIReader: reader}
	gateway := v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"}

	served, err := r.nativeTenantRoutingServed(ctx, gateway)
	if err != nil || !served {
		t.Fatalf("durable acknowledgement without a MaaSModelRef returned (%v, %v), want (true, nil)", served, err)
	}

	cases := []struct {
		name   string
		mutate func(*unstructured.Unstructured)
	}{
		{name: "source UID", mutate: func(ack *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(ack.Object, "different-external-model-uid", "spec", "externalModelUID"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "source resourceVersion", mutate: func(ack *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(ack.Object, "16", "status", "observedSourceResourceVersion"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "routing revision", mutate: func(ack *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(ack.Object, "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", "status", "observedRoutingRevision"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "Gateway UID", mutate: func(ack *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(ack.Object, "old-gateway-uid", "spec", "gatewayUID"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "serving revision", mutate: func(ack *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(ack.Object, "proxy-old-revision", "status", "proxyServingRevision"); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "Proxy UID", mutate: func(ack *unstructured.Unstructured) {
			if err := unstructured.SetNestedField(ack.Object, "old-proxy-uid", "status", "proxyUID"); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			updated := &unstructured.Unstructured{}
			updated.SetGroupVersionKind(maasExternalModelRoutingAckGVK)
			if err := reader.Get(ctx, client.ObjectKeyFromObject(ack), updated); err != nil {
				t.Fatalf("read acknowledgement before stale identity probe: %v", err)
			}
			tc.mutate(updated)
			if err := reader.Update(ctx, updated); err != nil {
				t.Fatalf("update stale routing acknowledgement: %v", err)
			}
			served, err := r.nativeTenantRoutingServed(ctx, gateway)
			if err != nil || served {
				t.Fatalf("stale acknowledgement returned (%v, %v), want (false, nil)", served, err)
			}
			if err := reader.Delete(ctx, updated); err != nil {
				t.Fatalf("delete stale acknowledgement: %v", err)
			}
			if err := reader.Create(ctx, nativeServingAckRoutingAck(model, testNativeRoutingRevision, model.ResourceVersion)); err != nil {
				t.Fatalf("restore exact acknowledgement: %v", err)
			}
		})
	}

	if err := reader.Get(ctx, client.ObjectKeyFromObject(proxy), proxy); err != nil {
		t.Fatalf("read live Proxy before replacement probe: %v", err)
	}
	proxy.SetUID("replacement-proxy-uid")
	if err := reader.Update(ctx, proxy); err != nil {
		t.Fatalf("replace live Proxy identity: %v", err)
	}
	served, err = r.nativeTenantRoutingServed(ctx, gateway)
	if err != nil || served {
		t.Fatalf("acknowledgement from the replaced live Proxy returned (%v, %v), want (false, nil)", served, err)
	}
	proxy.SetUID("native-proxy-uid")
	if err := reader.Update(ctx, proxy); err != nil {
		t.Fatalf("restore live Proxy identity: %v", err)
	}
	if err := unstructured.SetNestedField(proxy.Object, "new-serving-revision", "status", "servingRevision"); err != nil {
		t.Fatal(err)
	}
	if err := reader.Update(ctx, proxy); err != nil {
		t.Fatalf("update live Proxy serving revision: %v", err)
	}
	served, err = r.nativeTenantRoutingServed(ctx, gateway)
	if err != nil || served {
		t.Fatalf("acknowledgement with a stale live Proxy revision returned (%v, %v), want (false, nil)", served, err)
	}
}

func TestNativeRoutingAckCanBeReadDuringDeletionWhileMaaSFinalizerProtectsIt(t *testing.T) {
	ctx := context.Background()
	model := nativeServingAckExternalModel("public-chat")
	ack := nativeServingAckRoutingAck(model, testNativeRoutingRevision, model.ResourceVersion)
	ack.SetFinalizers([]string{nativeExternalModelRoutingAckFinalizer})
	now := metav1.NewTime(time.Now().UTC())
	ack.SetDeletionTimestamp(&now)
	scheme := controllerTestScheme(t)
	scheme.AddKnownTypeWithName(nativeServingProxyGVK, &unstructured.Unstructured{})
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		model, ack, nativeServingAckGateway("tenant-gateway-uid"), nativeServingAckProxy(),
	).Build()
	r := &Reconciler{APIReader: reader}
	gateway := v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"}

	served, err := r.nativeTenantRoutingServed(ctx, gateway)
	if err != nil || !served {
		t.Fatalf("MaaS-protected deleting acknowledgement returned (%v, %v), want (true, nil)", served, err)
	}

	ack.SetFinalizers(nil)
	acknowledged, err := nativeExternalModelServingAckMatches(ctx, reader, ack, gateway, "tenant-gateway-uid", nativeServingRevision{
		revision: testNativeRoutingRevision, resourceVersion: model.ResourceVersion,
		sourceUID: string(model.UID), generation: model.Generation, current: true,
	})
	if err != nil || acknowledged {
		t.Fatalf("unprotected deleting acknowledgement returned (%v, %v), want (false, nil)", acknowledged, err)
	}
}

func TestNativeProviderWithdrawalUsesDurableAckAfterLastMaaSModelRefIsGone(t *testing.T) {
	ctx := context.Background()
	model := nativeServingAckExternalModel("public-chat")
	gateway := v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"}
	scheme := controllerTestScheme(t)
	scheme.AddKnownTypeWithName(nativeServingProxyGVK, &unstructured.Unstructured{})
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		model, nativeServingAckGateway("tenant-gateway-uid"), nativeServingAckProxy(),
	).Build()
	r := &Reconciler{APIReader: reader}

	served, err := r.nativeExternalModelRoutingServed(ctx, model.Namespace, model.Name, string(model.UID), gateway)
	if err != nil || served {
		t.Fatalf("missing durable acknowledgement returned (%v, %v), want (false, nil)", served, err)
	}

	ack := nativeServingAckRoutingAck(model, testNativeRoutingRevision, model.ResourceVersion)
	if err := reader.Create(ctx, ack); err != nil {
		t.Fatalf("create exact durable serving acknowledgement: %v", err)
	}
	served, err = r.nativeExternalModelRoutingServed(ctx, model.Namespace, model.Name, string(model.UID), gateway)
	if err != nil || !served {
		t.Fatalf("exact durable acknowledgement without MaaSModelRefs returned (%v, %v), want (true, nil)", served, err)
	}
}

func TestNativeExternalModelDeletionWaitsForEmptyServingAcknowledgement(t *testing.T) {
	ctx := context.Background()
	model := nativeServingAckExternalModel("public-chat")
	now := metav1.NewTime(time.Now().UTC())
	model.DeletionTimestamp = &now
	model.Finalizers = []string{externalModelFinalizer}
	ref := nativeServingAckModelRef("public-chat-ref", model.Name, testNativeRoutingRevision, model.ResourceVersion)
	scheme := controllerTestScheme(t)
	scheme.AddKnownTypeWithName(maasModelRefGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"), &unstructured.UnstructuredList{})
	reader := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&v1alpha1.ExternalModel{}).
		WithObjects(model, ref).
		Build()
	r := &Reconciler{Client: reader, APIReader: reader}
	live := tenantResolution{nativePraxis: true, selected: true}

	err := r.reconcileDeletingNativeModel(ctx, model, live)
	var pending *pendingWithdrawalError
	if !errors.As(err, &pending) {
		t.Fatalf("first native deletion reconcile error = %v, want serving acknowledgement wait", err)
	}

	var updated v1alpha1.ExternalModel
	if err := reader.Get(ctx, client.ObjectKeyFromObject(model), &updated); err != nil {
		t.Fatalf("read ExternalModel after withdrawal status update: %v", err)
	}
	if len(updated.Status.ResolvedRouting) != 1 || len(updated.Status.ResolvedRouting[0].Providers) != 0 || updated.Status.ResolvedRouting[0].Revision == "" {
		t.Fatalf("deleting ExternalModel routing status = %#v, want a revisioned empty provider set", updated.Status.ResolvedRouting)
	}
	if !controllerutil.ContainsFinalizer(&updated, externalModelFinalizer) {
		t.Fatal("ExternalModel finalizer was released before MaaS acknowledged the empty serving snapshot")
	}

	ref.SetGroupVersionKind(maasModelRefGVK)
	if err := unstructured.SetNestedField(ref.Object, updated.Status.ResolvedRouting[0].Revision, "status", "servedExternalModelRoutingRevision"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(ref.Object, updated.ResourceVersion, "status", "servedExternalModelRoutingResourceVersion"); err != nil {
		t.Fatal(err)
	}
	if err := reader.Update(ctx, ref); err != nil {
		t.Fatalf("write exact MaaS serving acknowledgement: %v", err)
	}

	if err := r.reconcileDeletingNativeModel(ctx, &updated, live); err != nil {
		t.Fatalf("complete native ExternalModel deletion after exact acknowledgement: %v", err)
	}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(model), &updated); !apierrors.IsNotFound(err) {
		t.Fatalf("ExternalModel read after acknowledged withdrawal = %v, want deletion after finalizer removal", err)
	}
}

func nativeServingAckExternalModel(name string) *v1alpha1.ExternalModel {
	return &v1alpha1.ExternalModel{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant-models", UID: "external-model-uid", Generation: 3, ResourceVersion: "17"},
		Status: v1alpha1.ExternalModelStatus{
			ObservedGeneration: 3,
			ResolvedRouting: []v1alpha1.ExternalModelResolvedRoutingStatus{{
				NamespacedObjectReference: v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"},
				ObservedGeneration:        3, SourceUID: "external-model-uid", ModelName: "public-chat", Revision: testNativeRoutingRevision,
			}},
		},
	}
}

func nativeServingAckModelRef(name, externalModelName, revision, resourceVersion string) *unstructured.Unstructured {
	return nativeServingAckModelRefInNamespace(name, "tenant-models", externalModelName, revision, resourceVersion)
}

func nativeServingAckModelRefInNamespace(name, namespace, externalModelName, revision, resourceVersion string) *unstructured.Unstructured {
	ref := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "maas.opendatahub.io/v1alpha1",
		"kind":       "MaaSModelRef",
		"metadata": map[string]any{
			"name": name, "namespace": namespace,
		},
		"spec": map[string]any{"modelRef": map[string]any{
			"kind": "ExternalModel", "name": externalModelName,
		}},
		"status": map[string]any{
			"httpRouteGatewayName": "tenant-gateway", "httpRouteGatewayNamespace": "gateway-system",
			"servedExternalModelRoutingRevision": revision, "servedExternalModelRoutingResourceVersion": resourceVersion,
		},
	}}
	ref.SetGroupVersionKind(maasModelRefGVK)
	return ref
}

func nativeServingAckRoutingAck(model *v1alpha1.ExternalModel, revision, resourceVersion string) *unstructured.Unstructured {
	ack := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "maas.opendatahub.io/v1alpha1",
		"kind":       "MaaSExternalModelRoutingAck",
		"metadata": map[string]any{
			"name": "native-externalmodel-ack-test", "namespace": model.Namespace,
		},
		"spec": map[string]any{
			"externalModelRef": map[string]any{"name": model.Name},
			"externalModelUID": string(model.UID),
			"gateway":          map[string]any{"name": "tenant-gateway", "namespace": "gateway-system"},
			"gatewayUID":       "tenant-gateway-uid",
			"tenantID":         "tenant-a",
		},
		"status": map[string]any{
			"observedSourceGeneration":      model.Generation,
			"observedSourceResourceVersion": resourceVersion,
			"observedRoutingRevision":       revision,
			"proxyGeneration":               int64(2),
			"proxyName":                     "native-proxy",
			"proxyUID":                      "native-proxy-uid",
			"proxyDesiredRevision":          "proxy-serving-revision",
			"proxyPublishedRevision":        "proxy-serving-revision",
			"proxyServingRevision":          "proxy-serving-revision",
			"routingOverlayDigest":          "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			"routingOverlayGeneration":      int64(2),
			"servingReplicas":               int64(1),
		},
	}}
	ack.SetGroupVersionKind(maasExternalModelRoutingAckGVK)
	return ack
}

func nativeServingAckProxy() *unstructured.Unstructured {
	proxy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "praxis.io/v1alpha1",
		"kind":       "Proxy",
		"metadata": map[string]any{
			"name": "native-proxy", "namespace": "gateway-system", "uid": "native-proxy-uid", "generation": int64(2),
		},
		"status": map[string]any{
			"observedGeneration": int64(2),
			"desiredRevision":    "proxy-serving-revision", "publishedRevision": "proxy-serving-revision", "servingRevision": "proxy-serving-revision",
			"desiredRoutingOverlayDigest":     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			"servingRoutingOverlayDigest":     "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			"desiredRoutingOverlayGeneration": int64(2), "servingRoutingOverlayGeneration": int64(2), "servingReplicas": int64(1),
			"conditions": []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(2)}},
		},
	}}
	proxy.SetGroupVersionKind(nativeServingProxyGVK)
	return proxy
}

func nativeServingAckGateway(uid string) *unstructured.Unstructured {
	gateway := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gateway.networking.k8s.io/v1",
		"kind":       "Gateway",
		"metadata": map[string]any{
			"name": "tenant-gateway", "namespace": "gateway-system", "uid": uid,
		},
	}}
	gateway.SetGroupVersionKind(externalModelServingGatewayGVK)
	return gateway
}
