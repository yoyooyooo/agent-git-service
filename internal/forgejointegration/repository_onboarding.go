package forgejointegration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// RepositoryOnboardingState can describe an empty provider repository. The
// regular repository snapshot deliberately requires a real default-branch SHA.
type RepositoryOnboardingState struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"default_branch"`
	Empty         bool   `json:"empty"`
	HasActions    *bool  `json:"has_actions"`
}

// RepositoryOnboardingPlan covers only provider bootstrap. It cannot attest
// that an AGS process loaded the supplied file or that refs/CI are ready.
type RepositoryOnboardingPlan struct {
	Schema                string                     `json:"schema"`
	AGSRepo               string                     `json:"ags_repo"`
	ForgejoRepo           string                     `json:"forgejo_repo"`
	BaseBranch            string                     `json:"base_branch"`
	Private               bool                       `json:"private"`
	MergeMethod           string                     `json:"merge_method"`
	FastForwardAck        bool                       `json:"fast_forward_ack"`
	RequireActions        bool                       `json:"require_actions"`
	Repository            *RepositoryOnboardingState `json:"repository"`
	Authority             *RepositoryAuthorityState  `json:"authority"`
	Changes               []string                   `json:"changes"`
	Blockers              []string                   `json:"blockers"`
	ProviderReady         bool                       `json:"provider_ready"`
	DefaultBranchVerified bool                       `json:"default_branch_verified"`
	RemainingSteps        []string                   `json:"remaining_steps"`
	Fingerprint           string                     `json:"fingerprint"`
}

type RepositoryOnboardingResult struct {
	Plan   RepositoryOnboardingPlan `json:"plan"`
	Stages []string                 `json:"completed_stages"`
}

// RepositoryOnboarding is a server/operator capability. It uses an
// explicitly loaded operator credential and never exposes it to AGS callers.
type RepositoryOnboarding struct {
	integration    *Integration
	client         *HTTPClient
	requireActions bool
}

type RepositoryOnboardingOptions struct {
	RequireActions bool
	BeforeWrite    func(context.Context) error
}

func NewRepositoryOnboarding(cfg Config, options RepositoryOnboardingOptions) *RepositoryOnboarding {
	// Do not use New's admin-assumed client: the administrator's access says
	// nothing about the separately configured projection executor's grant.
	client := NewHTTPClient(cfg.BaseURL, cfg.Token)
	client.beforeWrite = options.BeforeWrite
	return &RepositoryOnboarding{integration: New(cfg, client, nil), client: client, requireActions: options.RequireActions}
}

func (o *RepositoryOnboarding) target(repository string) (authorityPolicyTarget, error) {
	i := o.integration
	repository = strings.TrimSpace(repository)
	mapping, ok := i.cfg.repositoryMap()[repository]
	if !ok {
		return authorityPolicyTarget{}, fmt.Errorf("onboarding requires one explicit AGS repository mapping")
	}
	method := strings.TrimSpace(mapping.DelegatedMergeMethod)
	if method != "fast-forward-only" && method != "rebase" && method != "merge" && method != "squash" {
		return authorityPolicyTarget{}, fmt.Errorf("onboarding requires an explicit supported delegated_merge_method")
	}
	targets, err := i.selectedAuthorityTargets([]string{repository})
	if err != nil {
		return authorityPolicyTarget{}, err
	}
	if len(targets) != 1 || targets[0].agsRepo != repository {
		return authorityPolicyTarget{}, fmt.Errorf("onboarding requires exactly one AGS repository mapping")
	}
	return targets[0], nil
}

func (o *RepositoryOnboarding) Plan(ctx context.Context, repository string) (RepositoryOnboardingPlan, error) {
	target, err := o.target(repository)
	if err != nil {
		return RepositoryOnboardingPlan{}, err
	}
	i := o.integration
	plan := RepositoryOnboardingPlan{
		Schema: "ags.forgejo-onboarding.v1", AGSRepo: target.agsRepo,
		ForgejoRepo: target.externalRepo(), BaseBranch: target.baseBranch,
		Private: i.cfg.PrivateRepos, MergeMethod: i.cfg.repositoryMap()[target.agsRepo].DelegatedMergeMethod,
		FastForwardAck: i.cfg.repositoryMap()[target.agsRepo].FastForwardAck,
		RequireActions: o.requireActions,
		Changes:        []string{}, Blockers: []string{},
		RemainingSteps: []string{"activate_and_read_back_server_mapping_and_ci_policy", "seed_and_compare_ags_provider_refs", "verify_current_head_pr_projection_and_required_checks"},
	}
	state, found, err := o.client.readOnboardingRepository(ctx, target.owner, target.repo)
	if err != nil {
		return plan, err
	}
	if !found {
		plan.Changes = append(plan.Changes, "create_repository", "apply_repository_authority")
	} else {
		plan.Repository = &state
		plan.DefaultBranchVerified = state.DefaultBranch == plan.BaseBranch
		if state.Private != plan.Private {
			plan.Blockers = append(plan.Blockers, "repository_visibility_conflict")
		}
		if plan.RequireActions {
			if state.HasActions == nil {
				plan.Blockers = append(plan.Blockers, "repository_actions_policy_unobserved")
			} else if !*state.HasActions {
				plan.Changes = append(plan.Changes, "enable_forgejo_actions")
			}
		}
		if state.DefaultBranch != plan.BaseBranch && !(state.Empty && state.DefaultBranch == "") {
			plan.Blockers = append(plan.Blockers, "repository_default_branch_conflict")
		}
		authority, err := o.client.InspectRepositoryAuthority(ctx, target.owner, target.repo, target.baseBranch, i.cfg.WebhookURL, i.cfg.IntegrationBot)
		if err != nil {
			return plan, err
		}
		plan.Authority = &authority
		if authority.BaseBranchProtected && !authority.IntegrationBotAuthorized {
			plan.Blockers = append(plan.Blockers, "existing_push_policy_requires_operator_review")
		}
		if authority.BaseBranchProtected && !authority.IntegrationBotMergeAuthorized {
			plan.Blockers = append(plan.Blockers, "existing_merge_whitelist_excludes_integration_bot")
		}
		plan.Changes = append(plan.Changes, authorityPolicyChanges(authority)...)
	}
	plan.ProviderReady = found && len(plan.Changes) == 0 && len(plan.Blockers) == 0
	// Only non-secret contract/state participates. Neither token values, token
	// hashes, webhook secrets nor their hashes are part of this receipt.
	encoded, err := json.Marshal(struct {
		Plan           RepositoryOnboardingPlan
		Provider       string
		Webhook        string
		IntegrationBot string
	}{plan, i.cfg.BaseURL, i.cfg.WebhookURL, i.cfg.IntegrationBot})
	if err != nil {
		return plan, fmt.Errorf("encode onboarding plan: %w", err)
	}
	digest := sha256.Sum256(encoded)
	plan.Fingerprint = hex.EncodeToString(digest[:])
	return plan, nil
}

func (o *RepositoryOnboarding) Verify(ctx context.Context, repository string) (RepositoryOnboardingPlan, error) {
	plan, err := o.Plan(ctx, repository)
	if err == nil && !plan.ProviderReady {
		err = fmt.Errorf("Forgejo provider bootstrap is incomplete; inspect changes and blockers")
	}
	return plan, err
}

func (o *RepositoryOnboarding) Apply(ctx context.Context, repository, expectedPlan string) (RepositoryOnboardingResult, error) {
	result := RepositoryOnboardingResult{Stages: []string{}}
	decoded, err := hex.DecodeString(expectedPlan)
	if err != nil || len(decoded) != sha256.Size {
		return result, fmt.Errorf("onboard-apply requires the exact plan fingerprint")
	}
	result.Plan, err = o.Plan(ctx, repository)
	if err != nil {
		return result, err
	}
	if result.Plan.Fingerprint != expectedPlan {
		return result, fmt.Errorf("onboarding plan changed; inspect a fresh plan before applying")
	}
	if len(result.Plan.Blockers) != 0 {
		return result, fmt.Errorf("onboarding is blocked: %s", strings.Join(result.Plan.Blockers, ", "))
	}
	target, err := o.target(repository)
	if err != nil {
		return result, err
	}
	creating := result.Plan.Repository == nil
	if creating {
		state, err := o.client.createOnboardingRepository(ctx, target, result.Plan.Private)
		if err != nil {
			return result, err
		}
		result.Stages = append(result.Stages, "repository_ensured_and_read_back")
		result.Plan.Repository = &state
	}
	// Inspect again after creation, and before authority changes. A repository
	// conflict never turns into a visibility change or an arbitrary ref write.
	fresh, err := o.Plan(ctx, repository)
	if err != nil {
		return result, err
	}
	if fresh.Repository == nil || fresh.Repository.ID != result.Plan.Repository.ID || len(fresh.Blockers) != 0 {
		result.Plan = fresh
		return result, fmt.Errorf("repository identity or policy changed before authority apply")
	}
	if !creating && fresh.Fingerprint != expectedPlan {
		result.Plan = fresh
		return result, fmt.Errorf("repository policy changed before mutation; inspect a fresh plan")
	}
	result.Plan = fresh
	if fresh.RequireActions && fresh.Repository.HasActions != nil && !*fresh.Repository.HasActions {
		if err := o.client.authorityRequest(ctx, http.MethodPatch, apiPath("/api/v1/repos/%s/%s", target.owner, target.repo), map[string]any{"has_actions": true}); err != nil {
			return result, fmt.Errorf("Actions enable outcome requires fresh readback: %w", err)
		}
		result.Stages = append(result.Stages, "forgejo_actions_enabled")
	}
	if !fresh.ProviderReady {
		if fresh.Authority == nil {
			return result, fmt.Errorf("authority readback is unavailable")
		}
		if err := o.client.ApplyRepositoryAuthority(ctx, target.owner, target.repo, target.baseBranch, o.integration.cfg.WebhookURL, o.integration.cfg.WebhookSecret, o.integration.cfg.IntegrationBot, *fresh.Authority); err != nil {
			return result, fmt.Errorf("authority apply did not complete; read a fresh plan before retrying: %w", err)
		}
		result.Stages = append(result.Stages, "repository_authority_applied")
	}
	expectedRepositoryID := result.Plan.Repository.ID
	result.Plan, err = o.Verify(ctx, repository)
	if err == nil && result.Plan.Repository.ID != expectedRepositoryID {
		return result, fmt.Errorf("provider repository identity changed during onboarding")
	}
	if err == nil {
		result.Stages = append(result.Stages, "provider_bootstrap_verified")
	}
	return result, err
}

func (c *HTTPClient) readOnboardingRepository(ctx context.Context, owner, repo string) (RepositoryOnboardingState, bool, error) {
	var result RepositoryOnboardingState
	status, raw, err := c.request(ctx, http.MethodGet, apiPath("/api/v1/repos/%s/%s", owner, repo), nil)
	if err != nil {
		return result, false, err
	}
	if status == http.StatusNotFound {
		return result, false, nil
	}
	if status != http.StatusOK {
		return result, false, providerHTTPError("inspect onboarding repository", status)
	}
	var payload struct {
		ID            int64  `json:"id"`
		FullName      string `json:"full_name"`
		Private       *bool  `json:"private"`
		DefaultBranch string `json:"default_branch"`
		Empty         *bool  `json:"empty"`
		HasActions    *bool  `json:"has_actions"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.ID <= 0 || payload.FullName != owner+"/"+repo || payload.Private == nil || payload.Empty == nil || strings.ContainsAny(payload.DefaultBranch, "\r\n\x00") {
		return result, false, fmt.Errorf("invalid onboarding repository identity or policy response")
	}
	if !*payload.Empty && strings.TrimSpace(payload.DefaultBranch) == "" {
		return result, false, fmt.Errorf("nonempty provider repository lacks a default branch")
	}
	return RepositoryOnboardingState{ID: payload.ID, FullName: payload.FullName, Private: *payload.Private, DefaultBranch: payload.DefaultBranch, Empty: *payload.Empty, HasActions: payload.HasActions}, true, nil
}

func (c *HTTPClient) createOnboardingRepository(ctx context.Context, target authorityPolicyTarget, private bool) (RepositoryOnboardingState, error) {
	createPath, err := c.onboardingCreatePath(ctx, target.owner)
	if err != nil {
		return RepositoryOnboardingState{}, err
	}
	status, _, createErr := c.request(ctx, http.MethodPost, createPath, map[string]any{
		"name": target.repo, "private": private, "auto_init": false, "default_branch": target.baseBranch,
	})
	// A timeout/5xx/409 can follow a successful creation. Always perform one
	// exact readback; never replay the POST as recovery.
	state, found, readErr := c.readOnboardingRepository(ctx, target.owner, target.repo)
	recoverable := createErr != nil || status == http.StatusCreated || status == http.StatusOK || status == http.StatusConflict || status >= 500
	if recoverable && readErr == nil && found && state.Empty && state.Private == private && (state.DefaultBranch == target.baseBranch || state.DefaultBranch == "") {
		return state, nil
	}
	if createErr != nil {
		return state, fmt.Errorf("repository creation outcome is unknown; inspect the exact repository before retrying")
	}
	if status != http.StatusCreated && status != http.StatusOK && status != http.StatusConflict {
		return state, providerHTTPError("create onboarding repository", status)
	}
	if readErr != nil {
		return state, fmt.Errorf("repository creation readback failed: %w", readErr)
	}
	return state, fmt.Errorf("created repository identity or policy did not match the plan")
}

func (c *HTTPClient) onboardingCreatePath(ctx context.Context, owner string) (string, error) {
	status, _, err := c.request(ctx, http.MethodGet, apiPath("/api/v1/orgs/%s", owner), nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusOK {
		return apiPath("/api/v1/orgs/%s/repos", owner), nil
	}
	if status != http.StatusNotFound {
		return "", providerHTTPError("lookup onboarding organization", status)
	}
	status, raw, err := c.request(ctx, http.MethodGet, "/api/v1/user", nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", providerHTTPError("lookup onboarding operator", status)
	}
	var actor struct {
		Login string `json:"login"`
		Admin bool   `json:"is_admin"`
	}
	if err := json.Unmarshal(raw, &actor); err != nil || strings.TrimSpace(actor.Login) == "" {
		return "", fmt.Errorf("invalid onboarding operator identity")
	}
	if actor.Login == owner {
		return "/api/v1/user/repos", nil
	}
	if !actor.Admin {
		return "", fmt.Errorf("onboarding another user's repository requires a provider administrator")
	}
	status, raw, err = c.request(ctx, http.MethodGet, apiPath("/api/v1/users/%s", owner), nil)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", providerHTTPError("lookup onboarding owner", status)
	}
	var account struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(raw, &account); err != nil || account.Login != owner {
		return "", fmt.Errorf("onboarding repository owner identity mismatch")
	}
	return apiPath("/api/v1/admin/users/%s/repos", owner), nil
}
