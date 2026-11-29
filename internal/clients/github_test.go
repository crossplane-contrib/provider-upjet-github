/*
Copyright 2021 Upbound Inc.
*/

package clients

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/crossplane/upjet/v2/pkg/terraform"
)

// TestGetOrBuildTerraformSetup_ConcurrentColdStart reproduces the cold-start
// thundering-herd bug: when many managed resources reconcile at once against a
// ProviderConfig whose setup has not been cached yet, only one goroutine should
// build the setup and every other caller should receive that same setup — never
// an "github token not ready yet" error, and never a data race on the cache map.
//
// Run with -race; the buggy implementation reads the cache map without a lock
// while another goroutine writes it under the lock, which is a fatal Go panic in
// production.
func TestGetOrBuildTerraformSetup_ConcurrentColdStart(t *testing.T) {
	const n = 50

	var lock sync.RWMutex
	cache := map[string]CachedTerraformSetup{}

	var buildCount int32
	var firstBuild sync.Once
	entered := make(chan struct{}) // closed when the first build starts (lock held)
	release := make(chan struct{}) // holds the first build open to widen contention

	build := func() (terraform.Setup, error) {
		atomic.AddInt32(&buildCount, 1)
		firstBuild.Do(func() { close(entered) })
		<-release
		return terraform.Setup{
			Configuration: terraform.ProviderConfiguration{"token": "test-token"},
		}, nil
	}

	// Barrier so all goroutines are released as close to simultaneously as
	// possible, maximizing contention on the cache/lock.
	var gate sync.WaitGroup
	gate.Add(1)

	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gate.Wait()
			_, err := getOrBuildTerraformSetup(&lock, cache, "provider-config", time.Now, time.Minute, build)
			errs <- err
		}()
	}

	gate.Done() // release the herd
	<-entered   // a build is now in flight, holding the lock

	// Give the contending goroutines time to pile onto the lock while the build
	// is held open, so the buggy TryLock path deterministically reports the error.
	time.Sleep(25 * time.Millisecond)
	close(release)

	wg.Wait()
	close(errs)

	var failures int
	for err := range errs {
		if err != nil {
			failures++
			if !strings.Contains(err.Error(), errGitHubTokenNotReady) {
				t.Errorf("unexpected error: %v", err)
			}
		}
	}

	if failures != 0 {
		t.Errorf("expected 0 callers to fail, got %d/%d with %q", failures, n, errGitHubTokenNotReady)
	}
	if got := atomic.LoadInt32(&buildCount); got != 1 {
		t.Errorf("expected exactly 1 build (single-flight), got %d", got)
	}
}

// TestGetOrBuildTerraformSetup_CachesUntilExpiry verifies the cache fast path:
// a second call within the TTL returns the cached setup without rebuilding, and
// a call after expiry rebuilds.
func TestGetOrBuildTerraformSetup_CachesUntilExpiry(t *testing.T) {
	var lock sync.RWMutex
	cache := map[string]CachedTerraformSetup{}

	var buildCount int32
	build := func() (terraform.Setup, error) {
		atomic.AddInt32(&buildCount, 1)
		return terraform.Setup{}, nil
	}

	now := time.Now()
	clock := func() time.Time { return now }

	if _, err := getOrBuildTerraformSetup(&lock, cache, "pc", clock, time.Minute, build); err != nil {
		t.Fatalf("first call: unexpected error: %v", err)
	}
	if _, err := getOrBuildTerraformSetup(&lock, cache, "pc", clock, time.Minute, build); err != nil {
		t.Fatalf("second call: unexpected error: %v", err)
	}
	if got := atomic.LoadInt32(&buildCount); got != 1 {
		t.Fatalf("expected cached second call (1 build), got %d builds", got)
	}

	// Advance past the TTL: the setup should be rebuilt.
	now = now.Add(2 * time.Minute)
	if _, err := getOrBuildTerraformSetup(&lock, cache, "pc", clock, time.Minute, build); err != nil {
		t.Fatalf("post-expiry call: unexpected error: %v", err)
	}
	if got := atomic.LoadInt32(&buildCount); got != 2 {
		t.Fatalf("expected rebuild after expiry (2 builds), got %d builds", got)
	}
}

// TestTFSetupCacheTTLOutlivedByToken verifies the cache expires far enough ahead
// of the GitHub App installation token that a caller still holding a Setup —
// notably upjet's async external client, which keeps one for a whole create or
// update — cannot make calls with an already-expired token and get back
// 401 Bad credentials.
func TestTFSetupCacheTTLOutlivedByToken(t *testing.T) {
	if tfSetupCacheTTL <= 0 {
		t.Fatalf("tfSetupCacheTTL must be positive, got %s", tfSetupCacheTTL)
	}

	if got := tfSetupCacheTTL + tfSetupMaxHold; got > githubInstallationTokenLifetime {
		t.Errorf("a Setup taken at the end of the TTL and held for %s outlives its %s token by %s; lower tfSetupCacheTTL",
			tfSetupMaxHold, githubInstallationTokenLifetime, got-githubInstallationTokenLifetime)
	}
}

// TestGetProviderConfigCacheNameErrors tests the error cases for unknown kinds and managed resource types
func TestGetProviderConfigCacheNameErrors(t *testing.T) {
	// Check error for nil references
	if _, err := getProviderConfigCacheName(&fake.LegacyManaged{}); err == nil {
		t.Error("getProviderConfigCacheName did not error when passed legacy resource with nil provider reference")
	}

	if _, err := getProviderConfigCacheName(&fake.ModernManaged{}); err == nil {
		t.Error("getProviderConfigCacheName did not error when passed modern resource with nil provider reference")
	}

	pcr := fake.TypedProviderConfigReferencer{Ref: &xpv2.ProviderConfigReference{Name: "foo", Kind: "NotAProviderConfigActually"}}
	if _, err := getProviderConfigCacheName(&fake.ModernManaged{TypedProviderConfigReferencer: pcr}); err == nil {
		t.Error("getProviderConfigCacheName did not error when passed modern resource with unknown provider config kind")
	}
}

// TestProviderConfigCacheNameNoCollisions verifies that users cannot accidentally or intentionally
//
//	create cache collision over namespace or kind boundaries
func TestProviderConfigCacheNameNoCollisions(t *testing.T) {
	// TODO: this would be a good use for a property based test that covers the full extent of input domain of names and namespaces in kubernetes
	nsA := "foo"
	nsB := "bar"
	nameA := "baz"
	nameB := "bay"

	kindModernCluster := "ClusterProviderConfig"
	kindModernNamespaced := "ProviderConfig"

	LegacyPcrA := fake.LegacyProviderConfigReferencer{Ref: &xpv2.Reference{Name: nameA}}
	LegacyPcrB := fake.LegacyProviderConfigReferencer{Ref: &xpv2.Reference{Name: nameB}}

	ModernPcrNamespacedA := fake.TypedProviderConfigReferencer{Ref: &xpv2.ProviderConfigReference{Name: nameA, Kind: kindModernNamespaced}}
	ModernPcrNamespacedB := fake.TypedProviderConfigReferencer{Ref: &xpv2.ProviderConfigReference{Name: nameB, Kind: kindModernNamespaced}}

	ModernPcrClusterA := fake.TypedProviderConfigReferencer{Ref: &xpv2.ProviderConfigReference{Name: nameA, Kind: kindModernCluster}}
	ModernPcrClusterB := fake.TypedProviderConfigReferencer{Ref: &xpv2.ProviderConfigReference{Name: nameB, Kind: kindModernCluster}}

	// Name each distinct configuration for clearer error messages
	type namedConfig struct {
		name string
		res  resource.Managed
	}

	resources := []namedConfig{
		// Legacy references with distinct names
		{"Legacy-A", &fake.LegacyManaged{LegacyProviderConfigReferencer: LegacyPcrA}},
		{"Legacy-B", &fake.LegacyManaged{LegacyProviderConfigReferencer: LegacyPcrB}},

		// Modern Cluster scoped with distinct names
		{"Modern-Cluster-A", &fake.ModernManaged{TypedProviderConfigReferencer: ModernPcrClusterA}},
		{"Modern-Cluster-B", &fake.ModernManaged{TypedProviderConfigReferencer: ModernPcrClusterB}},

		// Moden Namespaced, with the same same pair of references duplicated to different namespaces on the object
		// namespace A
		{"Modern-Namespaced-A-A", &fake.ModernManaged{Namespace: nsA, TypedProviderConfigReferencer: ModernPcrNamespacedA}},
		{"Modern-Namespaced-A-B", &fake.ModernManaged{Namespace: nsA, TypedProviderConfigReferencer: ModernPcrNamespacedB}},
		// namespace B
		{"Modern-Namespaced-B-A", &fake.ModernManaged{Namespace: nsB, TypedProviderConfigReferencer: ModernPcrNamespacedA}},
		{"Modern-Namespaced-B-B", &fake.ModernManaged{Namespace: nsB, TypedProviderConfigReferencer: ModernPcrNamespacedB}},
	}

	// Check pairwise inequality of cache-keys

	for idx, nc1 := range resources {
		name1, err := getProviderConfigCacheName(nc1.res)
		if err != nil {
			t.Errorf("getProviderCacheCachename returned error for validly referenced resource %s: %v", nc1.name, err)
		}
		for _, nc2 := range resources[idx+1:] {

			name2, err := getProviderConfigCacheName(nc2.res)
			if err != nil {
				t.Errorf("getProviderCacheCacheName returned error for validly referenced resource %s: %v", nc2.name, err)
			}

			if name1 == name2 {
				t.Errorf("getProviderCacheCacheName returned colliding cache key '%s' for resources '%s' and %s", name1, nc1.name, nc2.name)
			}
		}
	}

}
