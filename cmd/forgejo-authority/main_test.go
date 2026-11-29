package main

import (
	"strings"
	"testing"

	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/integrations"
)

func TestValidateAuthorityConfigRequiresProjectionDriftTarget(t *testing.T) {
	if err := validateAuthorityConfig(integrations.Config{}); err == nil || !strings.Contains(err.Error(), "projection_drift") {
		t.Fatalf("expected missing target failure, got %v", err)
	}

	cfg := integrations.Config{Outbound: integrations.OutboundConfig{
		Targets: map[string]integrations.OutboundTargetConfig{
			"ops": {Type: integrations.OutboundTargetTypeFeishuWebhook, Enabled: true, WebhookURL: "https://example.invalid/hook"},
		},
		Events: map[string]integrations.OutboundEventConfig{
			integrations.OutboundEventProjectionDrift: {Enabled: true, Targets: []string{"ops"}},
		},
	}}
	if err := validateAuthorityConfig(cfg); err != nil {
		t.Fatalf("expected valid projection target: %v", err)
	}
}

func TestOnboardingActionsFollowExactSelectedCI(t *testing.T) {
	cfg := integrations.Config{
		Forgejo: integrations.ForgejoConfig{BaseURL: "https://forgejo.example.test", Repos: map[string]integrations.ForgejoRepoConfig{"source/widget": {Owner: "mirror", Repo: "widget"}}},
		CI:      cibackend.Config{Backends: map[string]cibackend.BackendConfig{"jobs": {Kind: "forgejo", URL: "https://forgejo.example.test/"}}, Repositories: map[string]cibackend.Binding{"source/widget": {Backend: "jobs", Repository: "mirror/widget"}}},
	}
	if !onboardingOptions(cfg, "source/widget").RequireActions {
		t.Fatal("exact Forgejo CI did not require Actions")
	}
	binding := cfg.CI.Repositories["source/widget"]
	binding.Repository = "other/widget"
	cfg.CI.Repositories["source/widget"] = binding
	if onboardingOptions(cfg, "source/widget").RequireActions {
		t.Fatal("unrelated CI repository enabled projection Actions")
	}
	delete(cfg.CI.Repositories, "source/widget")
	if onboardingOptions(cfg, "source/widget").RequireActions {
		t.Fatal("missing explicit CI binding enabled Actions")
	}
}

func TestRepoFlagCollectsRepeatableSelectors(t *testing.T) {
	var repos repoFlag
	for _, value := range []string{"jackie/lumi", " ci/widget "} {
		if err := repos.Set(value); err != nil {
			t.Fatalf("set %q: %v", value, err)
		}
	}
	if got := repos.String(); got != "jackie/lumi,ci/widget" {
		t.Fatalf("unexpected selectors: %q", got)
	}
	if err := repos.Set("  "); err == nil {
		t.Fatal("empty -repo was accepted")
	}
}
