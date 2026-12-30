package apis_test

import (
	"testing"

	clusterrepo "github.com/crossplane-contrib/provider-upjet-github/apis/cluster/repo/v1alpha1"
	namespacedrepo "github.com/crossplane-contrib/provider-upjet-github/apis/namespaced/repo/v1alpha1"
)

func TestRepositoryLateInitializeIgnoresTopics(t *testing.T) {
	attrs := []byte(`{"topics":["crossplane","github"],"description":"example"}`)

	t.Run("cluster", func(t *testing.T) {
		r := &clusterrepo.Repository{}
		changed, err := r.LateInitialize(attrs)
		if err != nil {
			t.Fatalf("LateInitialize() unexpected error: %v", err)
		}
		if !changed {
			t.Fatal("LateInitialize() changed = false, want true for description")
		}
		if len(r.Spec.ForProvider.Topics) != 0 {
			t.Fatalf("LateInitialize() populated Topics = %v, want empty", r.Spec.ForProvider.Topics)
		}
		if r.Spec.ForProvider.Description == nil || *r.Spec.ForProvider.Description != "example" {
			t.Fatalf("LateInitialize() Description = %v, want %q", r.Spec.ForProvider.Description, "example")
		}
	})

	t.Run("namespaced", func(t *testing.T) {
		r := &namespacedrepo.Repository{}
		changed, err := r.LateInitialize(attrs)
		if err != nil {
			t.Fatalf("LateInitialize() unexpected error: %v", err)
		}
		if !changed {
			t.Fatal("LateInitialize() changed = false, want true for description")
		}
		if len(r.Spec.ForProvider.Topics) != 0 {
			t.Fatalf("LateInitialize() populated Topics = %v, want empty", r.Spec.ForProvider.Topics)
		}
		if r.Spec.ForProvider.Description == nil || *r.Spec.ForProvider.Description != "example" {
			t.Fatalf("LateInitialize() Description = %v, want %q", r.Spec.ForProvider.Description, "example")
		}
	})
}
