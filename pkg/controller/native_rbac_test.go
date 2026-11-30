package controller

import (
	"bytes"
	"os"
	"reflect"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func TestNativeServingAcknowledgementCanReadPraxisProxy(t *testing.T) {
	manifest, err := os.ReadFile("../../config/self/rbac/clusterrole.yaml")
	if err != nil {
		t.Fatalf("read self-deployment ClusterRole: %v", err)
	}

	role := &rbacv1.ClusterRole{}
	if err := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096).Decode(role); err != nil {
		t.Fatalf("decode self-deployment ClusterRole: %v", err)
	}
	if role.Name != "ai-gateway-controller-role" {
		t.Fatalf("ClusterRole name = %q, want ai-gateway-controller-role", role.Name)
	}

	var proxyRules []rbacv1.PolicyRule
	for _, rule := range role.Rules {
		if contains(rule.APIGroups, "praxis.io") && contains(rule.Resources, "proxies") {
			proxyRules = append(proxyRules, rule)
		}
	}
	if len(proxyRules) != 1 {
		t.Fatalf("found %d Praxis Proxy rules, want exactly one read rule", len(proxyRules))
	}
	if !reflect.DeepEqual(proxyRules[0].APIGroups, []string{"praxis.io"}) ||
		!reflect.DeepEqual(proxyRules[0].Resources, []string{"proxies"}) ||
		!reflect.DeepEqual(proxyRules[0].Verbs, []string{"get"}) {
		t.Fatalf("Praxis Proxy RBAC rule is broader than the native acknowledgement read: %#v", proxyRules[0])
	}
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
