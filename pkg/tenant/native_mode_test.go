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

package tenant

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func TestReconcileNativePraxisDoesNotProvisionLegacyExtProc(t *testing.T) {
	mtc := withMarker(newMTC("tenant-ns", "redteam", PayloadProcessingBackendPraxis, "redteam", "ai-tenants"), PayloadProcessingStatusCleanupComplete)
	if err := unstructured.SetNestedField(mtc.Object, true, "spec", "nativePraxis"); err != nil {
		t.Fatal(err)
	}
	aitenant := newAITenantOwner("redteam", "ai-tenants", AITenantPhaseActive, "my-gateway", "gateway-system", "tenant-ns")
	objects := []client.Object{mtc, aitenant, newGateway("my-gateway", "gateway-system")}
	rec := &recorder{}
	fakeClient := fake.NewClientBuilder().WithScheme(mtcSchemeForTests()).WithObjects(objects...).WithInterceptorFuncs(rec.funcs()).Build()
	r := &Reconciler{Client: fakeClient, APIReader: fakeClient, ManifestPath: manifestPath, Image: "img"}

	res, err := r.Reconcile(context.Background(), mtcRequest("tenant-ns"))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0 for native Praxis", res.RequeueAfter)
	}
	patched, mtcPatches, deleted := rec.snapshot()
	if len(patched) != 0 || mtcPatches != 0 || len(deleted) != 0 {
		t.Fatalf("native Praxis reconciled legacy ExtProc resources: patched=%v mtcPatches=%d deleted=%v", patched, mtcPatches, deleted)
	}
	var got unstructured.Unstructured
	got.SetGroupVersionKind(MaasTenantConfigGVK)
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(mtc), &got); err != nil {
		t.Fatal(err)
	}
	if controllerutil.ContainsFinalizer(&got, PraxisCleanupFinalizer) {
		t.Fatal("fresh native Praxis tenant acquired the legacy ExtProc cleanup finalizer")
	}
	if got := PayloadProcessingStatus(&got); got != PayloadProcessingStatusCleanupComplete {
		t.Fatalf("payload-processing status = %q, want unchanged %q", got, PayloadProcessingStatusCleanupComplete)
	}
}

func TestReconcileNativePraxisPreservesExistingExtProcUntilCutover(t *testing.T) {
	mtc := withMTCFinalizer(withMarker(newMTC("tenant-ns", "redteam", PayloadProcessingBackendPraxis, "redteam", "ai-tenants"), PayloadProcessingStatusSteady))
	if err := unstructured.SetNestedField(mtc.Object, true, "spec", "nativePraxis"); err != nil {
		t.Fatal(err)
	}
	aitenant := newAITenantOwner("redteam", "ai-tenants", AITenantPhaseActive, "my-gateway", "gateway-system", "tenant-ns")
	legacy := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      PayloadProcessingPluginsConfigMapName,
		Namespace: "gateway-system",
		Labels:    map[string]string{LabelManagedBy: ManagedByAIGatewayController},
	}}
	objects := []client.Object{mtc, aitenant, newGateway("my-gateway", "gateway-system"), legacy}
	rec := &recorder{}
	fakeClient := fake.NewClientBuilder().WithScheme(mtcSchemeForTests()).WithObjects(objects...).WithInterceptorFuncs(rec.funcs()).Build()
	r := &Reconciler{Client: fakeClient, APIReader: fakeClient, ManifestPath: manifestPath, Image: "img"}

	res, err := r.Reconcile(context.Background(), mtcRequest("tenant-ns"))
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res.RequeueAfter != 0 {
		t.Fatalf("RequeueAfter = %v, want 0 while native cutover is not coordinated", res.RequeueAfter)
	}
	patched, mtcPatches, deleted := rec.snapshot()
	if len(patched) != 0 || mtcPatches != 0 || len(deleted) != 0 {
		t.Fatalf("existing ExtProc state changed before a cutover handshake: patched=%v mtcPatches=%d deleted=%v", patched, mtcPatches, deleted)
	}
	var gotMTC unstructured.Unstructured
	gotMTC.SetGroupVersionKind(MaasTenantConfigGVK)
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(mtc), &gotMTC); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(&gotMTC, PraxisCleanupFinalizer) {
		t.Fatal("existing ExtProc cleanup finalizer was removed before a coordinated cutover")
	}
	if got := PayloadProcessingStatus(&gotMTC); got != PayloadProcessingStatusSteady {
		t.Fatalf("payload-processing status = %q, want unchanged %q", got, PayloadProcessingStatusSteady)
	}
	var gotLegacy corev1.ConfigMap
	if err := fakeClient.Get(context.Background(), client.ObjectKeyFromObject(legacy), &gotLegacy); err != nil {
		t.Fatalf("existing ExtProc ConfigMap was removed: %v", err)
	}
}

func TestNativePraxisEnabledRejectsMalformedSpec(t *testing.T) {
	mtc := newMTC("tenant-ns", "redteam", PayloadProcessingBackendPraxis, "redteam", "ai-tenants")
	if err := unstructured.SetNestedField(mtc.Object, "true", "spec", "nativePraxis"); err != nil {
		t.Fatal(err)
	}
	if _, err := nativePraxisEnabled(mtc); err == nil {
		t.Fatal("nativePraxis with a non-boolean value must fail closed")
	}
}
