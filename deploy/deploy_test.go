// Package deploy_test checks the manifests against the API.
package deploy_test

import (
	"os"
	"strings"
	"testing"

	v1 "github.com/imaustink/skiff/api/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// TestMacRBAC: every kind is readable by Macs and its status writable, so a
// new kind can't ship with Macs unable to see it.
func TestMacRBAC(t *testing.T) {
	b, err := os.ReadFile("access/macs.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var role *rbacv1.ClusterRole
	for _, doc := range strings.Split(string(b), "\n---\n") {
		var r rbacv1.ClusterRole
		if err := yaml.Unmarshal([]byte(doc), &r); err == nil && r.Kind == "ClusterRole" && r.Name == "skiff-mac" {
			role = &r
		}
	}
	if role == nil {
		t.Fatal("no ClusterRole skiff-mac")
	}
	allowed := map[string]map[string]bool{}
	for _, rule := range role.Rules {
		for _, res := range rule.Resources {
			if allowed[res] == nil {
				allowed[res] = map[string]bool{}
			}
			for _, v := range rule.Verbs {
				allowed[res][v] = true
			}
		}
	}
	for _, k := range v1.Kinds {
		for _, v := range []string{"get", "list", "watch"} {
			if !allowed[k.Plural][v] {
				t.Errorf("%s: no %s", k.Plural, v)
			}
		}
		if !allowed[k.Plural+"/status"]["patch"] {
			t.Errorf("%s/status: no patch", k.Plural)
		}
	}
}

// TestCRDs: a generated CRD for every kind, listed in the kustomization.
func TestCRDs(t *testing.T) {
	kz, err := os.ReadFile("crds/kustomization.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range v1.Kinds {
		f := "skiff.kurpuis.com_" + k.Plural + ".yaml"
		if _, err := os.Stat("crds/" + f); err != nil {
			t.Errorf("%s: %v (make crds)", k.Kind, err)
		}
		if !strings.Contains(string(kz), f) {
			t.Errorf("%s not in crds/kustomization.yaml (make crds)", f)
		}
	}
}
