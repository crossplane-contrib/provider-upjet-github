/*
Copyright 2021 Upbound Inc.
*/

package clients

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	tfsdk "github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/upjet/v2/pkg/terraform"

	clusterv1beta1 "github.com/crossplane-contrib/provider-upjet-github/apis/cluster/v1beta1"
	namespacedv1beta1 "github.com/crossplane-contrib/provider-upjet-github/apis/namespaced/v1beta1"
)

const (
	// error messages
	errNoProviderConfig              = "no providerConfigRef provided"
	errGetProviderConfig             = "cannot get referenced ProviderConfig"
	errTrackUsage                    = "cannot track ProviderConfig usage"
	errExtractCredentials            = "cannot extract credentials"
	errUnmarshalCredentials          = "cannot unmarshal github credentials as JSON"
	errProviderConfigurationBuilder  = "cannot build configuration for terraform provider block"
	errTerraformProviderMissingOwner = "github provider app_auth needs owner key to be set"
	errGitHubTokenNotReady           = "github token not ready yet"

	// provider config variables
	keyBaseURL               = "base_url"
	keyOwner                 = "owner"
	keyToken                 = "token"
	keyAppAuth               = "app_auth"
	keyAppAuthID             = "id"
	keyAppAuthInstallationID = "installation_id"
	keyAppAuthPemFile        = "pem_file"
	keyWriteDelayMs          = "write_delay_ms"
	keyReadDelayMs           = "read_delay_ms"
	keyRetryDelayMs          = "retry_delay_ms"
	keyMaxRetries            = "max_retries"
	keyRetryableErrors       = "retryable_errors"
)

type appAuth struct {
	ID             string `json:"id"`
	InstallationID string `json:"installation_id"`
	AuthPemFile    string `json:"pem_file"`
}

type githubConfig struct {
	BaseURL         *string    `json:"base_url,omitempty"`
	Owner           *string    `json:"owner,omitempty"`
	Token           *string    `json:"token,omitempty"`
	AppAuth         *[]appAuth `json:"app_auth,omitempty"`
	WriteDelayMs    *int       `json:"write_delay_ms,omitempty"`
	ReadDelayMs     *int       `json:"read_delay_ms,omitempty"`
	RetryDelayMs    *int       `json:"retry_delay_ms,omitempty"`
	MaxRetries      *int       `json:"max_retries,omitempty"`
	RetryableErrors []int      `json:"retryable_errors,omitempty"`
}

// setCredentialConfigs will add credential type fields (Owner, Token, AppAuth) to terraform providerConfiguration
func setCredentialConfigs(creds githubConfig, cnf terraform.ProviderConfiguration) (terraform.ProviderConfiguration, error) {
	if creds.Owner != nil {
		cnf[keyOwner] = *creds.Owner
	}

	if creds.Token != nil {
		cnf[keyToken] = *creds.Token
	}

	if creds.AppAuth != nil {
		if creds.Owner == nil {
			return cnf, errors.Errorf(errTerraformProviderMissingOwner)
		}

		aaList := make([]map[string]any, 0, 1)

		aa := map[string]any{
			keyAppAuthID:             (*creds.AppAuth)[0].ID,
			keyAppAuthInstallationID: (*creds.AppAuth)[0].InstallationID,
			keyAppAuthPemFile:        (*creds.AppAuth)[0].AuthPemFile,
		}

		aaList = append(aaList, aa)
		cnf[keyAppAuth] = aaList
	}

	return cnf, nil
}

// setParameterConfigs will add configuration type fields (WriteDelayMs, ReadDelayMs, RetryDelayMs, MaxRetries, RetryableErrors) to terraform providerConfiguration
func setParameterConfigs(creds githubConfig, cnf terraform.ProviderConfiguration) terraform.ProviderConfiguration {
	if creds.WriteDelayMs != nil {
		cnf[keyWriteDelayMs] = *creds.WriteDelayMs
	}

	if creds.ReadDelayMs != nil {
		cnf[keyReadDelayMs] = *creds.ReadDelayMs
	}

	if creds.RetryDelayMs != nil {
		cnf[keyRetryDelayMs] = *creds.RetryDelayMs
	}

	if creds.MaxRetries != nil {
		cnf[keyMaxRetries] = *creds.MaxRetries
	}

	if creds.RetryableErrors != nil {
		cnf[keyRetryableErrors] = creds.RetryableErrors
	}

	return cnf
}

func terraformProviderConfigurationBuilder(creds githubConfig) (terraform.ProviderConfiguration, error) {
	cnf := terraform.ProviderConfiguration{}

	if creds.BaseURL != nil {
		cnf[keyBaseURL] = *creds.BaseURL
	}

	cnf, err := setCredentialConfigs(creds, cnf)
	if err != nil {
		return cnf, errors.Errorf(errTerraformProviderMissingOwner)
	}

	cnf = setParameterConfigs(creds, cnf)

	return cnf, nil
}

// The terraform provider currently doesn't refresh installation tokens automatically
// Therefore, the terraform provider config needs to be refreshed at least every hour
// Once this PR is merged to terraform provider, the cache expiry can be removed
// https://github.com/integrations/terraform-provider-github/pull/2695

type CachedTerraformSetup struct {
	setup  *terraform.Setup
	expiry time.Time
}

const (
	// githubInstallationTokenLifetime is how long a GitHub App installation
	// token stays valid after the terraform provider mints it.
	githubInstallationTokenLifetime = time.Hour

	// tfSetupMaxHold is the longest a caller may hold a Setup between taking it
	// from the cache and making its last GitHub API call with it. The cache TTL
	// has to leave room for this, not just for the moment of the cache read:
	// upjet's async external client captures the Setup when an operation starts
	// and reuses it for that whole operation, which can run for minutes. With a
	// TTL close to the token lifetime, an operation starting near the end of the
	// window makes its calls against an already-expired token and GitHub answers
	// 401 Bad credentials.
	tfSetupMaxHold = time.Minute * 30

	tfSetupCacheTTL = githubInstallationTokenLifetime - tfSetupMaxHold
)

// TerraformSetupBuilder builds Terraform a terraform.SetupFn function which returns Terraform provider setup configuration
//
//gocyclo:ignore
func TerraformSetupBuilder(tfProvider *schema.Provider, l logging.Logger) terraform.SetupFn {
	var tfSetupLock sync.RWMutex
	tfSetups := make(map[string]CachedTerraformSetup)
	return func(ctx context.Context, client client.Client, mg resource.Managed) (terraform.Setup, error) {
		configRefName, err := getProviderConfigCacheName(mg)
		if err != nil {
			return terraform.Setup{}, errors.Wrap(err, "cannot get provider config name")
		}

		return getOrBuildTerraformSetup(&tfSetupLock, tfSetups, configRefName, time.Now, tfSetupCacheTTL,
			func() (terraform.Setup, error) {
				ps := terraform.Setup{}

				pcSpec, err := resolveProviderConfig(ctx, client, mg)
				if err != nil {
					return terraform.Setup{}, errors.Wrap(err, "cannot resolve provider config")
				}

				data, err := resource.CommonCredentialExtractor(ctx, pcSpec.Credentials.Source, client, pcSpec.Credentials.CommonCredentialSelectors)
				if err != nil {
					return ps, errors.Wrap(err, errExtractCredentials)
				}

				creds := githubConfig{}
				if data != nil {
					if err := json.Unmarshal(data, &creds); err != nil {
						return ps, errors.Wrap(err, errUnmarshalCredentials)
					}
				}

				ps.Configuration, err = terraformProviderConfigurationBuilder(creds)
				if err != nil {
					return ps, errors.Wrap(err, errProviderConfigurationBuilder)
				}

				if err := configureNoForkGithubClient(ctx, &ps, *tfProvider); err != nil {
					return ps, errors.Wrap(err, "failed to configure the Terraform Github provider meta")
				}

				l.Info("Refreshed Github Token", "configName", configRefName)
				return ps, nil
			})
	}
}

// getOrBuildTerraformSetup returns a cached terraform.Setup for configRefName,
// building (and caching) one via build if none is cached or the cached entry has
// expired. Concurrent callers for the same ProviderConfig are collapsed to a
// single build; the losers wait for it rather than erroring.
func getOrBuildTerraformSetup(
	lock *sync.RWMutex,
	cache map[string]CachedTerraformSetup,
	configRefName string,
	now func() time.Time,
	ttl time.Duration,
	build func() (terraform.Setup, error),
) (terraform.Setup, error) {
	// Fast path: return a cached, unexpired setup under a read lock.
	lock.RLock()
	tfSetup, ok := cache[configRefName]
	lock.RUnlock()
	if ok && tfSetup.expiry.After(now()) {
		return *tfSetup.setup, nil
	}

	// Slow path: block for the write lock rather than erroring. On cold start
	// this collapses a herd of concurrent reconciles into a single build; the
	// losers wait here and then hit the cache populated below.
	lock.Lock()
	defer lock.Unlock()

	// Double-checked: another goroutine may have built or refreshed the setup
	// while we waited for the lock.
	if tfSetup, ok := cache[configRefName]; ok && tfSetup.expiry.After(now()) {
		return *tfSetup.setup, nil
	}

	ps, err := build()
	if err != nil {
		return terraform.Setup{}, err
	}
	cache[configRefName] = CachedTerraformSetup{
		setup:  &ps,
		expiry: now().Add(ttl),
	}
	return ps, nil
}

func configureNoForkGithubClient(ctx context.Context, ps *terraform.Setup, p schema.Provider) error {
	// Please be aware that this implementation relies on the schema.Provider
	// parameter `p` being a non-pointer. This is because normally
	// the Terraform plugin SDK normally configures the provider
	// only once and using a pointer argument here will cause
	// race conditions between resources referring to different
	// ProviderConfigs.
	diag := p.Configure(context.WithoutCancel(ctx), &tfsdk.ResourceConfig{
		Config: ps.Configuration,
	})
	if diag != nil && diag.HasError() {
		return errors.Errorf("failed to configure the provider: %v", diag)
	}
	ps.Meta = p.Meta()
	return nil
}

func toSharedPCSpec(pc *clusterv1beta1.ProviderConfig) (*namespacedv1beta1.ProviderConfigSpec, error) {
	if pc == nil {
		return nil, nil
	}
	data, err := json.Marshal(pc.Spec)
	if err != nil {
		return nil, err
	}

	var mSpec namespacedv1beta1.ProviderConfigSpec
	err = json.Unmarshal(data, &mSpec)
	return &mSpec, err
}

func getProviderConfigCacheName(mg resource.Managed) (string, error) {
	// We need to distinguish between the different cases of ProviderConfigs more deeply than just by name, otherwise we get collisions on the cache, loading the wrong setup
	switch managed := mg.(type) {
	case resource.LegacyManaged: //nolint:staticcheck // cluster-scoped MRs are legacy
		pcr := managed.GetProviderConfigReference()

		if pcr == nil {
			return "", fmt.Errorf("legacy resource '%s/%s' had nil providerConfigRef. This should not happen unless CRD-level defaulting failed", managed.GetObjectKind(), managed.GetName())
		}

		return fmt.Sprintf("LegacyProviderConfig/%s", managed.GetProviderConfigReference().Name), nil
	case resource.ModernManaged:
		// Modern managed resources can be either clusterwide or namespaced, depending on kind
		// We need to distinguish both between clusterwide and namespaced resources with the same name, but also between namespaces
		pcr := managed.GetProviderConfigReference()

		if pcr == nil {
			return "", fmt.Errorf("modern Resource '%s/%s/%s' had nil providerConfigRef. This should not happen unless CRD-level defaulting failed", managed.GetObjectKind(), managed.GetNamespace(), managed.GetName())
		}

		switch pcr.Kind {
		case "ClusterProviderConfig":
			return fmt.Sprintf("ClusterProviderConfig/%s", pcr.Name), nil

		case "ProviderConfig":
			return fmt.Sprintf("ProviderConfig/%s/%s", mg.GetNamespace(), pcr.Name), nil

		default:
			return "", fmt.Errorf("managed resource had unknown providerconfig kind: %s", pcr.Kind)

		}

	default:
		return "", errors.New("resource is not a managed resource")
	}
}

func resolveProviderConfig(ctx context.Context, crClient client.Client, mg resource.Managed) (*namespacedv1beta1.ProviderConfigSpec, error) {
	switch managed := mg.(type) {
	case resource.LegacyManaged: //nolint:staticcheck // cluster-scoped MRs are legacy
		return resolveLegacy(ctx, crClient, managed)
	case resource.ModernManaged:
		return resolveModern(ctx, crClient, managed)
	default:
		return nil, errors.New("resource is not a managed resource")
	}
}

func resolveLegacy(ctx context.Context, client client.Client, mg resource.LegacyManaged) (*namespacedv1beta1.ProviderConfigSpec, error) { //nolint:staticcheck // cluster-scoped MRs are legacy
	configRef := mg.GetProviderConfigReference()
	if configRef == nil {
		return nil, errors.New(errNoProviderConfig)
	}
	pc := &clusterv1beta1.ProviderConfig{}
	if err := client.Get(ctx, types.NamespacedName{Name: configRef.Name}, pc); err != nil {
		return nil, errors.Wrap(err, errGetProviderConfig)
	}

	t := resource.NewLegacyProviderConfigUsageTracker(client, &clusterv1beta1.ProviderConfigUsage{})
	if err := t.Track(ctx, mg); err != nil {
		return nil, errors.Wrap(err, errTrackUsage)
	}

	return toSharedPCSpec(pc)
}

func resolveModern(ctx context.Context, crClient client.Client, mg resource.ModernManaged) (*namespacedv1beta1.ProviderConfigSpec, error) {
	configRef := mg.GetProviderConfigReference()
	if configRef == nil {
		return nil, errors.New(errNoProviderConfig)
	}

	pcRuntimeObj, err := crClient.Scheme().New(namespacedv1beta1.SchemeGroupVersion.WithKind(configRef.Kind))
	if err != nil {
		return nil, errors.Wrap(err, "unknown GVK for ProviderConfig")
	}
	pcObj, ok := pcRuntimeObj.(client.Object)
	if !ok {
		// This indicates a programming error, types are not properly generated
		return nil, errors.New(" is not an Object")
	}

	// Namespace will be ignored if the PC is a cluster-scoped type
	if err := crClient.Get(ctx, types.NamespacedName{Name: configRef.Name, Namespace: mg.GetNamespace()}, pcObj); err != nil {
		return nil, errors.Wrap(err, errGetProviderConfig)
	}

	var pcSpec namespacedv1beta1.ProviderConfigSpec
	pcu := &namespacedv1beta1.ProviderConfigUsage{}
	switch pc := pcObj.(type) {
	case *namespacedv1beta1.ProviderConfig:
		pcSpec = pc.Spec
		if pcSpec.Credentials.SecretRef != nil {
			pcSpec.Credentials.SecretRef.Namespace = mg.GetNamespace()
		}
	case *namespacedv1beta1.ClusterProviderConfig:
		pcSpec = pc.Spec
	default:
		return nil, errors.New("unknown provider config type")
	}
	t := resource.NewProviderConfigUsageTracker(crClient, pcu)
	if err := t.Track(ctx, mg); err != nil {
		return nil, errors.Wrap(err, errTrackUsage)
	}
	return &pcSpec, nil
}
