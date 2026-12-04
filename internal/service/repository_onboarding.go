package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"time"

	"github.com/ngaut/agent-git-service/internal/cibackend"
	"github.com/ngaut/agent-git-service/internal/db"
	"github.com/ngaut/agent-git-service/internal/forgejointegration"
	"github.com/ngaut/agent-git-service/internal/integrations"
	"gorm.io/gorm"
)

var ErrRepositoryOnboardingUnavailable = errors.New("repository onboarding unavailable")

type RepositoryOnboardingRequest struct {
	ForgejoRepository string    `json:"forgejo_repository,omitempty"`
	MergeMethod       string    `json:"merge_method,omitempty"`
	FastForwardAck    *bool     `json:"fast_forward_ack,omitempty"`
	CIBackend         string    `json:"ci_backend,omitempty"`
	RequiredChecks    *[]string `json:"required_checks,omitempty"`
	ExpectedPlan      string    `json:"expected_plan,omitempty"`
}

type RepositoryOnboardingDesired struct {
	ForgejoRepository string    `json:"forgejo_repository"`
	MergeMethod       string    `json:"merge_method"`
	FastForwardAck    bool      `json:"fast_forward_ack"`
	CIBackend         string    `json:"ci_backend"`
	RequiredChecks    *[]string `json:"required_checks"`
}

type RepositoryOnboarding struct {
	Schema          string                                       `json:"schema"`
	Repository      string                                       `json:"repository"`
	RepositoryID    uint                                         `json:"repository_id"`
	BaseBranch      string                                       `json:"base_branch"`
	SourceSHA       string                                       `json:"source_sha"`
	Fingerprint     string                                       `json:"fingerprint"`
	Desired         RepositoryOnboardingDesired                  `json:"desired"`
	Configured      bool                                         `json:"configured"`
	Loaded          bool                                         `json:"loaded"`
	ProviderReady   bool                                         `json:"provider_ready"`
	Seeded          bool                                         `json:"seeded"`
	Ready           bool                                         `json:"ready"`
	Changes         []string                                     `json:"changes"`
	Blockers        []string                                     `json:"blockers"`
	RemainingSteps  []string                                     `json:"remaining_steps"`
	CompletedStages []string                                     `json:"completed_stages"`
	Provider        *forgejointegration.RepositoryOnboardingPlan `json:"provider,omitempty"`
	Seed            *forgejointegration.RepositorySeedPlan       `json:"seed,omitempty"`
}

type repositoryOnboardingWork struct {
	readback    RepositoryOnboarding
	repo        db.Repository
	snapshot    *integrations.RepositoryConfiguration
	mapping     integrations.ForgejoRepoConfig
	binding     cibackend.Binding
	operator    *forgejointegration.RepositoryOnboarding
	seeder      *forgejointegration.RepositorySeeder
	sourcePath  string
	beforeWrite func(context.Context) error
}

// requireRepositoryOnboardingOperator never uses GetCurrentUser's historical
// fallback. Native repository admin alone cannot mutate server provider policy.
func (s *Service) requireRepositoryOnboardingOperator(ctx context.Context, fullName string) (db.Repository, error) {
	if err := s.requireReplicationAdministrator(ctx); err != nil {
		return db.Repository{}, err
	}
	actor, _ := UserFromContext(ctx)
	var current db.User
	if err := s.DB.WithContext(ctx).Select("id", "type", "status", "site_admin", "user_kind", "is_anonymous").First(&current, actor.ID).Error; err != nil {
		return db.Repository{}, ErrForbidden
	}
	if !current.SiteAdmin || current.Type != db.TypeUser || current.UserKind != db.UserKindHuman || current.IsAnonymous || !isUserStatusActive(current.Status) {
		return db.Repository{}, ErrForbidden
	}
	if !cibackend.ValidRepository(fullName) {
		return db.Repository{}, ErrValidation
	}
	repo, err := s.projectionRepository(ctx, fullName)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return repo, ErrNotFound
		}
		return repo, err
	}
	permission, err := s.currentRepoAccess(ctx, repo.ID, current.ID)
	if err != nil {
		return repo, err
	}
	if !permission.AtLeast(RepoPermissionAdmin) || repo.Disabled {
		return repo, ErrForbidden
	}
	return repo, nil
}

func (s *Service) RepositoryOnboardingStatus(ctx context.Context, fullName string) (RepositoryOnboarding, error) {
	return s.PlanRepositoryOnboarding(ctx, fullName, RepositoryOnboardingRequest{})
}

func (s *Service) PlanRepositoryOnboarding(ctx context.Context, fullName string, request RepositoryOnboardingRequest) (RepositoryOnboarding, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	work, err := s.planRepositoryOnboarding(ctx, fullName, request)
	return work.readback, err
}

func (s *Service) planRepositoryOnboarding(ctx context.Context, fullName string, request RepositoryOnboardingRequest) (repositoryOnboardingWork, error) {
	var work repositoryOnboardingWork
	repo, err := s.requireRepositoryOnboardingOperator(ctx, fullName)
	if err != nil {
		return work, err
	}
	work.repo = repo
	work.readback = RepositoryOnboarding{Schema: "ags.repository-onboarding.v1", Repository: repo.FullName, RepositoryID: repo.ID, BaseBranch: repo.DefaultBranch, Changes: []string{}, Blockers: []string{}, CompletedStages: []string{}, RemainingSteps: []string{"verify_current_head_pr_projection_and_required_checks"}}
	if s.RepositoryConfiguration == nil {
		return work, ErrRepositoryOnboardingUnavailable
	}
	work.snapshot = s.RepositoryConfiguration.Snapshot()
	if err := s.RepositoryConfiguration.Check(work.snapshot); err != nil {
		return work, err
	}
	cfg := work.snapshot.Config
	mapping, mapped := cfg.Forgejo.Repos[fullName]
	binding, bound := cfg.CI.Repositories[fullName]
	work.readback.Configured = mapped && bound
	work.readback.Loaded = work.readback.Configured
	desired := RepositoryOnboardingDesired{MergeMethod: mapping.DelegatedMergeMethod, CIBackend: binding.Backend, RequiredChecks: binding.RequiredChecks, FastForwardAck: mapping.FastForwardAck != nil && *mapping.FastForwardAck}
	if mapped {
		owner, name := mapping.Owner, mapping.Repo
		parts := strings.Split(fullName, "/")
		if owner == "" {
			owner = parts[0]
		}
		if name == "" {
			name = parts[1]
		}
		desired.ForgejoRepository = owner + "/" + name
	} else {
		owner := cfg.Forgejo.DefaultOwner
		if owner == "" {
			owner = strings.Split(fullName, "/")[0]
		}
		desired.ForgejoRepository = owner + "/" + repo.Name
	}
	if request.ForgejoRepository != "" {
		if mapped && request.ForgejoRepository != desired.ForgejoRepository {
			return work, fmt.Errorf("%w: existing provider destination cannot be reassigned", ErrConflict)
		}
		desired.ForgejoRepository = request.ForgejoRepository
	}
	if request.MergeMethod != "" {
		desired.MergeMethod = request.MergeMethod
	}
	if request.FastForwardAck != nil {
		desired.FastForwardAck = *request.FastForwardAck
	}
	if request.CIBackend != "" {
		desired.CIBackend = request.CIBackend
	}
	if desired.CIBackend == "" {
		desired.CIBackend = cfg.CI.Default
	}
	if request.RequiredChecks != nil {
		checks := append([]string{}, (*request.RequiredChecks)...)
		desired.RequiredChecks = &checks
	}
	if mapped {
		if mapping.Enabled != nil && !*mapping.Enabled || mapping.AutoPR != nil && !*mapping.AutoPR {
			return work, fmt.Errorf("%w: disabled repository policy requires operator migration", ErrConflict)
		}
		if mapping.DelegatedMergeMethod != "" && desired.MergeMethod != mapping.DelegatedMergeMethod {
			return work, fmt.Errorf("%w: existing merge policy cannot be replaced by onboarding", ErrConflict)
		}
		if mapping.DelegatedMergeMethod != "" && mapping.FastForwardAck != nil && desired.FastForwardAck != *mapping.FastForwardAck {
			return work, fmt.Errorf("%w: existing acknowledgement policy cannot be replaced by onboarding", ErrConflict)
		}
		if mapping.BaseBranch != "" && mapping.BaseBranch != repo.DefaultBranch {
			return work, fmt.Errorf("%w: existing mapping base differs", ErrConflict)
		}
	}
	if bound {
		previousBackend := binding.Backend
		if previousBackend == "" {
			previousBackend = cfg.CI.Default
		}
		if previousBackend != desired.CIBackend || binding.Repository != desired.ForgejoRepository || binding.RequiredChecks != nil && !reflect.DeepEqual(binding.RequiredChecks, desired.RequiredChecks) {
			return work, fmt.Errorf("%w: existing CI policy cannot be replaced by onboarding", ErrConflict)
		}
	}
	work.readback.Desired = desired
	if !cibackend.ValidRepository(desired.ForgejoRepository) {
		return work, ErrValidation
	}
	if desired.MergeMethod == "" {
		work.readback.Blockers = append(work.readback.Blockers, "merge_method_required")
	} else if desired.MergeMethod != "fast-forward-only" && desired.MergeMethod != "rebase" && desired.MergeMethod != "squash" {
		return work, ErrValidation
	}
	if desired.FastForwardAck && desired.MergeMethod != "fast-forward-only" {
		return work, ErrValidation
	}
	if desired.RequiredChecks == nil {
		work.readback.Blockers = append(work.readback.Blockers, "required_checks_policy_unknown")
	}
	if !mapped {
		work.readback.Blockers = append(work.readback.Blockers, "repository_not_configured")
	}
	if repo.Private != cfg.Forgejo.PrivateRepos && !(cfg.Forgejo.AllowPublicRepos && !repo.Private) {
		work.readback.Blockers = append(work.readback.Blockers, "native_provider_visibility_policy_conflict")
	}
	backend, ok := cfg.CI.Backends[desired.CIBackend]
	if !ok || backend.Kind != "forgejo" || strings.TrimRight(backend.URL, "/") != strings.TrimRight(cfg.Forgejo.BaseURL, "/") {
		if !bound && request.CIBackend == "" {
			work.readback.Blockers = append(work.readback.Blockers, "forgejo_ci_backend_required")
		} else {
			return work, fmt.Errorf("%w: CI must select a configured backend for the same Forgejo origin", ErrValidation)
		}
	}
	for other, target := range cfg.Forgejo.Repos {
		if other == fullName {
			continue
		}
		owner, name := target.Owner, target.Repo
		parts := strings.SplitN(other, "/", 2)
		if len(parts) != 2 {
			continue
		}
		if owner == "" {
			owner = parts[0]
		}
		if name == "" {
			name = parts[1]
		}
		if strings.EqualFold(owner+"/"+name, desired.ForgejoRepository) {
			return work, fmt.Errorf("%w: provider destination is already owned by another mapping", ErrConflict)
		}
	}
	work.sourcePath, err = s.Git.GetRepoPath(ctx, repo.FullName)
	if err != nil {
		return work, err
	}
	sha, err := exec.CommandContext(ctx, "git", "-C", work.sourcePath, "rev-parse", "--verify", "refs/heads/"+repo.DefaultBranch+"^{commit}").Output()
	if err != nil {
		work.readback.Blockers = append(work.readback.Blockers, "native_default_branch_missing")
	} else {
		work.readback.SourceSHA = strings.TrimSpace(string(sha))
	}
	// Missing configuration is actionable, not a blocker once explicit policy
	// was supplied. Status with unknown policy remains an honest incomplete view.
	if desired.MergeMethod != "" && desired.RequiredChecks != nil {
		filtered := work.readback.Blockers[:0]
		for _, blocker := range work.readback.Blockers {
			if blocker != "repository_not_configured" {
				filtered = append(filtered, blocker)
			}
		}
		work.readback.Blockers = filtered
	}
	if len(work.readback.Blockers) > 0 {
		return work, nil
	}
	parts := strings.Split(desired.ForgejoRepository, "/")
	enabled, autoPR, ack := true, true, desired.FastForwardAck
	work.mapping = integrations.ForgejoRepoConfig{Owner: parts[0], Repo: parts[1], Enabled: &enabled, BaseBranch: repo.DefaultBranch, AutoPR: &autoPR, DelegatedMergeMethod: desired.MergeMethod, FastForwardAck: &ack}
	work.binding = cibackend.Binding{Backend: desired.CIBackend, Repository: desired.ForgejoRepository, RequiredChecks: desired.RequiredChecks}
	ci := cfg.CI
	ci.Repositories = map[string]cibackend.Binding{fullName: work.binding}
	if err := cibackend.Validate(ci); err != nil {
		return work, ErrValidation
	}
	if !reflect.DeepEqual(mapping, work.mapping) || !reflect.DeepEqual(binding, work.binding) {
		work.readback.Changes = append(work.readback.Changes, "persist_and_activate_repository_configuration")
	}
	projection := cfg.Forgejo.ToForgejoIntegrationConfig()
	if cfg.Forgejo.AllowPublicRepos {
		projection.PrivateRepos = repo.Private
	}
	projection.RepoMap = map[string]forgejointegration.RepoMapping{fullName: {Owner: parts[0], Repo: parts[1], Enabled: &enabled, BaseBranch: repo.DefaultBranch, AutoPR: &autoPR, DelegatedMergeMethod: desired.MergeMethod, FastForwardAck: ack}}
	projection, err = forgejointegration.LoadTokenFile(projection)
	if err != nil {
		return work, ErrRepositoryOnboardingUnavailable
	}
	projection, err = forgejointegration.LoadWebhookSecretFile(projection)
	if err != nil {
		return work, ErrRepositoryOnboardingUnavailable
	}
	operator, err := forgejointegration.LoadAuthorityPolicyTokenFile(projection)
	if err != nil || operator.AuthorityPolicyToken == "" {
		return work, ErrRepositoryOnboardingUnavailable
	}
	operator.Token = operator.AuthorityPolicyToken
	_, targets, alerting, err := cfg.ResolveOutboundEventTargets(integrations.OutboundEventProjectionDrift)
	if err != nil || !alerting || len(targets) == 0 {
		return work, ErrRepositoryOnboardingUnavailable
	}
	guard := func(ctx context.Context) error {
		if err := s.RepositoryConfiguration.Check(work.snapshot); err != nil {
			return err
		}
		current, err := s.requireRepositoryOnboardingOperator(ctx, fullName)
		if err != nil {
			return err
		}
		if current.ID != repo.ID || current.DefaultBranch != repo.DefaultBranch || current.Private != repo.Private {
			return ErrConflict
		}
		actual, err := exec.CommandContext(ctx, "git", "-C", work.sourcePath, "rev-parse", "--verify", "refs/heads/"+repo.DefaultBranch+"^{commit}").Output()
		if err != nil || strings.TrimSpace(string(actual)) != work.readback.SourceSHA {
			return ErrConflict
		}
		return nil
	}
	work.beforeWrite = guard
	work.operator = forgejointegration.NewRepositoryOnboarding(operator, forgejointegration.RepositoryOnboardingOptions{RequireActions: true, BeforeWrite: guard})
	work.seeder = forgejointegration.NewRepositorySeeder(projection)
	work.seeder.SetBeforeWrite(guard)
	provider, err := work.operator.Plan(ctx, fullName)
	work.readback.Provider = &provider
	if err != nil {
		return work, fmt.Errorf("%w: provider inspection failed", ErrRepositoryOnboardingUnavailable)
	}
	work.readback.ProviderReady = provider.ProviderReady
	work.readback.Changes = append(work.readback.Changes, provider.Changes...)
	work.readback.Blockers = append(work.readback.Blockers, provider.Blockers...)
	if provider.Repository != nil {
		seed, err := work.seeder.Plan(ctx, fullName, work.sourcePath, work.readback.SourceSHA)
		seed.SourceRepo = ""  // Host paths are not part of the remote API.
		seed.Fingerprint = "" // The host-local seed plan also binds the local path.
		work.readback.Seed = &seed
		if err != nil {
			return work, fmt.Errorf("%w: seed inspection failed", ErrRepositoryOnboardingUnavailable)
		}
		work.readback.Seeded = seed.Seeded
		work.readback.Blockers = append(work.readback.Blockers, seed.Blockers...)
		if !seed.Seeded {
			work.readback.Changes = append(work.readback.Changes, "seed_initial_base_ref")
		}
	} else {
		work.readback.Changes = append(work.readback.Changes, "seed_initial_base_ref")
	}
	work.readback.Ready = work.readback.Configured && work.readback.Loaded && work.readback.ProviderReady && work.readback.Seeded && len(work.readback.Changes) == 0 && len(work.readback.Blockers) == 0
	// This fingerprint excludes credentials, credential hashes and local paths.
	encoded, _ := json.Marshal(struct {
		Plan                 RepositoryOnboarding
		Origin, Webhook, Bot string
	}{work.readback, cfg.Forgejo.BaseURL, cfg.Forgejo.AuthorityPolicy.WebhookURL, cfg.Forgejo.AuthorityPolicy.IntegrationBot})
	digest := sha256.Sum256(encoded)
	work.readback.Fingerprint = hex.EncodeToString(digest[:])
	return work, nil
}

func (s *Service) ApplyRepositoryOnboarding(ctx context.Context, fullName string, request RepositoryOnboardingRequest) (RepositoryOnboarding, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if _, err := s.requireRepositoryOnboardingOperator(ctx, fullName); err != nil {
		return RepositoryOnboarding{}, err
	}
	if s.RepositoryConfiguration == nil {
		return RepositoryOnboarding{}, ErrRepositoryOnboardingUnavailable
	}
	decoded, err := hex.DecodeString(request.ExpectedPlan)
	if err != nil || len(decoded) != sha256.Size {
		return RepositoryOnboarding{}, ErrValidation
	}
	_, release, err := s.RepositoryConfiguration.Begin(ctx)
	if err != nil {
		return RepositoryOnboarding{}, err
	}
	defer release()
	work, err := s.planRepositoryOnboarding(ctx, fullName, request)
	if err != nil {
		return work.readback, err
	}
	result := work.readback
	if result.Fingerprint != request.ExpectedPlan || len(result.Blockers) > 0 {
		return result, ErrConflict
	}
	if result.Ready {
		return result, nil
	}
	if err := s.RepositoryConfiguration.Check(work.snapshot); err != nil {
		return result, err
	}
	// Recheck native authority at every mutation phase. Provider callbacks retain
	// their own fresh plan comparison and unknown-write readback contracts.
	if _, err := s.requireRepositoryOnboardingOperator(ctx, fullName); err != nil {
		return result, err
	}
	applied, err := work.operator.Apply(ctx, fullName, result.Provider.Fingerprint)
	result.Provider = &applied.Plan
	result.CompletedStages = append(result.CompletedStages, applied.Stages...)
	if err != nil {
		return result, fmt.Errorf("%w: provider apply incomplete; inspect a fresh plan", ErrRepositoryOnboardingUnavailable)
	}
	result.ProviderReady = applied.Plan.ProviderReady
	if _, err := s.requireRepositoryOnboardingOperator(ctx, fullName); err != nil {
		return result, err
	}
	seed, err := work.seeder.Plan(ctx, fullName, work.sourcePath, result.SourceSHA)
	if err != nil {
		return result, ErrRepositoryOnboardingUnavailable
	}
	seed, err = work.seeder.Apply(ctx, fullName, work.sourcePath, result.SourceSHA, seed.Fingerprint)
	seed.SourceRepo = ""
	seed.Fingerprint = ""
	result.Seed = &seed
	result.Seeded = seed.Seeded
	if err != nil {
		return result, fmt.Errorf("%w: seed apply incomplete; inspect a fresh plan", ErrRepositoryOnboardingUnavailable)
	}
	result.CompletedStages = append(result.CompletedStages, "provider_base_verified")
	current, err := s.requireRepositoryOnboardingOperator(ctx, fullName)
	if err != nil {
		return result, err
	}
	if current.ID != work.repo.ID || current.DefaultBranch != work.repo.DefaultBranch || current.Private != work.repo.Private {
		return result, ErrConflict
	}
	if err := work.beforeWrite(ctx); err != nil {
		return result, err
	}
	if err := s.RepositoryConfiguration.Commit(work.snapshot, fullName, work.mapping, work.binding); err != nil {
		return result, err
	}
	stages := append(result.CompletedStages, "configuration_persisted_and_loaded")
	verified, err := s.planRepositoryOnboarding(ctx, fullName, RepositoryOnboardingRequest{})
	verified.readback.CompletedStages = stages
	return verified.readback, err
}
