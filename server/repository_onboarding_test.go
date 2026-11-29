package server

import (
	"errors"
	"os"
	"testing"

	"github.com/ngaut/agent-git-service/config"
	"github.com/ngaut/agent-git-service/internal/integrations"
	"github.com/ngaut/agent-git-service/internal/onboardingtest"
)

func TestRemoteOnboardingFileOwnershipSurvivesStartupOverridesAndRestart(t *testing.T) {
	f := onboardingtest.New(t, true)
	cfg := config.Config{IntegrationsConfigFile: f.ConfigPath, ForgejoIntegrationEnabled: false, ForgejoIntegrationBaseURL: "https://stale.example.test", ForgejoIntegrationToken: "stale-fixture-token", ForgejoIntegrationRepoMapFile: "/fixture/missing-legacy-map.json"}
	load := func() {
		store, err := initRepositoryConfiguration(cfg)
		if err != nil {
			t.Fatal(err)
		}
		forgejo, err := initForgejoIntegration(cfg)
		if err != nil {
			t.Fatal(err)
		}
		ci, err := initCIBackends(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err = bindRepositoryConfiguration(store, forgejo, ci); err != nil {
			t.Fatal(err)
		}
		f.Svc.RepositoryConfiguration = store
		f.Svc.ForgejoIntegration = forgejo
		f.Svc.CI = ci
	}
	load()
	request := f.Request()
	plan, err := f.Svc.PlanRepositoryOnboarding(f.Context, f.Repo.FullName, request)
	if err != nil {
		t.Fatal(err)
	}
	request.ExpectedPlan = plan.Fingerprint
	result, err := f.Svc.ApplyRepositoryOnboarding(f.Context, f.Repo.FullName, request)
	if err != nil || !result.Ready {
		t.Fatalf("apply=%+v err=%v", result, err)
	}
	load()
	status, err := f.Svc.RepositoryOnboardingStatus(f.Context, f.Repo.FullName)
	if err != nil || !status.Ready || status.Fingerprint != result.Fingerprint {
		t.Fatalf("restart=%+v err=%v", status, err)
	}
	if method, ok := f.Svc.ForgejoIntegration.ConfiguredMergeMethod(f.Repo.FullName); !ok || method != "fast-forward-only" {
		t.Fatal("restart did not load persisted merge authority")
	}
	selection, err := f.Svc.CISelection(f.Repo.FullName)
	if err != nil || selection.Binding.RequiredChecks == nil {
		t.Fatalf("CI restart lost explicit empty policy: %+v %v", selection, err)
	}
}

func TestRemoteOnboardingRejectsConfigurationChangeDuringAdapterConstruction(t *testing.T) {
	f := onboardingtest.New(t, true)
	cfg := config.Config{IntegrationsConfigFile: f.ConfigPath}
	store, err := initRepositoryConfiguration(cfg)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(f.ConfigPath)
	raw = append(raw, []byte("\n# changed during startup\n")...)
	if err = os.WriteFile(f.ConfigPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = bindRepositoryConfiguration(store, f.Svc.ForgejoIntegration, f.Svc.CI); !errors.Is(err, integrations.ErrRepositoryConfigurationChanged) {
		t.Fatalf("startup mixed file generations: %v", err)
	}
}
