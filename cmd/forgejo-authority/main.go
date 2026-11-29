package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ngaut/agent-git-service/internal/forgejointegration"
	"github.com/ngaut/agent-git-service/internal/integrations"
)

func main() {
	configPath := flag.String("config", "", "path to AGS integrations YAML")
	mode := flag.String("mode", "plan", "workflow mode: plan/apply/verify, onboard-plan/onboard-apply/onboard-verify, or seed-plan/seed-apply/seed-verify")
	operatorTokenFile := flag.String("operator-token-file", "", "optional shared Forgejo admin token file for this command")
	expectedPlan := flag.String("expected-plan", "", "exact non-secret plan fingerprint required by onboard-apply or seed-apply")
	sourceRepo := flag.String("source-repo", "", "absolute source AGS bare repository for an initial seed")
	sourceSHA := flag.String("source-sha", "", "full current source base SHA for an initial seed")
	timeout := flag.Duration("timeout", 30*time.Second, "Forgejo API operation timeout")
	var repos repoFlag
	flag.Var(&repos, "repo", "restrict plan/apply/verify to this repository (AGS or Forgejo owner/name); repeatable; default is every enabled mapping")
	flag.Parse()
	modeName := strings.ToLower(strings.TrimSpace(*mode))
	if strings.HasPrefix(modeName, "seed-") && strings.TrimSpace(*operatorTokenFile) != "" {
		fail("seed modes use only the configured projection credential; -operator-token-file is not accepted")
	}
	if (strings.HasPrefix(modeName, "onboard-") || strings.HasPrefix(modeName, "seed-")) && len(repos) != 1 {
		fail("onboarding requires exactly one -repo using its AGS owner/name")
	}

	if strings.TrimSpace(*configPath) == "" {
		fail("-config is required")
	}
	fileCfg, err := integrations.LoadFile(*configPath)
	if err != nil {
		fail(err.Error())
	}
	if err := validateAuthorityConfig(fileCfg); err != nil {
		fail(err.Error())
	}
	cfg := fileCfg.Forgejo.ToForgejoIntegrationConfig()
	if !strings.HasPrefix(modeName, "seed-") {
		if path := strings.TrimSpace(*operatorTokenFile); path != "" {
			cfg.AuthorityPolicyToken = ""
			cfg.AuthorityPolicyTokenFile = path
		}
		cfg, err = forgejointegration.LoadAuthorityPolicyTokenFile(cfg)
		if err != nil {
			fail(err.Error())
		}
		if cfg.AuthorityPolicyTokenFile != "" && cfg.AuthorityPolicyToken == "" {
			fail("Forgejo authority operator credential is empty")
		}
		if cfg.AuthorityPolicyToken != "" {
			cfg.Token = cfg.AuthorityPolicyToken
		}
	}
	cfg, err = forgejointegration.LoadTokenFile(cfg)
	if err != nil {
		fail(err.Error())
	}
	cfg, err = forgejointegration.LoadWebhookSecretFile(cfg)
	if err != nil {
		fail(err.Error())
	}
	integration := forgejointegration.New(cfg, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	var plans any
	switch modeName {
	case "plan":
		plans, err = integration.PlanSelectedRepositoryAuthority(ctx, repos)
	case "apply":
		plans, err = integration.ApplySelectedRepositoryAuthority(ctx, repos)
	case "verify":
		plans, err = integration.VerifySelectedRepositoryAuthority(ctx, repos)
	case "onboard-plan":
		plans, err = forgejointegration.NewRepositoryOnboarding(cfg, onboardingOptions(fileCfg, repos[0])).Plan(ctx, repos[0])
	case "onboard-apply":
		plans, err = forgejointegration.NewRepositoryOnboarding(cfg, onboardingOptions(fileCfg, repos[0])).Apply(ctx, repos[0], *expectedPlan)
	case "onboard-verify":
		plans, err = forgejointegration.NewRepositoryOnboarding(cfg, onboardingOptions(fileCfg, repos[0])).Verify(ctx, repos[0])
	case "seed-plan":
		plans, err = forgejointegration.NewRepositorySeeder(cfg).Plan(ctx, repos[0], *sourceRepo, *sourceSHA)
	case "seed-apply":
		plans, err = forgejointegration.NewRepositorySeeder(cfg).Apply(ctx, repos[0], *sourceRepo, *sourceSHA, *expectedPlan)
	case "seed-verify":
		plans, err = forgejointegration.NewRepositorySeeder(cfg).Verify(ctx, repos[0], *sourceRepo, *sourceSHA)
	default:
		fail("unsupported -mode; use plan/apply/verify, onboard-plan/onboard-apply/onboard-verify, or seed-plan/seed-apply/seed-verify")
	}
	result := map[string]any{"mode": *mode, "repositories": plans, "status": "ok"}
	if len(repos) > 0 {
		result["selected_repositories"] = []string(repos)
	}
	if err != nil {
		result["status"] = "failed"
		result["error"] = err.Error()
	}
	if encodeErr := json.NewEncoder(os.Stdout).Encode(result); encodeErr != nil {
		fail(fmt.Sprintf("encode result: %v", encodeErr))
	}
	if err != nil {
		fail(err.Error())
	}
}

// CI selection and PR projection may intentionally name different providers.
// Enable Actions only for an explicit CI binding to this exact projection.
func onboardingOptions(cfg integrations.Config, repository string) forgejointegration.RepositoryOnboardingOptions {
	binding, exists := cfg.CI.Repositories[repository]
	name := binding.Backend
	if name == "" {
		name = cfg.CI.Default
	}
	backend := cfg.CI.Backends[name]
	mapping := cfg.Forgejo.Repos[repository]
	return forgejointegration.RepositoryOnboardingOptions{RequireActions: exists && backend.Kind == "forgejo" && binding.Repository == mapping.Owner+"/"+mapping.Repo && strings.TrimRight(backend.URL, "/") == strings.TrimRight(cfg.Forgejo.BaseURL, "/")}
}

func validateAuthorityConfig(fileCfg integrations.Config) error {
	_, alertTargets, alertingOK, err := fileCfg.ResolveOutboundEventTargets(integrations.OutboundEventProjectionDrift)
	if err != nil {
		return fmt.Errorf("projection_drift alert target: %w", err)
	}
	if !alertingOK || len(alertTargets) == 0 {
		return fmt.Errorf("projection_drift alert target is required before Forgejo authority onboarding")
	}
	return nil
}

// repoFlag collects repeatable -repo selectors.
type repoFlag []string

func (f *repoFlag) String() string { return strings.Join(*f, ",") }

func (f *repoFlag) Set(value string) error {
	value = strings.TrimSpace(value)
	if value == "" {
		return fmt.Errorf("-repo must not be empty")
	}
	*f = append(*f, value)
	return nil
}

func fail(message string) {
	_, _ = fmt.Fprintln(os.Stderr, message)
	os.Exit(1)
}
