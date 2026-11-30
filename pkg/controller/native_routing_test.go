package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/opendatahub-io/ai-gateway-controller/api/inference/v1alpha1"
	"github.com/opendatahub-io/ai-gateway-controller/pkg/resolver"
)

func TestResolvedRoutingStatusContainsReferencesAndDeterministicRevision(t *testing.T) {
	model := &v1alpha1.ExternalModel{ObjectMeta: metav1.ObjectMeta{
		Name: "client-model", Namespace: "tenant", UID: "external-model-uid", Generation: 4,
	}, Spec: v1alpha1.ExternalModelSpec{
		ModelName: "client-model",
		ExternalProviderRefs: []v1alpha1.ExternalProviderRef{{
			Ref:         v1alpha1.ExternalProviderReference{Name: "azure", Namespace: "provider-ns"},
			TargetModel: "deployment-a", APIFormat: "openai-chat", Path: "/openai/deployments/deployment-a/chat/completions",
		}},
	}}
	providers := []v1alpha1.ExternalProvider{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "azure", Namespace: "provider-ns", UID: "provider-uid", Generation: 7},
			Spec: v1alpha1.ExternalProviderSpec{
				Provider: "azure-openai", Endpoint: "example.azure.com",
				Auth: v1alpha1.AuthConfig{Type: "apikey", SecretRef: v1alpha1.NameReference{Name: "provider-key"}},
			},
			Status: v1alpha1.ExternalProviderStatus{Phase: resolver.PhaseReady, ObservedGeneration: 7},
		},
	}
	credential := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "provider-key", Namespace: "provider-ns", UID: "credential-uid", ResourceVersion: "12",
	}, Data: map[string][]byte{"api-key": []byte("must-not-appear-in-status")}}
	scheme := controllerTestScheme(t)
	grant := referenceGrant("provider-ns", "tenant", "azure")
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, &providers[0], credential, grant).Build()
	r := &Reconciler{APIReader: reader}
	gateway := v1alpha1.NamespacedObjectReference{Name: "gateway", Namespace: "ingress"}
	routes := []resolver.Route{{
		Model: model.Name, ClientName: "client-model", Namespace: model.Namespace,
		Provider: "azure", ProviderNamespace: "provider-ns", ProviderType: "azure-openai",
		Cluster:  (resolver.Route{Namespace: model.Namespace, Provider: "azure", ProviderNamespace: "provider-ns"}).ServiceName(),
		Endpoint: "example.azure.com", Port: 443, TargetModel: "deployment-a", APIFormat: "openai-chat",
		Path: "/openai/deployments/deployment-a/chat/completions", Weight: 1, APITranslationEnabled: true,
		AuthType: "apikey", SecretName: "provider-key", SecretNamespace: "provider-ns", SecretKey: "api-key",
	}}
	copies := localizeRoutes("tenant", routes)
	target := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: copies[0].name, Namespace: "tenant", UID: "copy-uid", ResourceVersion: "20",
		Annotations: map[string]string{
			annotationCredentialSourceUID:             string(credential.UID),
			annotationCredentialSourceResourceVersion: credential.ResourceVersion,
		},
	}, Data: map[string][]byte{"api-key": []byte("must-not-appear-in-status")}}
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, &providers[0], credential, target, grant).Build()
	r.APIReader = reader
	got, err := r.resolvedRoutingStatus(context.Background(), model, gateway, "tenant", routes, copies)
	if err != nil {
		t.Fatalf("build resolved routing status: %v", err)
	}
	if got == nil || got.Revision == "" || len(got.Providers) != 1 {
		t.Fatalf("routing status = %#v, want one provider and a revision", got)
	}
	credentialStatus := got.Providers[0].Authentication
	if credentialStatus == nil || credentialStatus.Strategy != "apikey" || credentialStatus.Header != "api-key" {
		t.Fatalf("credential contract = %#v, want Azure api-key header strategy", credentialStatus)
	}
	if credentialStatus.SecretRef.Namespace != "tenant" || credentialStatus.SecretRef.Name == "provider-key" ||
		credentialStatus.SourceSecretRef.Namespace != "provider-ns" || credentialStatus.SourceSecretRef.Name != "provider-key" {
		t.Fatalf("provider credential references = %#v, want tenant-local target plus source identity", credentialStatus)
	}
	if credentialStatus.SourceSecretUID != "credential-uid" || credentialStatus.SourceSecretResourceVersion != "12" {
		t.Fatalf("credential source identity = %#v", credentialStatus)
	}
	if credentialStatus.SecretUID != "copy-uid" || credentialStatus.SecretResourceVersion != "20" {
		t.Fatalf("credential copy identity = %#v", credentialStatus)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "must-not-appear-in-status") {
		t.Fatalf("resolved routing status leaked Secret data: %s", encoded)
	}

	second, err := r.resolvedRoutingStatus(context.Background(), model, gateway, "tenant", routes, copies)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != second.Revision {
		t.Fatalf("identical route revision changed: %q != %q", got.Revision, second.Revision)
	}

	rotated := credential.DeepCopy()
	rotated.ResourceVersion = "13"
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, &providers[0], rotated, target, grant).Build()
	r.APIReader = reader
	if _, err := r.resolvedRoutingStatus(context.Background(), model, gateway, "tenant", routes, copies); err == nil {
		t.Fatal("stale credential copy was accepted after source rotation")
	}
	rotatedCopy := target.DeepCopy()
	rotatedCopy.ResourceVersion = "21"
	rotatedCopy.Annotations[annotationCredentialSourceResourceVersion] = "13"
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, &providers[0], rotated, rotatedCopy, grant).Build()
	r.APIReader = reader
	third, err := r.resolvedRoutingStatus(context.Background(), model, gateway, "tenant", routes, copies)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision == third.Revision {
		t.Fatal("credential Secret rotation did not change the resolved routing revision")
	}
	changedCopy := rotatedCopy.DeepCopy()
	changedCopy.Data["api-key"] = []byte("unrelated-copy-value")
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, &providers[0], rotated, changedCopy, grant).Build()
	r.APIReader = reader
	if _, err := r.resolvedRoutingStatus(context.Background(), model, gateway, "tenant", routes, copies); err == nil {
		t.Fatal("credential copy with data different from its source was accepted")
	}
	missingValueCopy := rotatedCopy.DeepCopy()
	missingValueCopy.Data = nil
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, &providers[0], rotated, missingValueCopy, grant).Build()
	r.APIReader = reader
	if _, err := r.resolvedRoutingStatus(context.Background(), model, gateway, "tenant", routes, copies); err == nil {
		t.Fatal("credential copy missing the configured key was accepted")
	}

	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, &providers[0], credential).Build()
	r.APIReader = reader
	if _, err := r.resolvedRoutingStatus(context.Background(), model, gateway, "tenant", routes, copies); err == nil {
		t.Fatal("resolved routing facts were published after the current ReferenceGrant was revoked")
	}

	changedProvider := providers[0].DeepCopy()
	changedProvider.Generation = 8
	changedProvider.Status.ObservedGeneration = 8
	changedProvider.Spec.Auth.SecretRef.Name = "rotated-key"
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, changedProvider, credential, grant).Build()
	r.APIReader = reader
	if _, err := r.resolvedRoutingStatus(context.Background(), model, gateway, "tenant", routes, copies); err == nil {
		t.Fatal("stale route facts were published after the current provider credential changed")
	}

	changedModel := model.DeepCopy()
	changedModel.Generation = 5
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(changedModel, &providers[0], credential, grant).Build()
	r.APIReader = reader
	if _, err := r.resolvedRoutingStatus(context.Background(), model, gateway, "tenant", routes, copies); err == nil {
		t.Fatal("stale route facts were published after the current ExternalModel generation changed")
	}
}

func TestResolvedRoutingStatusAcceptsGatewayNamespaceCredentialCopy(t *testing.T) {
	model := &v1alpha1.ExternalModel{ObjectMeta: metav1.ObjectMeta{
		Name: "native-chat", Namespace: "models-as-a-service", UID: "external-model-uid", Generation: 1,
	}, Spec: v1alpha1.ExternalModelSpec{
		ModelName: "public-chat",
		ExternalProviderRefs: []v1alpha1.ExternalProviderRef{{
			Ref:         v1alpha1.ExternalProviderReference{Name: "native-provider"},
			TargetModel: "provider-chat-model", APIFormat: "openai-chat", Path: "/v1/chat/completions",
		}},
	}}
	provider := &v1alpha1.ExternalProvider{ObjectMeta: metav1.ObjectMeta{
		Name: "native-provider", Namespace: model.Namespace, UID: "provider-uid", Generation: 1,
	}, Spec: v1alpha1.ExternalProviderSpec{
		Provider: "openai", Endpoint: "provider.example.com",
		Auth: v1alpha1.AuthConfig{Type: "apikey", SecretRef: v1alpha1.NameReference{Name: "provider-key"}},
	}, Status: v1alpha1.ExternalProviderStatus{Phase: resolver.PhaseReady, ObservedGeneration: 1}}
	source := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "provider-key", Namespace: model.Namespace, UID: "credential-uid", ResourceVersion: "12",
	}, Data: map[string][]byte{"api-key": []byte("must-not-appear-in-status")}}
	resolved, err := resolver.ResolveWithAPITranslation([]*v1alpha1.ExternalModel{model}, []*v1alpha1.ExternalProvider{provider}, true)
	if err != nil {
		t.Fatalf("resolve provider route: %v", err)
	}
	routes := resolved.Routes()
	if len(routes) != 1 {
		t.Fatalf("resolved routes = %d, want one", len(routes))
	}
	const gatewayNamespace = "maas-system"
	copies := localizeRoutes(gatewayNamespace, routes)
	if len(copies) != 1 {
		t.Fatalf("credential copies = %d, want one", len(copies))
	}
	copySecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: copies[0].name, Namespace: gatewayNamespace, UID: "copy-uid", ResourceVersion: "20",
		Annotations: map[string]string{
			annotationCredentialSourceUID:             string(source.UID),
			annotationCredentialSourceResourceVersion: source.ResourceVersion,
		},
	}, Data: map[string][]byte{"api-key": []byte("must-not-appear-in-status")}}
	scheme := controllerTestScheme(t)
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model, provider, source, copySecret).Build()
	r := &Reconciler{APIReader: reader}
	gateway := v1alpha1.NamespacedObjectReference{Name: "maas-default-gateway", Namespace: gatewayNamespace}
	status, err := r.resolvedRoutingStatus(context.Background(), model, gateway, gatewayNamespace, routes, copies)
	if err != nil {
		t.Fatalf("build native routing status with Gateway-local credential: %v", err)
	}
	if status == nil || len(status.Providers) != 1 || status.Providers[0].Authentication == nil {
		t.Fatalf("routing status = %#v, want one provider with an Authentication reference", status)
	}
	if ref := status.Providers[0].Authentication.SecretRef; ref.Namespace != gatewayNamespace || ref.Name != copies[0].name {
		t.Fatalf("projected credential ref = %#v, want %s/%s", ref, gatewayNamespace, copies[0].name)
	}
}

func TestResolvedRoutingRevisionTracksSourceAndGateway(t *testing.T) {
	status := &v1alpha1.ExternalModelResolvedRoutingStatus{
		NamespacedObjectReference: v1alpha1.NamespacedObjectReference{Name: "gateway", Namespace: "ingress"},
		ObservedGeneration:        3, SourceUID: "source-uid", ModelName: "public-model",
		Providers: []v1alpha1.ExternalModelResolvedProviderStatus{{
			Provider:    v1alpha1.NamespacedObjectReference{Name: "provider", Namespace: "provider-ns"},
			ProviderUID: "provider-uid", ProviderGeneration: 2, ProviderType: "openai", Endpoint: "api.example.com",
			Port: 443, APIFormat: "openai-chat", Path: "/v1/chat/completions", TargetModel: "gpt", Weight: 1,
		}},
	}
	first, err := routingRevision(status)
	if err != nil {
		t.Fatal(err)
	}
	status.Name = "other-gateway"
	second, err := routingRevision(status)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("Gateway scope did not affect the revision")
	}
}

func TestResolvedRoutingStatusCanRepresentExplicitEmptyProviderWithdrawal(t *testing.T) {
	model := &v1alpha1.ExternalModel{ObjectMeta: metav1.ObjectMeta{
		Name: "client-model", Namespace: "tenant", UID: "external-model-uid", Generation: 4,
	}, Spec: v1alpha1.ExternalModelSpec{ModelName: "public-model"}}
	scheme := controllerTestScheme(t)
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(model).Build()
	r := &Reconciler{APIReader: reader}

	status, err := r.resolvedRoutingStatus(context.Background(), model,
		v1alpha1.NamespacedObjectReference{Name: "tenant-gateway", Namespace: "gateway-system"},
		"gateway-system", nil, nil)
	if err != nil {
		t.Fatalf("build explicit empty native routing status: %v", err)
	}
	if status == nil || len(status.Providers) != 0 || status.Revision == "" {
		t.Fatalf("empty withdrawal status = %#v, want a revision and no providers", status)
	}
	if !routingIsCurrent(modelWithResolvedRouting(model, status), status.NamespacedObjectReference,
		string(model.UID), model.Generation, status.Revision) {
		t.Fatal("empty routing snapshot is not recognized as current")
	}
}

func modelWithResolvedRouting(model *v1alpha1.ExternalModel, routing *v1alpha1.ExternalModelResolvedRoutingStatus) *v1alpha1.ExternalModel {
	modelCopy := model.DeepCopy()
	modelCopy.Status.ResolvedRouting = []v1alpha1.ExternalModelResolvedRoutingStatus{*routing}
	return modelCopy
}

func TestRoutingIsCurrentRequiresExactUIDGenerationGatewayAndRevision(t *testing.T) {
	gateway := v1alpha1.NamespacedObjectReference{Name: "gateway", Namespace: "ingress"}
	model := &v1alpha1.ExternalModel{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "tenant", UID: "source-uid", Generation: 5}}
	model.Status.ResolvedRouting = []v1alpha1.ExternalModelResolvedRoutingStatus{{
		NamespacedObjectReference: gateway, SourceUID: "source-uid", ObservedGeneration: 5, Revision: "sha256:current",
	}}
	if !routingIsCurrent(model, gateway, "source-uid", 5, "sha256:current") {
		t.Fatal("current resolved routing snapshot was rejected")
	}
	for name, args := range map[string]struct {
		gateway v1alpha1.NamespacedObjectReference
		uid     string
		gen     int64
		rev     string
	}{
		"other gateway":  {v1alpha1.NamespacedObjectReference{Name: "other", Namespace: "ingress"}, "source-uid", 5, "sha256:current"},
		"other UID":      {gateway, "recreated", 5, "sha256:current"},
		"stale gen":      {gateway, "source-uid", 4, "sha256:current"},
		"stale revision": {gateway, "source-uid", 5, "sha256:old"},
	} {
		t.Run(name, func(t *testing.T) {
			if routingIsCurrent(model, args.gateway, args.uid, args.gen, args.rev) {
				t.Fatal("stale or differently scoped routing snapshot was accepted")
			}
		})
	}
}

func TestClearGatewayStatusPreservesHomeNativeRouting(t *testing.T) {
	model := &v1alpha1.ExternalModel{ObjectMeta: metav1.ObjectMeta{
		Name: "native-chat", Namespace: "models-as-a-service", UID: "external-model-uid", Generation: 1,
	}, Status: v1alpha1.ExternalModelStatus{
		ResolvedRouting: []v1alpha1.ExternalModelResolvedRoutingStatus{{
			NamespacedObjectReference: v1alpha1.NamespacedObjectReference{Name: "maas-default-gateway", Namespace: "maas-system"},
			ObservedGeneration:        1,
			SourceUID:                 "external-model-uid",
			ModelName:                 "public-chat",
			Revision:                  "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		}},
	}}
	scheme := controllerTestScheme(t)
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.ExternalModel{}).WithObjects(model).Build()
	r := &Reconciler{Client: kubeClient}

	if err := r.clearGatewayStatus(context.Background(), model); err != nil {
		t.Fatalf("clear gateway attachment status: %v", err)
	}
	var current v1alpha1.ExternalModel
	if err := kubeClient.Get(context.Background(), types.NamespacedName{Namespace: model.Namespace, Name: model.Name}, &current); err != nil {
		t.Fatalf("read ExternalModel after clearing attachment status: %v", err)
	}
	if len(current.Status.ResolvedRouting) != 1 || current.Status.ResolvedRouting[0].Revision != model.Status.ResolvedRouting[0].Revision {
		t.Fatalf("home native routing facts were cleared: %#v", current.Status.ResolvedRouting)
	}
}

func TestReconcilePublishesResolvedRoutingAndClearsInvalidRevision(t *testing.T) {
	provider, secret := attachmentProvider("tenant-a")
	provider.Generation = 1
	secret.UID, secret.ResourceVersion = "provider-key-uid", "7"
	model := attachmentModel("chat", "tenant-a", "public-chat", time.Unix(1, 0))
	model.Spec.ExternalProviderRefs[0].TargetModel = "gpt-4o"
	model.Generation = 1
	tenantObjects := attachmentTenantObjects("tenant-a", "tenant-a", gatewayB, "praxis")
	tenantConfig, ok := tenantObjects[1].(*unstructured.Unstructured)
	if !ok {
		t.Fatalf("tenant object has type %T, want *unstructured.Unstructured", tenantObjects[1])
	}
	if err := unstructured.SetNestedField(tenantConfig.Object, true, "spec", "apiTranslation", "enabled"); err != nil {
		t.Fatalf("enable API translation for model rewrite: %v", err)
	}
	r := attachmentReconciler(t, provider, secret, model, tenantObjects[0], tenantObjects[1])
	reconcileModel(t, r, model)

	current := getModel(t, r, model)
	if len(current.Status.ResolvedRouting) != 1 {
		t.Fatalf("resolved routing entries = %#v, want one home Gateway snapshot", current.Status.ResolvedRouting)
	}
	routing := current.Status.ResolvedRouting[0]
	if routing.SourceUID != string(model.UID) || routing.ObservedGeneration != 1 || routing.ModelName != "public-chat" ||
		routing.Revision == "" || len(routing.Providers) != 1 || routing.Providers[0].TargetModel != "gpt-4o" {
		t.Fatalf("resolved routing snapshot = %#v", routing)
	}

	current.Spec.ExternalProviderRefs[0].Path = "/v1/chat/completions?invalid=true"
	current.Generation = 2
	if err := r.Update(context.Background(), current); err != nil {
		t.Fatal(err)
	}
	_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: types.NamespacedName{Namespace: current.Namespace, Name: current.Name}})
	if err == nil {
		t.Fatal("invalid provider path unexpectedly reconciled successfully")
	}
	current = getModel(t, r, current)
	if len(current.Status.ResolvedRouting) != 0 {
		t.Fatalf("invalid current revision retained stale native routing facts: %#v", current.Status.ResolvedRouting)
	}
}

func controllerTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	scheme.AddKnownTypeWithName(maasModelRefGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(maasModelRefGVK.GroupVersion().WithKind("MaaSModelRefList"), &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(maasExternalModelRoutingAckGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(maasExternalModelRoutingAckGVK.GroupVersion().WithKind("MaaSExternalModelRoutingAckList"), &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(externalModelServingGatewayGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(externalModelServingGatewayGVK.GroupVersion().WithKind("GatewayList"), &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(referenceGrantGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(referenceGrantGVK.GroupVersion().WithKind("ReferenceGrantList"), &unstructured.UnstructuredList{})
	return scheme
}
