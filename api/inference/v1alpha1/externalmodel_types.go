/*
Copyright 2026 The opendatahub.io Authors.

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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ExternalModel defines a client-facing model that maps to one or more
// external providers. The model name clients use in requests is determined
// by spec.modelName (if set) or metadata.name (default).
type ExternalModel struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ExternalModelSpec   `json:"spec,omitempty"`
	Status ExternalModelStatus `json:"status,omitempty"`
}

// ExternalModelSpec defines the desired state of ExternalModel.
type ExternalModelSpec struct {
	// ModelName is the client-facing model name used in inference request bodies.
	// Clients send this value in the "model" field of chat completion requests.
	// Defaults to metadata.name if not set. Use this field when the desired
	// model name contains characters not allowed in Kubernetes resource names
	// (dots, colons, slashes, uppercase).
	// +optional
	// +kubebuilder:validation:MaxLength=253
	ModelName string `json:"modelName,omitempty"`

	// ExternalProviderRefs maps this model to one or more external providers.
	// Each entry specifies the provider specific details.
	//
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	ExternalProviderRefs []ExternalProviderRef `json:"externalProviderRefs"`

	// GatewayRefs explicitly selects the Praxis gateways that serve this model.
	// When omitted, the tenant whose MaasTenantConfig is in the model namespace
	// serves the model; in a namespace of no tenant, the default tenant's Gateway does.
	// Names are distinct across namespaces. An explicit empty list is invalid.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	GatewayRefs []NamespacedObjectReference `json:"gatewayRefs,omitempty"`
}

// ExternalProviderRef binds this model to a specific provider with translation config.
type ExternalProviderRef struct {
	// Ref identifies the ExternalProvider CR. An omitted namespace means the
	// ExternalModel namespace.
	// +kubebuilder:validation:Required
	Ref ExternalProviderReference `json:"ref"`

	// TargetModel is the provider-specific model identifier.
	// e.g. "gpt-4o", "anthropic.claude-3-opus", "claude-sonnet-4-5-20241022".
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	TargetModel string `json:"targetModel"`

	// APIFormat determines how requests/responses are translated for this provider.
	// Supported values:
	//   - "openai-chat": OpenAI Chat Completions API (/v1/chat/completions)
	//   - "messages": Anthropic Messages API (/v1/messages)
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	APIFormat string `json:"apiFormat"`

	// Path sets the outgoing request `:path` pseudo-header for this model-provider binding.
	// Must be a valid absolute path (e.g. "/v1/chat/completions" or
	// "/maas-default-gateway/v1/chat/completions").
	// Supports {key} placeholders resolved from the merged Config map.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^/.*`
	Path string `json:"path"`

	// Config holds model-specific configuration as key-value pairs.
	// Overrides the ExternalProvider config for this model-provider binding,
	// except tls.caCertificates and tls.credentialName, which configure shared
	// provider transport and must be set on the ExternalProvider.
	// +optional
	Config map[string]string `json:"config,omitempty"`

	// Auth overrides the ExternalProvider authentication for this model-provider binding.
	// Its Secret is in the ExternalModel namespace. If not set, the
	// ExternalProvider auth and its provider-local Secret are used.
	// +optional
	Auth *AuthConfig `json:"auth,omitempty"`

	// Weight controls relative traffic among eligible providers for this
	// client model. Zero disables the binding; an omitted weight defaults to
	// one. Equal positive weights are selected uniformly (Praxis mode random).
	// Unequal positive weights are selected proportionally (Praxis mode
	// weightedRandom); the CRD value (1–100) is passed through as overlay
	// traffic_weight (Praxis accepts 1–1000).
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=1
	Weight *int `json:"weight,omitempty"`
}

// ExternalModelStatus defines the observed state of ExternalModel.
type ExternalModelStatus struct {
	// Phase represents the current reconciliation phase.
	// Ready: the provider facts are valid and, for native Praxis, MaaS reports
	// the current routing revision serving with model authorization ready.
	// Failed: reconciliation error (e.g., missing ExternalProvider, missing Secret).
	// This reflects controller reconciliation state, not successful inference health.
	// +kubebuilder:validation:Enum=Pending;Ready;Failed
	// +optional
	Phase string `json:"phase,omitempty"`

	// HTTPRouteName is the name of the HTTPRoute created by the controller
	// for this ExternalModel. Consumers (e.g., maas-controller) can read this
	// to attach policies without assuming naming conventions.
	// Retained for legacy models and a single gateway attachment whose route is
	// in the model namespace. Empty for multiple attachments or another route namespace.
	// +optional
	HTTPRouteName string `json:"httpRouteName,omitempty"`

	// ObservedGeneration is the latest spec generation processed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// OverlayDigest is the content digest distributed to Praxis. It attests to
	// distribution, not to request-time serving.
	// +optional
	OverlayDigest string `json:"overlayDigest,omitempty"`

	// OverlayGeneration is the monotonic source generation distributed to Praxis.
	// +optional
	OverlayGeneration int64 `json:"overlayGeneration,omitempty"`

	// Conditions represent the latest available observations of the model's state.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Gateways reports reconciliation and distribution readiness per gateway.
	// Aggregate Ready requires all requested attachments; an independently ready
	// attachment remains usable during partial failure. Readiness does not attest
	// to successful inference requests.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	Gateways []ExternalModelGatewayStatus `json:"gateways,omitempty"`

	// ResolvedRouting contains provider facts after AIGC has validated the
	// ExternalModel, provider references, API formats, paths, transport trust,
	// and credential references. It is an input to MaaS-owned native Praxis
	// configuration; it does not attest that any Proxy is serving the revision.
	// Credential data is never copied into status. Only Kubernetes Secret
	// references and resource identities are recorded.
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	ResolvedRouting []ExternalModelResolvedRoutingStatus `json:"resolvedRouting,omitempty"`

	// PendingProviderWithdrawals records native provider routes that were
	// removed from ResolvedRouting but may still be present in the serving
	// Praxis revision. AIGC retains each provider's transport until MaaS
	// acknowledges the current routing revision and ExternalModel resourceVersion
	// for the recorded Gateway.
	// +optional
	// +listType=atomic
	PendingProviderWithdrawals []ExternalModelProviderWithdrawalStatus `json:"pendingProviderWithdrawals,omitempty"`
}

// ExternalModelProviderWithdrawalStatus identifies a provider route that must
// remain available until the current routing snapshot has a serving acknowledgement.
type ExternalModelProviderWithdrawalStatus struct {
	// Provider identifies the removed ExternalProvider.
	Provider NamespacedObjectReference `json:"provider"`
	// ProviderUID distinguishes a provider recreated with the same name.
	ProviderUID string `json:"providerUID"`
	// Gateway identifies the serving revision that must stop referencing Provider.
	Gateway NamespacedObjectReference `json:"gateway"`
}

// ExternalModelResolvedRoutingStatus is the validated routing snapshot for a
// Gateway attachment. Revision is a deterministic digest over the current
// model/provider generations, resolved route facts, and Secret identities.
// MaaS must treat it as desired input until its own Proxy/Policy serving gate
// confirms the same revision.
type ExternalModelResolvedRoutingStatus struct {
	// Name and Namespace identify the tenant Gateway whose model-name collision
	// domain this routing snapshot belongs to.
	NamespacedObjectReference `json:",inline"`

	// ObservedGeneration and SourceUID identify the ExternalModel revision
	// resolved by AIGC.
	// +kubebuilder:validation:Minimum=1
	ObservedGeneration int64 `json:"observedGeneration"`
	// +kubebuilder:validation:MinLength=1
	SourceUID string `json:"sourceUID"`

	// ModelName is the client-facing model identity used for selection.
	// +kubebuilder:validation:MinLength=1
	ModelName string `json:"modelName"`

	// Revision is a sha256 digest of the immutable route facts and Secret
	// resource identities in this entry.
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Revision string `json:"revision"`

	// Providers are the enabled provider candidates for ModelName. The list is
	// sorted by provider namespace/name and contains Secret references only. An
	// empty list is an explicit, revisioned withdrawal for this Gateway.
	Providers []ExternalModelResolvedProviderStatus `json:"providers"`
}

// ExternalModelResolvedProviderStatus is one validated provider candidate.
type ExternalModelResolvedProviderStatus struct {
	// Provider is the ExternalProvider whose current generation produced this route.
	Provider           NamespacedObjectReference `json:"provider"`
	ProviderUID        string                    `json:"providerUID"`
	ProviderGeneration int64                     `json:"providerGeneration"`
	ProviderType       string                    `json:"providerType"`
	// Endpoint is the ExternalProvider FQDN without a scheme or path. Provider
	// traffic uses TLS; this host is the HTTP authority and TLS SNI/server name.
	Endpoint string `json:"endpoint"`
	// Port is the configured TLS port, defaulting to 443.
	Port int64 `json:"port"`
	// APIFormat is the validated provider request/response API format.
	APIFormat string `json:"apiFormat"`
	// Path is the fully resolved provider request path, including any deployment
	// or target-model components configured on the ExternalModel binding.
	Path string `json:"path"`
	// TargetModel is the provider-specific model or deployment identifier.
	TargetModel string `json:"targetModel"`
	// Weight preserves the positive ExternalModel binding weight. It does not
	// assert that a consuming Praxis static-selection mode supports unequal
	// weights.
	Weight int32 `json:"weight"`
	// Authentication identifies the provider-boundary credential reference and
	// header. It contains no credential data.
	Authentication *ExternalModelCredentialReferenceStatus `json:"authentication,omitempty"`
	// TLS identifies the configured trust source. Native consumers must reject
	// CAFilePath until their Proxy API can mount that file, and must validate
	// trust Secret locality before using CredentialRef.
	TLS *ExternalModelTLSReferenceStatus `json:"tls,omitempty"`
}

// ExternalModelCredentialReferenceStatus describes the source credential and
// the tenant-local Secret reference that AIGC prepared for a consumer. Neither
// reference contains the credential value.
type ExternalModelCredentialReferenceStatus struct {
	Strategy string `json:"strategy"`
	Header   string `json:"header,omitempty"`
	// SecretRef and its UID/resourceVersion identify the exact credential bytes
	// the consumer must read. SourceSecretRef identity lets it detect rotation
	// while AIGC's tenant-local credential copy is being refreshed.
	SecretRef NamespacedObjectReference `json:"secretRef"`
	// +kubebuilder:validation:MinLength=1
	SecretUID string `json:"secretUID"`
	// +kubebuilder:validation:MinLength=1
	SecretResourceVersion       string                    `json:"secretResourceVersion"`
	Key                         string                    `json:"key"`
	SourceSecretRef             NamespacedObjectReference `json:"sourceSecretRef"`
	SourceSecretUID             string                    `json:"sourceSecretUID"`
	SourceSecretResourceVersion string                    `json:"sourceSecretResourceVersion"`
}

// ExternalModelTLSReferenceStatus describes provider TLS trust inputs. A
// file path is retained only for legacy consumers; native Praxis consumers
// must reject it until the Proxy API can mount that trust material.
type ExternalModelTLSReferenceStatus struct {
	CAFilePath                      string                     `json:"caFilePath,omitempty"`
	CredentialRef                   *NamespacedObjectReference `json:"credentialRef,omitempty"`
	CredentialSecretUID             string                     `json:"credentialSecretUID,omitempty"`
	CredentialSecretResourceVersion string                     `json:"credentialSecretResourceVersion,omitempty"`
}

// ExternalModelGatewayStatus is the result for one gateway attachment.
type ExternalModelGatewayStatus struct {
	// Name and Namespace identify the Gateway, not the route.
	NamespacedObjectReference `json:",inline"`

	// HTTPRouteRef identifies the HTTPRoute for this attachment, when available.
	// +optional
	HTTPRouteRef *NamespacedObjectReference `json:"httpRouteRef,omitempty"`

	// Conditions describe this attachment. Each condition's observedGeneration
	// identifies the ExternalModel generation it reflects. Missing, stale or
	// failed status must not fall back to another gateway's result.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true

// ExternalModelList contains a list of ExternalModel.
type ExternalModelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ExternalModel `json:"items"`
}
