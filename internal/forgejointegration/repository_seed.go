package forgejointegration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ngaut/agent-git-service/internal/gittransport"
)

// RepositorySeedPlan admits only the initial creation of one mapped base ref.
// It is not a repair command for an existing or diverged provider branch.
type RepositorySeedPlan struct {
	Schema      string                    `json:"schema"`
	AGSRepo     string                    `json:"ags_repo"`
	ForgejoRepo string                    `json:"forgejo_repo"`
	SourceRepo  string                    `json:"source_repo"`
	SourceSHA   string                    `json:"source_sha"`
	BaseBranch  string                    `json:"base_branch"`
	Provider    RepositoryOnboardingState `json:"provider"`
	Executor    RepositorySeedExecutor    `json:"projection_executor"`
	RemoteSHA   string                    `json:"remote_sha"`
	Action      string                    `json:"action"`
	Blockers    []string                  `json:"blockers"`
	Seeded      bool                      `json:"seeded"`
	Fingerprint string                    `json:"fingerprint"`
}

type RepositorySeedExecutor struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// RepositorySeeder uses the configured projection credential, not the
// operator's administrative credential, to create the initial provider ref.
type RepositorySeeder struct {
	onboarding  *RepositoryOnboarding
	push        GitPusher
	beforeWrite func(context.Context) error
}

func (s *RepositorySeeder) SetBeforeWrite(check func(context.Context) error) { s.beforeWrite = check }

func NewRepositorySeeder(cfg Config) *RepositorySeeder {
	return &RepositorySeeder{onboarding: NewRepositoryOnboarding(cfg, RepositoryOnboardingOptions{}), push: seedGitRef}
}

func (s *RepositorySeeder) Plan(ctx context.Context, repository, sourceRepo, sourceSHA string) (RepositorySeedPlan, error) {
	plan := RepositorySeedPlan{Schema: "ags.forgejo-seed.v1", AGSRepo: repository, SourceRepo: sourceRepo, SourceSHA: sourceSHA, Action: "none", Blockers: []string{}}
	target, err := s.onboarding.target(repository)
	if err != nil {
		return plan, err
	}
	if !filepath.IsAbs(sourceRepo) || strings.ContainsAny(sourceRepo, "\r\n\x00") || !isFullGitObjectID(sourceSHA) || sourceSHA != strings.ToLower(strings.TrimSpace(sourceSHA)) || strings.Trim(sourceSHA, "0") == "" {
		return plan, fmt.Errorf("seed requires an absolute source bare repository and a full lowercase nonzero source SHA")
	}
	plan.BaseBranch = target.baseBranch
	plan.ForgejoRepo = target.externalRepo()
	ref := "refs/heads/" + target.baseBranch
	if err := exec.CommandContext(ctx, "git", "check-ref-format", ref).Run(); err != nil {
		return plan, fmt.Errorf("invalid configured seed base ref")
	}
	if err := verifySeedSource(ctx, sourceRepo, ref, sourceSHA); err != nil {
		return plan, err
	}
	plan.Executor, err = s.onboarding.client.readSeedExecutor(ctx, s.onboarding.integration.cfg.IntegrationBot)
	if err != nil {
		return plan, err
	}
	state, found, err := s.onboarding.client.readOnboardingRepository(ctx, target.owner, target.repo)
	if err != nil {
		return plan, err
	}
	if !found {
		return plan, fmt.Errorf("provider repository does not exist; complete provider bootstrap first")
	}
	plan.Provider = state
	i := s.onboarding.integration
	if state.Private != i.cfg.PrivateRepos {
		plan.Blockers = append(plan.Blockers, "repository_visibility_conflict")
	}
	if state.DefaultBranch != target.baseBranch && !(state.Empty && state.DefaultBranch == "") {
		plan.Blockers = append(plan.Blockers, "repository_default_branch_conflict")
	}
	remoteURL, err := i.cfg.authenticatedRemoteURL(TargetRepo{Owner: target.owner, Repo: target.repo})
	if err != nil {
		return plan, err
	}
	plan.RemoteSHA, err = i.remoteRef(ctx, sourceRepo, remoteURL, ref)
	if err != nil {
		return plan, fmt.Errorf("read provider seed ref: %w", err)
	}
	switch {
	case plan.RemoteSHA == sourceSHA:
		plan.Seeded = len(plan.Blockers) == 0 && state.DefaultBranch == target.baseBranch
	case plan.RemoteSHA != "":
		plan.Blockers = append(plan.Blockers, "existing_provider_ref_differs")
	case !state.Empty:
		plan.Blockers = append(plan.Blockers, "provider_repository_is_not_empty")
	default:
		plan.Action = "create_base_ref"
	}
	if len(plan.Blockers) > 0 {
		plan.Action = "blocked"
	}
	encoded, err := json.Marshal(struct {
		Plan           RepositorySeedPlan
		ProviderOrigin string
	}{plan, i.cfg.BaseURL})
	if err != nil {
		return plan, err
	}
	digest := sha256.Sum256(encoded)
	plan.Fingerprint = hex.EncodeToString(digest[:])
	return plan, nil
}

func (c *HTTPClient) readSeedExecutor(ctx context.Context, expectedLogin string) (RepositorySeedExecutor, error) {
	var actor RepositorySeedExecutor
	status, body, err := c.request(ctx, http.MethodGet, "/api/v1/user", nil)
	if err != nil {
		return actor, err
	}
	if status != http.StatusOK {
		return actor, providerHTTPError("read projection executor", status)
	}
	if err := json.Unmarshal(body, &actor); err != nil || actor.ID <= 0 || actor.Login != expectedLogin {
		return actor, fmt.Errorf("projection credential identity does not match the configured integration bot")
	}
	return actor, nil
}

func (s *RepositorySeeder) Verify(ctx context.Context, repository, sourceRepo, sourceSHA string) (RepositorySeedPlan, error) {
	plan, err := s.Plan(ctx, repository, sourceRepo, sourceSHA)
	if err == nil && !plan.Seeded {
		err = fmt.Errorf("initial provider ref is not verified; inspect seed plan")
	}
	return plan, err
}

func (s *RepositorySeeder) Apply(ctx context.Context, repository, sourceRepo, sourceSHA, expectedPlan string) (RepositorySeedPlan, error) {
	decoded, err := hex.DecodeString(expectedPlan)
	if err != nil || len(decoded) != sha256.Size {
		return RepositorySeedPlan{}, fmt.Errorf("seed-apply requires the exact seed plan fingerprint")
	}
	plan, err := s.Plan(ctx, repository, sourceRepo, sourceSHA)
	if err != nil {
		return plan, err
	}
	if plan.Fingerprint != expectedPlan {
		return plan, fmt.Errorf("seed plan changed; inspect a fresh plan before applying")
	}
	if len(plan.Blockers) > 0 {
		return plan, fmt.Errorf("seed is blocked: %s", strings.Join(plan.Blockers, ", "))
	}
	if plan.Seeded {
		return plan, nil
	}
	if plan.Action != "create_base_ref" {
		return plan, fmt.Errorf("default-branch readback is incomplete; no ref mutation was attempted")
	}
	i := s.onboarding.integration
	target, err := i.cfg.requireTargetFor(repository)
	if err != nil {
		return plan, err
	}
	remoteURL, err := i.cfg.authenticatedRemoteURL(target)
	if err != nil {
		return plan, err
	}
	ref := "refs/heads/" + target.BaseBranch
	if err := verifySeedSource(ctx, sourceRepo, ref, sourceSHA); err != nil {
		return plan, err
	}
	request := i.pushRequest(sourceRepo, remoteURL, sourceSHA+":"+ref, target, target.BaseBranch)
	request.ForceWithLeaseRef = ref
	request.ForceWithLeaseSHA = strings.Repeat("0", len(sourceSHA))
	if s.beforeWrite != nil {
		if err := s.beforeWrite(ctx); err != nil {
			return plan, err
		}
	}
	pushErr := s.push(ctx, request)
	// An unknown push response is reconciled by one exact read, never by a
	// second push. A competing ref creation cannot satisfy the empty-ref lease.
	observed, readErr := i.remoteRef(ctx, sourceRepo, remoteURL, ref)
	if readErr != nil {
		return plan, fmt.Errorf("seed outcome is unknown; exact ref readback failed: %w", readErr)
	}
	if observed != sourceSHA {
		if pushErr != nil {
			return plan, fmt.Errorf("seed was not verified; no push replay was attempted: %w", pushErr)
		}
		return plan, fmt.Errorf("seed readback did not match the requested SHA")
	}
	verified, err := s.Verify(ctx, repository, sourceRepo, sourceSHA)
	if err == nil && (verified.Provider.ID != plan.Provider.ID || verified.Executor != plan.Executor) {
		return verified, fmt.Errorf("provider repository or projection executor identity changed during seed")
	}
	return verified, err
}

func verifySeedSource(ctx context.Context, sourceRepo, ref, expectedSHA string) error {
	bare, err := exec.CommandContext(ctx, "git", "-C", sourceRepo, "rev-parse", "--is-bare-repository").Output()
	if err != nil || strings.TrimSpace(string(bare)) != "true" {
		return fmt.Errorf("seed source must be an existing bare Git repository")
	}
	actual, err := exec.CommandContext(ctx, "git", "-C", sourceRepo, "rev-parse", "--verify", ref+"^{commit}").Output()
	if err != nil || strings.TrimSpace(string(actual)) != expectedSHA {
		return fmt.Errorf("source base SHA changed or does not match the requested commit")
	}
	return nil
}

func seedGitRef(ctx context.Context, request PushRequest) error {
	parts := strings.Split(request.Refspec, ":")
	if len(parts) != 2 || !isFullGitObjectID(parts[0]) || parts[0] != strings.ToLower(parts[0]) || strings.Trim(parts[0], "0") == "" || !strings.HasPrefix(parts[1], "refs/heads/") || request.ForceWithLeaseRef != parts[1] || request.ForceWithLeaseSHA != strings.Repeat("0", len(parts[0])) {
		return fmt.Errorf("invalid initial-ref seed request")
	}
	_, err := gittransport.Run(ctx, request.RemoteURL, "", gitPushArgs(request)...)
	if err != nil {
		return fmt.Errorf("initial ref seed: %w", err)
	}
	return nil
}
